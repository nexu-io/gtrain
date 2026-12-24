package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/modelcfg"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

// Unit reviews use the version 1 convergence rules.

// repositoryGuidance reads the root file from the exact tree under review.
// A symlink or a directory must never cause a read outside that tree.
func repositoryGuidance(g *gitx.Git, sha string) (string, error) {
	entry, err := g.Out("ls-tree", sha, "--", "AGENTS.md")
	if err != nil || entry == "" {
		return "", err
	}
	if !strings.HasPrefix(entry, "100644 blob ") && !strings.HasPrefix(entry, "100755 blob ") {
		return "", nil
	}
	return g.Show(sha, "AGENTS.md")
}

func init() {
	register(Command{
		Name:    "review",
		Group:   GroupGate,
		Summary: "run or record the L1 review of a unit",
		Spec: Spec{
			Positionals: []Positional{{Name: "unit", Nargs: Opt, Help: "Unit name (defaults to current worktree)"}},
			Flags: []Flag{
				{Name: "model", Kind: Value, Help: "Review model: a model ID or an alias of the model configuration (or env TRAIN_REVIEW_MODEL; default: the configured reviewer of the diff's tier)"},
				{Name: "runner", Kind: Value, Default: runner.Auto, Choices: []string{runner.Auto, runner.Codex, runner.Claude, runner.Agy}, Help: "CLI runner backend (default: auto-detect from model)"},
				{Name: "cmd", Kind: Value, Help: "Custom read-only review command (receives prompt on stdin, outputs VERDICT)"},
				{Name: "print-prompt", Kind: Bool, Help: "Print SHA/spec-anchored L1 prompt for native subagent review"},
				{Name: "spec", Kind: Value, Help: "Set or update the unit's authoritative requirement spec before reviewing"},
				{Name: "spec-file", Kind: Value, Help: "Path to file containing authoritative requirement spec"},
				{Name: "record", Kind: Value, Choices: []string{model.VerdictPass, model.VerdictBlock}, Help: "Record an already-verified review verdict for current HEAD"},
				{Name: "summary", Kind: Value, Help: "One-line summary when using --record"},
				{Name: "reviewer", Kind: Value, Help: "Model that reviewed, required with --record (a model ID or alias; scouting tier is rejected)"},
				{Name: "reviewed-sha", Kind: Value, Help: "Commit the reviewer inspected, required with --record pass; its content must equal the unit head"},
				{Name: "finding", Kind: List, Metavar: "FINDING", Help: "With --record: one finding written as a FINDING line, e.g. 'P1 | a.go:12 | title | category=crash | trigger=... | repro=...' (repeatable)"},
				{Name: "full", Kind: Bool, Help: "Review the whole unit diff even when earlier commits already passed review"},
				{Name: "dual", Kind: BoolOpt, Help: "Add a second reviewer from the other model family (default: on for a unit's first review when it touches sensitive paths)"},
				{Name: "verify", Kind: BoolOpt, Help: "Run a fast read-only Verifier to refute false-positive blockers (default: on; disable with --no-verify, TRAIN_REVIEW_VERIFY=0, or policy review.l1.verify: false)"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "Reviewer timeout (default: policy review.l1.timeout); a timeout is UNKNOWN"},
				{Name: "at", Kind: Value, Hidden: true}, // commit to review in the background; set by `check`
			},
		},
		NoNotes: func(a *Args) bool { return a.String("at") != "" },
		Run:     runReview,
	})
}

// --- helpers shared with coupling (prefixed rv: package cli is shared) ---

func rvGetenv(c *Ctx, key string) string {
	v, _ := proc.Getenv(c.Env, key)
	return strings.TrimSpace(v)
}

func rvHas(c *Ctx) func(string) bool {
	return func(cli string) bool { _, err := proc.LookPath(cli, c.Env); return err == nil }
}

// rvModel is --model, then TRAIN_REVIEW_MODEL, then the policy's first model.
func rvModel(c *Ctx, level policy.ReviewLevel) string {
	if m := strings.TrimSpace(c.Args.String("model")); m != "" {
		return m
	}
	if m := rvGetenv(c, "TRAIN_REVIEW_MODEL"); m != "" {
		return m
	}
	if len(level.Models) > 0 {
		return level.Models[0]
	}
	return ""
}

// rvDesc is the reviewer named in the "Running ..." line.
func rvDesc(c *Ctx) string {
	for _, d := range []string{c.Args.String("cmd"), c.Args.String("model"), rvGetenv(c, "TRAIN_REVIEW_MODEL")} {
		if d != "" {
			return d
		}
	}
	return "auto"
}

// rvBackend resolves the reviewer of a level and refuses scouting tiers: a
// named model (--model, TRAIN_REVIEW_MODEL, the policy), else the model
// configuration's key (modelcfg.Key*: the L1 tier, review.l2).
func rvBackend(c *Ctx, level policy.ReviewLevel, key string) (runner.Backend, error) {
	mc, err := c.Models()
	if err != nil {
		return runner.Backend{}, err
	}
	var b runner.Backend
	if m := rvModel(c, level); m != "" {
		b, err = runner.Resolve(mc, m, c.Args.String("runner"))
	} else {
		b, err = runner.Pick(mc, key, c.Args.String("runner"), rvHas(c))
	}
	if err == nil {
		err = runner.RefuseLight(mc, b.Model)
	}
	if err != nil {
		return b, Failf("%v", err)
	}
	return b, nil
}

// rvL1Key is the configuration key of the L1 reviewer: the sensitive-path
// reviewer for a dual review, else the reviewer of the diff's tier.
func rvL1Key(dual bool, tier string) string {
	if dual {
		return modelcfg.KeySensitive
	}
	switch tier {
	case review.TierSmall:
		return modelcfg.KeyL1S
	case review.TierMedium:
		return modelcfg.KeyL1M
	}
	return modelcfg.KeyL1L
}

// rvScouting tells the scouting-tier reviewers, which never sign off; nil
// when the model configuration does not load.
func rvScouting(c *Ctx) func(string) bool {
	mc, err := c.Models()
	if err != nil {
		return nil
	}
	return mc.IsScouting
}

func rvStamp(c *Ctx) string { return c.Now().Format("20060102-150405") }

var rvUnsafe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// rvLabel makes a unit or branch name safe for a file name.
func rvLabel(s string) string { return rvUnsafe.ReplaceAllString(s, "_") }

// rvUniquePath picks dir/stem.ext, or dir/stem-N.ext when that exists, so
// two reviews never share a report.
func rvUniquePath(dir, stem, ext string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, stem+ext)
	for n := 2; exists(p); n++ {
		p = filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, n, ext))
	}
	return p, nil
}

// rvOut is where progress and reports go: stderr when --json owns stdout.
func rvOut(c *Ctx) io.Writer {
	if c.JSON {
		return c.Stderr
	}
	return c.Stdout
}

// rvRecorded: who reviewed, and that they
// reviewed the tree now at head.
func rvRecorded(c *Ctx, g *gitx.Git, head string) (reviewer, reviewed string, err error) {
	a := c.Args
	reviewer = strings.TrimSpace(a.String("reviewer"))
	if reviewer == "" {
		reviewer = strings.TrimSpace(a.String("model"))
	}
	if reviewer == "" {
		return "", "", Failf("`--record` needs `--reviewer <model>` naming who reviewed (a model ID or an alias of the model configuration)")
	}
	mc, err := c.Models()
	if err != nil {
		return "", "", err
	}
	if runner.IsLight(mc, reviewer) {
		return "", "", Failf("reviewer '%s' is a scouting-tier model (`scouting` in %s) and cannot sign off a review; re-review with a model that may sign off", reviewer, mc.Path)
	}
	if a.String("record") != model.VerdictPass {
		return reviewer, head, nil
	}
	ref := a.String("reviewed-sha")
	if ref == "" {
		return "", "", Failf("`--record pass` needs `--reviewed-sha <commit>`: the commit the reviewer inspected (the head printed by `--print-prompt`, currently %s)", review.Short(head))
	}
	if reviewed, err = g.RevParse(ref); err != nil {
		return "", "", Failf("cannot resolve git commit ref: %s", ref)
	}
	t1, err1 := g.Tree(reviewed)
	t2, err2 := g.Tree(head)
	if err1 != nil || err2 != nil || t1 != t2 {
		return "", "", Failf("reviewed commit %s and current head %s have different content; the review does not cover this head — re-review it", review.Short(reviewed), review.Short(head))
	}
	return reviewer, reviewed, nil
}

// rvRecordedReport is the report the runner writes for a recorded verdict, with
// the recorded findings as FINDING lines.
func rvRecordedReport(level string, round int, subject, head, reviewer, reviewed, summary, verdict string, findings []string) string {
	var b strings.Builder
	if level == model.ReviewL1 {
		fmt.Fprintf(&b, "# L1 Review Round %d (%s @ %s)\n\n", round, subject, head)
	} else {
		fmt.Fprintf(&b, "# L2 Coupling Review (%s @ %s)\n\n", subject, head)
	}
	fmt.Fprintf(&b, "Reviewer: %s\nReviewed commit: %s\nSummary: %s\n\n", reviewer, reviewed, summary)
	for _, f := range findings {
		fmt.Fprintf(&b, "FINDING: %s\n", strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(f), "FINDING:")))
	}
	if len(findings) > 0 {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "VERDICT: %s\n", strings.ToUpper(verdict))
	return b.String()
}

// rvReceipt writes the review receipt bound to content. Best effort: a
// missing receipt only leaves the judge without evidence (UNKNOWN).
func rvReceipt(c *Ctx, check string, subj model.Subject, level, content, commit string, res model.Result, started time.Time, log, tail string) {
	if !model.IsHash(content) {
		return
	}
	end := c.Now()
	rc := &model.Receipt{
		Kind: model.ReceiptReview, Check: check, Content: content, Commit: commit, Subject: subj, Level: level,
		Result: res, ExitCode: res.ExitCode(), Origin: "local", Actor: c.Identity.Actor(),
		Started: model.FormatTime(started), Finished: model.FormatTime(end), Elapsed: end.Sub(started).Seconds(),
		Log: log, Tail: tail,
	}
	if err := c.Ledger.Receipts().Put(rc); err != nil {
		c.Eprintf("  warning: review receipt: %v\n", err)
	}
}

// rvFailed records a review that produced no verdict; it costs no head.
func rvFailed(c *Ctx, subj model.Subject, level, sha, content string, pid int, reason string, timedOut bool, log string) {
	ev, err := model.New(subj, model.ReviewFailed{Level: level, SHA: sha, PID: pid, Reason: reason, TimedOut: timedOut, Log: log})
	if err == nil {
		if model.IsHash(content) {
			ev.Content = content
		}
		_, err = c.Commit(ev)
	}
	if err != nil {
		c.Eprintf("  warning: could not record the failed review: %v\n", err)
	}
}

// rvRun runs the reviewer(s) and maps a timeout or a failure to the
// review.failed event and the exit status: a timeout is UNKNOWN (2), a
// failed reviewer is an error (1). A nil Outcome means the run is over.
func rvRun(c *Ctx, subj model.Subject, level, head, content string, pid int, req runner.Request, second *runner.Request, fallback *runner.Request, what string) (*review.Outcome, error) {
	res, err := review.RunWithFallback(c.Context, c.Runner(), req, second, fallback, c.Stderr)
	if err == nil {
		return &res, nil
	}
	var te *review.TimeoutError
	if errors.As(err, &te) {
		rvFailed(c, subj, level, head, content, pid, te.Error(), true, req.LogPath)
		c.Eprintf("%s result: UNKNOWN (%v)\n", what, te)
		return nil, Exit(model.ExitUnknown)
	}
	rvFailed(c, subj, level, head, content, pid, err.Error(), false, req.LogPath)
	return nil, Failf("%v", err)
}

// rvInferUnit selects a named unit or the one in the current worktree.
func rvInferUnit(c *Ctx, st *state.State, explicit string) (*state.Unit, error) {
	if explicit != "" {
		u := st.Units[explicit]
		if u == nil {
			return nil, Failf("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", explicit, c.Prog, c.Prog)
		}
		return u, nil
	}
	if u := c.UnitHere(st); u != nil {
		return u, nil
	}
	return nil, Failf("specify <unit> or run inside a registered unit worktree")
}

// rvReadSpec prefers --spec-file over --spec.
func rvReadSpec(c *Ctx) (string, error) {
	if f := c.Args.String("spec-file"); f != "" {
		p := f
		if p == "~" || strings.HasPrefix(p, "~/") {
			p = filepath.Join(c.Home, p[1:])
		} else if !filepath.IsAbs(p) {
			p = filepath.Join(c.Dir, p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return "", Failf("spec file not found: %s", f)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return strings.TrimSpace(c.Args.String("spec")), nil
}

// rvHistory is the unit's review history, or its single review.
func rvHistory(u *state.Unit) []state.ReviewEntry {
	if len(u.ReviewHistory) == 0 && u.Review != nil {
		return []state.ReviewEntry{*u.Review}
	}
	return u.ReviewHistory
}

// rvPrevious: the latest decided review of another
// commit by a reviewer that may sign off, and whether that commit is in
// head's history. An overtaken review decided nothing and is skipped.
func rvPrevious(mc *modelcfg.Config, g *gitx.Git, u *state.Unit, head string) (*state.ReviewEntry, bool) {
	hist := rvHistory(u)
	for i := len(hist) - 1; i >= 0; i-- {
		r := hist[i]
		if r.SHA == "" || r.SHA == head || r.Overtaken() || (r.Verdict != model.VerdictPass && r.Verdict != model.VerdictBlock) || runner.IsLight(mc, r.Reviewer) {
			continue
		}
		in, _ := g.IsAncestor(r.SHA, head)
		return &r, in
	}
	return nil, false
}

// --- review ---------------------------------------------------------------

func runReview(c *Ctx) error {
	a := c.Args
	if a.String("spec") != "" || a.String("spec-file") != "" {
		spec, err := rvReadSpec(c)
		if err != nil {
			return err
		}
		_, err = c.Update(func(st *state.State) (*model.Event, error) {
			u, err := rvInferUnit(c, st, a.String("unit"))
			if err != nil {
				return nil, err
			}
			if err := c.RequireGo(model.UnitSubject(u.Name), u.Owner); err != nil {
				return nil, err
			}
			ev, err := model.New(model.UnitSubject(u.Name), model.UnitUpdated{Reason: "spec", Spec: &spec})
			return &ev, err
		})
		if err != nil {
			return err
		}
	}
	st, err := c.State()
	if err != nil {
		return err
	}
	u, err := rvInferUnit(c, st, a.String("unit"))
	if err != nil {
		return err
	}
	err = reviewUnit(c, u)
	if a.String("at") != "" {
		// A background review never leaves
		// review_running behind, whatever ended it.
		pid := os.Getpid()
		reason := "the review ended without a verdict"
		if err != nil {
			reason = err.Error()
		}
		_, ferr := c.Update(func(st *state.State) (*model.Event, error) {
			cur := st.Units[u.Name]
			if cur == nil || cur.ReviewRunning == nil || cur.ReviewRunning.PID != pid {
				return nil, nil
			}
			ev, err := model.New(model.UnitSubject(u.Name), model.ReviewFailed{Level: model.ReviewL1, SHA: cur.ReviewRunning.SHA, PID: pid, Reason: reason})
			return &ev, err
		})
		if ferr != nil {
			c.Eprintf("  warning: could not clear the running review: %v\n", ferr)
		}
	}
	return err
}

func reviewUnit(c *Ctx, u *state.Unit) error {
	a := c.Args
	out := rvOut(c)
	name, subj, wt := u.Name, model.UnitSubject(u.Name), u.Worktree
	background := a.String("at") != "" // started by `check`; the unit's session keeps working meanwhile
	pid := 0
	if background {
		pid = os.Getpid()
	}
	if wt == "" || !exists(wt) {
		return Failf("unit worktree missing: %s", wt)
	}
	g := c.GitAt(wt)
	ref := "HEAD"
	if background {
		ref = a.String("at")
	} else if dirty, err := g.StatusPorcelain(); err != nil {
		return err
	} else if dirty != "" {
		return Failf("worktree %s has uncommitted changes; commit before L1 review", wt)
	}
	head, err := g.RevParse(ref)
	if err != nil {
		return Failf("cannot resolve git commit ref: %s", ref)
	}
	if head == u.ForkPoint {
		return Failf("unit '%s' has no commits ahead of %s", name, review.Short(u.ForkPoint))
	}
	content, err := g.Tree(head)
	if err != nil {
		return err
	}
	pol, err := c.Policy()
	if err != nil {
		return err
	}
	st, err := c.State()
	if err != nil {
		return err
	}
	mc, err := c.Models()
	if err != nil {
		return err
	}
	l1 := pol.Review.L1
	round := len(u.ReviewHistory) + 1
	prev, prevIn := rvPrevious(mc, g, u, head)
	prevReport := ""
	if prev != nil && prev.ReportPath != "" {
		if b, err := os.ReadFile(prev.ReportPath); err == nil {
			prevReport = string(b)
		}
	}
	open := st.OpenBlockers(name)
	limited := rules.HeadBudgetSpent(u, content, pol)
	dual := rvDualRequired(c, mc, pol, u, g, head)
	triage := review.AnalyzeDiff(g, u.ForkPoint, head, dual)
	var unchanged []string
	if prev != nil && !a.Bool("full") && len(triage.FileHashes) > 0 {
		unchanged = review.UnchangedFiles(g, u.ForkPoint, prev.SHA, triage.FileHashes)
	}
	guidance, err := repositoryGuidance(g, head)
	if err != nil {
		return err
	}
	prompt, labels := review.L1Prompt(review.L1Input{
		RepositoryGuidance: guidance,
		Prog:               c.Prog, Repo: c.Repo.Name, Unit: u, Fork: u.ForkPoint, Head: head, Content: content,
		Background: background, Full: a.Bool("full"), Prev: prev, PrevInHistory: prevIn, PrevReport: prevReport,
		Open: open, Head1: rules.ReviewHead(u, content), Max: l1.MaxHeads, Limited: limited, Tags: pol.Review.BlockerTags,
		Tier: triage.Tier, Excluded: triage.Excluded, Unchanged: unchanged,
	})
	if a.Bool("print-prompt") {
		if c.JSON {
			return c.PrintJSON(map[string]any{"unit": name, "sha": head, "content": content, "prompt": prompt})
		}
		c.Printf("%s\n", prompt)
		return nil
	}
	if err := c.RequireGo(subj, u.Owner); err != nil {
		return err
	}
	timeout, err := c.Args.Duration("timeout", l1.Timeout.D())
	if err != nil {
		return err
	}
	report, err := rvUniquePath(filepath.Join(c.Ledger.LogsDir(), "reviews"), fmt.Sprintf("L1-%s-r%d-%s", rvLabel(name), round, review.Short(head)), ".md")
	if err != nil {
		return err
	}
	started := c.Now()
	startEvent := ""
	if u.Review != nil {
		startEvent = u.Review.Event
	}
	p := model.ReviewFinished{
		Level: model.ReviewL1, Round: round, SHA: head, ReviewedSHA: head, ReportPath: report,
		Background: background, PID: pid, PatchFingerprint: triage.PatchFingerprint, Tier: triage.Tier,
	}

	if rec := a.String("record"); rec != "" {
		reviewer, reviewed, err := rvRecorded(c, g, head)
		if err != nil {
			return err
		}
		models := rvReviewers(reviewer)
		if rec == model.VerdictPass && rvDualRequired(c, mc, pol, u, g, head) && len(rvFamilies(mc, models)) < 2 {
			return Failf("this review needs two model families (the unit's first review touches dual-review paths): " +
				"--record pass needs --reviewer naming both, e.g. '<model of one family> + <model of another>', or pass --no-dual")
		}
		var items []model.FindingItem
		for _, f := range a.Strings("finding") {
			it, ok := review.ParseFinding(f)
			if !ok {
				return Usagef("argument --finding: expected '<P0-P3> | <file>:<line> | <title> [| category=... | trigger=... | repro=... | real-path=yes]', got '%s'", f)
			}
			items = append(items, it)
		}
		if rec == model.VerdictBlock && len(open) == 0 {
			blocks := false
			for _, it := range items {
				blocks = blocks || rules.Classify(it, pol.Review.BlockerTags, limited) == model.FindingBlocker
			}
			if !blocks {
				return Refusef("`--record block` needs a blocker: --finding '<P0|P1> | <file>:<line> | <title> | category=<%s> | trigger=<condition> | repro=<command>'; "+
					"a finding without these fields is a suggestion and does not block", strings.Join(pol.Review.BlockerTags, "|"))
			}
		}
		summary := a.String("summary")
		if summary == "" {
			summary = "No blocking issues"
			if rec == model.VerdictBlock {
				summary = "Blocking issues recorded"
			}
		}
		text := rvRecordedReport(model.ReviewL1, round, name, head, reviewer, reviewed, summary, rec, a.Strings("finding"))
		if err := os.WriteFile(report, []byte(text), 0o644); err != nil {
			return err
		}
		p.Verdict, p.Reviewer, p.Summary, p.ReviewedSHA, p.Recorded, p.Models = rec, reviewer, summary, reviewed, true, models
		p.Items, p.Findings = items, review.LegacyFindings(items)
	} else if inherited := rvInheritedPass(mc, u, triage.PatchFingerprint, dual, a.Bool("full"), len(open)); inherited != nil {
		summary := fmt.Sprintf("Inherited L1 PASS from %s (net patch unchanged after rebase)", review.Short(inherited.SHA))
		text := fmt.Sprintf("# L1 Review (round %d) — %s\n\n%s\nFingerprint: `%s`\n\nVERDICT: PASS\n", round, name, summary, triage.PatchFingerprint)
		if err := os.WriteFile(report, []byte(text), 0o644); err != nil {
			return err
		}
		p.Verdict, p.Reviewer, p.Summary, p.Auto, p.Models = model.VerdictPass, inherited.Reviewer, summary, true, rvReviewers(inherited.Reviewer)
		fmt.Fprintf(out, "%s\nReport saved: %s\n", summary, report)
	} else {
		if dual && a.String("cmd") != "" {
			return Failf("this review needs two model families (the unit's first review touches dual-review paths), and --cmd runs one reviewer; run it without --cmd, or pass --no-dual")
		}
		req := runner.Request{Cmd: a.String("cmd"), ReadOnly: true, Dir: wt, Prompt: prompt, ReportPath: report, Timeout: timeout, Env: c.Env,
			LogPath: filepath.Join(c.Ledger.LogsDir(), fmt.Sprintf("review-%s-r%d-%s.log", rvLabel(name), round, rvStamp(c)))}
		var second *runner.Request
		reviewerDesc := rvDesc(c)
		if req.Cmd == "" {
			// Without a named model the tier picks the configured reviewer
			// (review.l1.S/M/L, review.l1.sensitive for a dual review).
			if req.Backend, err = rvBackend(c, l1, rvL1Key(dual, triage.Tier)); err != nil {
				return err
			}
			if rvModel(c, l1) == "" {
				reviewerDesc = req.Backend.Label()
			}
			if dual {
				s, err := rvSecond(mc, pol, modelcfg.KeyDualSecond, req.Backend, rvHas(c))
				if err != nil {
					return Failf("dual review needs a second model family: %v; install one, or pass --no-dual to review with one family", err)
				}
				r2 := req
				r2.Backend = s
				second = &r2
			}
		}
		extra := ""
		if dual {
			extra = " + a second model family"
		}
		fmt.Fprintf(out, "Running L1 review (round %d, tier=%s, reviewer=%s%s) on '%s' (%s..%s)...\n", round, triage.Tier, reviewerDesc, extra, name, review.Short(u.ForkPoint), review.Short(head))
		if !background {
			review.CancelStale(u.ReviewRunning, head)
		}
		var fallback *runner.Request
		if req.Cmd == "" && second == nil && c.Args.String("model") == "" && c.Args.String("runner") == runner.Auto {
			if alt, err := rvSecond(mc, pol, modelcfg.KeyFallback, req.Backend, rvHas(c)); err == nil && rvHas(c)(alt.Runner) {
				fb := req
				fb.Backend = alt
				fallback = &fb
			}
		}
		if background {
			// The unit's session keeps working in its worktree: review
			// the requested commit in a checkout of its own, guarded.
			dir, cleanup, err := rvEphemeralWorktree(c, head)
			if err != nil {
				return err
			}
			defer cleanup()
			req.Dir = dir
			if second != nil {
				second.Dir = dir
			}
			if fallback != nil {
				fallback.Dir = dir
			}
		}
		res, err := rvRun(c, subj, model.ReviewL1, head, content, pid, req, second, fallback, fmt.Sprintf("L1 review (round %d) for '%s'", round, name))
		if res == nil {
			if ee := (*ExitError)(nil); errors.As(err, &ee) && ee.Code == model.ExitUnknown {
				c.Eprintf("  re-run: %s\n", c.Remedy("review", name))
			}
			return err
		}
		items := review.ParseFindings(res.Body, pol.Review.BlockerTags, limited)
		if res.Verdict == model.VerdictBlock {
			for _, d := range review.SanitizeUnrunnableRepros(items, pol.Review.BlockerTags, limited) {
				c.Eprintf("  demoted unrunnable repro to suggestion: %s\n", d)
			}
			for _, d := range review.VerifyBlockingRepros(c.Context, req.Dir, c.Env, items, pol.Review.BlockerTags, limited, review.DefaultReproVerifyTimeout) {
				c.Eprintf("  demoted non-reproducing blocker to suggestion: %s\n", d)
			}
			if rvVerifyEnabled(c, pol) && req.Cmd == "" {
				rvRefuteBlockers(c, pol, u, req.Dir, head, req.Backend, items, limited)
			}
		}
		p.Verdict, p.Reviewer, p.Summary, p.Models = res.Verdict, res.Reviewer, res.Summary, res.Models
		p.Items, p.Findings, p.Prior = items, review.LegacyFindings(items), review.ParsePrior(res.Body, labels)
		fmt.Fprintf(out, "%s\n\nReport saved: %s\n", strings.TrimSpace(res.Body), report)
	}
	if p.Findings == nil {
		p.Findings = []model.ReviewFinding{}
	}
	p.Elapsed = c.Now().Sub(started).Seconds()

	cm, err := c.Update(func(st *state.State) (*model.Event, error) {
		cur := st.Units[name]
		if cur == nil {
			return nil, Failf("unit '%s' is no longer registered", name)
		}
		if err := c.RequireGo(subj, cur.Owner); err != nil {
			return nil, err
		}
		// A background review that finishes after a newer review was
		// recorded stays in history only.
		p.Overtaken = background && cur.Review != nil && cur.Review.Event != startEvent
		ev, err := model.New(subj, p)
		ev.Content = content
		return &ev, err
	})
	if err != nil {
		return err
	}
	root := cm.Events[0]
	decided := p.Verdict == model.VerdictPass || p.Verdict == model.VerdictBlock
	result := model.UNKNOWN
	if decided && !p.Overtaken {
		result = cm.State.L1Status(name, content, mc.IsScouting)
		rvReceipt(c, model.ReviewL1, subj, model.LevelUnit, content, head, result, started, report, p.Summary)
	}
	rvReportDerived(c, out, root, name, limited && !background)
	if c.JSON {
		if err := c.PrintJSON(root); err != nil {
			return err
		}
	}
	switch {
	case p.Overtaken:
		fmt.Fprintf(out, "L1 review (round %d) of '%s' @ %s was overtaken by a newer review; kept in history only.\n", round, name, review.Short(head))
		return nil
	case result == model.PASS:
		if p.Verdict == model.VerdictBlock {
			c.Eprintf("  the reviewer blocked, but no finding carries file:line, trigger, repro and a blocking category; they are suggestions and do not block\n")
		}
		fmt.Fprintf(out, "L1 review (round %d) PASSED for '%s' @ %s\n", round, name, review.Short(head))
		return nil
	case result == model.FAIL:
		for _, f := range cm.State.OpenBlockers(name) {
			c.Eprintf("  %s %s — %s\n", f.P, f.Where, f.Title)
		}
		c.Eprintf("L1 review (round %d) result for '%s': BLOCK (fix in %s and re-run)\n", round, name, wt)
		return Exit(model.ExitFail)
	}
	c.Eprintf("L1 review (round %d) result for '%s': INCOMPLETE (no VERDICT line in the report; re-run: %s)\n", round, name, c.Remedy("review", name))
	return Exit(model.ExitUnknown)
}

// rvReportDerived prints what the review-convergence rule derived.
func rvReportDerived(c *Ctx, out io.Writer, root model.Event, unit string, limited bool) {
	classes := map[string]int{}
	var exhausted *model.BudgetExhausted
	for _, d := range root.Derived {
		switch d.Type {
		case model.TypeFindingRaised:
			if f, err := model.Decode[model.FindingRaised](d); err == nil {
				classes[f.Class]++
			}
		case model.TypeBudgetExhausted:
			if b, err := model.Decode[model.BudgetExhausted](d); err == nil {
				exhausted = &b
			}
		}
	}
	if n := classes[model.FindingBlocker] + classes[model.FindingSuggestion] + classes[model.FindingFollowup]; n > 0 {
		fmt.Fprintf(out, "Findings: %d blocker(s), %d suggestion(s), %d follow-up(s)\n", classes[model.FindingBlocker], classes[model.FindingSuggestion], classes[model.FindingFollowup])
	}
	switch {
	case exhausted != nil:
		owner := exhausted.Owner
		if owner == "" {
			owner = "the unit's owner"
		}
		fmt.Fprintf(out, "Review-head budget spent (%d of %d heads): only real-path data-loss, permission and crash findings block now, the rest are follow-ups; %s decides (`%s`).\n",
			exhausted.Used, exhausted.Limit, owner, c.Remedy("verdict", unit))
	case limited:
		fmt.Fprintf(out, "Review-head budget already spent: only real-path data-loss, permission and crash findings block this round.\n")
	}
}

// rvInheritedPass returns a prior PASS review with the same normalized net
// patch fingerprint so a clean rebase inherits PASS without re-running the model.
func rvInheritedPass(mc *modelcfg.Config, u *state.Unit, fp string, dual, full bool, openCount int) *state.ReviewEntry {
	if full || openCount > 0 || fp == "" {
		return nil
	}
	hist := rvHistory(u)
	for i := len(hist) - 1; i >= 0; i-- {
		r := hist[i]
		if r.Overtaken() || r.Verdict != model.VerdictPass || r.PatchFingerprint != fp || runner.IsLight(mc, r.Reviewer) {
			continue
		}
		if dual && len(rvFamilies(mc, rvReviewers(r.Reviewer))) < 2 {
			continue
		}
		return &r
	}
	return nil
}

// rvVerifyEnabled reports whether the fast-model Verifier refutation pass
// should run on BLOCK findings (default: true unless disabled via --no-verify,
// TRAIN_REVIEW_VERIFY=0, or policy review.l1.verify: false).
func rvVerifyEnabled(c *Ctx, pol *policy.Policy) bool {
	if v := c.Args.OptBool("verify"); v != nil {
		return *v
	}
	if env := rvGetenv(c, "TRAIN_REVIEW_VERIFY"); env != "" {
		return env != "0" && strings.ToLower(env) != "false"
	}
	return pol.Review.L1.VerifyEnabled()
}

// rvRefuteBlockers runs a fast read-only Verifier to try to refute remaining
// blocking findings; refuted findings are marked introduced=pre_existing so
// they become non-blocking suggestions.
func rvRefuteBlockers(c *Ctx, pol *policy.Policy, u *state.Unit, dir, head string, primary runner.Backend, items []model.FindingItem, limited bool) {
	var idx []int
	var blockers []model.FindingItem
	for i, it := range items {
		if rules.Classify(it, pol.Review.BlockerTags, limited) == model.FindingBlocker {
			idx = append(idx, i)
			blockers = append(blockers, it)
		}
	}
	if len(blockers) == 0 {
		return
	}
	mc, err := c.Models()
	if err != nil {
		c.Eprintf("  verifier skipped (%v); keeping blockers as reported\n", err)
		return
	}
	vb, err := runner.Pick(mc, modelcfg.KeyVerifier, "", rvHas(c))
	if err != nil {
		c.Eprintf("  verifier skipped (%v); keeping blockers as reported\n", err)
		return
	}
	vPrompt := review.VerifyPrompt(c.Repo.Name, u.Name, u.ForkPoint, head, blockers)
	vLog := filepath.Join(c.Ledger.LogsDir(), fmt.Sprintf("verify-%s-%s.log", rvLabel(u.Name), rvStamp(c)))
	vRep := filepath.Join(c.Ledger.LogsDir(), "reviews", fmt.Sprintf("verify-%s-%s.md", rvLabel(u.Name), review.Short(head)))
	body, _, err := review.Invoke(c.Context, c.Runner(), runner.Request{
		Backend: vb, ReadOnly: true, Dir: dir, Prompt: vPrompt, ReportPath: vRep, LogPath: vLog, Timeout: 5 * time.Minute, Env: c.Env,
	})
	if err != nil {
		c.Eprintf("  verifier skipped (%v); keeping blockers as reported\n", err)
		return
	}
	marks := review.ParseVerify(body, len(blockers))
	for j, status := range marks {
		if status == "refuted" {
			it := &items[idx[j]]
			it.Introduced = "pre_existing"
			c.Eprintf("  verifier (%s) refuted blocker %s — %s\n", vb.Label(), it.Where, it.Title)
		}
	}
}

// rvDualRequired: --dual/--no-dual decide;
// otherwise a unit whose changes touch the policy's dual paths needs two
// model families until it has a decided review signed by two families.
// A failed, incomplete, overtaken or
// single-family attempt does not count, and neither --cmd nor a
// single-family --record pass may stand in for the second family.
func rvDualRequired(c *Ctx, mc *modelcfg.Config, pol *policy.Policy, u *state.Unit, g *gitx.Git, head string) bool {
	if d := c.Args.OptBool("dual"); d != nil {
		return *d
	}
	for _, r := range rvHistory(u) {
		if !r.Overtaken() && (r.Verdict == model.VerdictPass || r.Verdict == model.VerdictBlock) && !runner.IsLight(mc, r.Reviewer) &&
			len(rvFamilies(mc, rvReviewers(r.Reviewer))) >= 2 {
			return false
		}
	}
	files, err := g.DiffNames(u.ForkPoint, head, true)
	return err == nil && pol.Review.WantsDual(files)
}

// rvReviewers splits a recorded reviewer such as "<model> + <model>".
func rvReviewers(reviewer string) []string {
	var out []string
	for _, r := range strings.FieldsFunc(reviewer, func(r rune) bool { return r == '+' || r == ',' }) {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

// rvFamilies is the set of model families of reviewers.
func rvFamilies(mc *modelcfg.Config, reviewers []string) map[string]bool {
	fams := map[string]bool{}
	for _, m := range reviewers {
		if f, ok := runner.FamilyOf(mc, m); ok {
			fams[f] = true
		}
	}
	return fams
}

// rvSecond is a reviewer of another family than primary's: the first
// policy L1 model of another family that may sign off, else the model
// configuration's key.<family> (review.dual_second for the second family
// of a dual review, review.fallback for the reviewer a failing default
// hands the round to).
func rvSecond(mc *modelcfg.Config, pol *policy.Policy, key string, primary runner.Backend, has func(string) bool) (runner.Backend, error) {
	fam := runner.Family(mc, primary)
	for _, m := range pol.Review.L1.Models {
		b, err := runner.Resolve(mc, m, "")
		if f := runner.Family(mc, b); err == nil && f != "" && f != fam && !runner.IsLight(mc, b.Model) {
			return b, nil
		}
	}
	return runner.OtherFamily(mc, key, primary, has)
}

// startBackgroundReview launches an L1 review for `check`: unless
// TRAIN_AUTO_REVIEW is off, the tree is dirty, or head was already reviewed
// or is being reviewed, it starts `<prog> -C <main> review <unit> --at
// <head>` detached and registers review.started under the ledger lock, so
// the review cannot record its result first. It returns the line to print
// ("" when nothing was started). Once the unit's review-head budget is
// spent nothing starts automatically; the line says who decides.
//
// The CLI calls it from `check` after the "Checking unit ..." line, unless
// --no-review: line, err := startBackgroundReview(c, unit, head, dirty).
func startBackgroundReview(c *Ctx, unit, head string, dirty bool) (string, error) {
	switch strings.ToLower(rvGetenv(c, "TRAIN_AUTO_REVIEW")) {
	case "0", "false", "no", "off":
		return "", nil
	}
	st, err := c.State()
	if err != nil {
		return "", err
	}
	u := st.Units[unit]
	if u == nil || dirty || head == u.ForkPoint || u.Owner == state.OwnerPython {
		return "", nil
	}
	content, err := c.GitAt(u.Worktree).Tree(head)
	if err != nil {
		return "", nil
	}
	for _, r := range rvHistory(u) {
		if !r.Overtaken() && (r.SHA == head || r.Content == content) && (r.Verdict == model.VerdictPass || r.Verdict == model.VerdictBlock) {
			return "", nil
		}
	}
	if review.InFlight(u.ReviewRunning, head, c.Now()) {
		return "", nil
	}
	review.CancelStale(u.ReviewRunning, head)
	pol, err := c.Policy()
	if err != nil {
		return "", err
	}
	if rules.HeadBudgetSpent(u, content, pol) {
		return fmt.Sprintf("L1 review of %s not started: unit '%s' has used its %d review heads; the owner decides (`%s`).",
			review.Short(head), unit, pol.Review.L1.MaxHeads, c.Remedy("verdict", unit)), nil
	}
	m := rvGetenv(c, "TRAIN_REVIEW_MODEL")
	if m == "" && len(pol.Review.L1.Models) > 0 {
		m = pol.Review.L1.Models[0]
	}
	mc, err := c.Models()
	if err != nil {
		return fmt.Sprintf("L1 review of %s not started: %v", review.Short(head), err), nil
	}
	if m != "" {
		if _, err := runner.Resolve(mc, m, ""); err != nil {
			return "", nil
		}
	} else {
		// The tier is not known before triage: every L1 key must be
		// configured, and one of them must have its CLI on PATH.
		usable := false
		for _, key := range []string{modelcfg.KeyL1S, modelcfg.KeyL1M, modelcfg.KeyL1L, modelcfg.KeySensitive} {
			_, err := runner.Pick(mc, key, "", rvHas(c))
			if modelcfg.IsMissing(err) {
				return fmt.Sprintf("L1 review of %s not started: %v", review.Short(head), err), nil
			}
			usable = usable || err == nil
		}
		if !usable {
			return "", nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(c.Ledger.LogsDir(), 0o755); err != nil {
		return "", err
	}
	log := filepath.Join(c.Ledger.LogsDir(), fmt.Sprintf("review-%s-auto-%s.log", rvLabel(unit), rvStamp(c)))
	argv := []string{exe, "-C", c.Repo.Main, "review", unit, "--at", head}
	_, err = c.Update(func(*state.State) (*model.Event, error) {
		pid, err := review.Spawn(c.Context, argv, c.Repo.Main, c.Env, log)
		if err != nil {
			return nil, err
		}
		ev, err := model.New(model.UnitSubject(unit), model.ReviewStarted{Level: model.ReviewL1, SHA: head, PID: pid, Log: log, Background: true})
		ev.Content = content
		return &ev, err
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("L1 review of %s started alongside (log: %s); blocking findings arrive as a note on this unit.", review.Short(head), log), nil
}

// cancelBackgroundReview terminates an in-flight background L1 review of head
// (for example when `check` fails) and clears review_running so it neither
// wastes compute nor burns a review-head slot on broken code.
func cancelBackgroundReview(c *Ctx, unit, head, reason string) bool {
	st, err := c.State()
	if err != nil {
		return false
	}
	u := st.Units[unit]
	if u == nil || u.ReviewRunning == nil || (head != "" && u.ReviewRunning.SHA != head) {
		return false
	}
	pid := u.ReviewRunning.PID
	sha := u.ReviewRunning.SHA
	killed := review.CancelStale(u.ReviewRunning, "")
	_, _ = c.Update(func(st *state.State) (*model.Event, error) {
		cur := st.Units[unit]
		if cur == nil || cur.ReviewRunning == nil || cur.ReviewRunning.PID != pid {
			return nil, nil
		}
		ev, err := model.New(model.UnitSubject(unit), model.ReviewFailed{Level: model.ReviewL1, SHA: sha, PID: pid, Reason: reason})
		return &ev, err
	})
	return killed
}

// waitBackgroundReview blocks until an in-flight background L1 review of head
// finishes (or exits / times out), returning the latest state.
func waitBackgroundReview(c *Ctx, unit, head string, timeout time.Duration) (*state.State, error) {
	if timeout <= 0 {
		if pol, err := c.Policy(); err == nil && pol.Review.L1.Timeout.D() > 0 {
			timeout = pol.Review.L1.Timeout.D()
		} else {
			timeout = policy.DefaultReviewTimeout
		}
	}
	deadline := time.Now().Add(timeout)
	printed := false
	for {
		st, err := c.State()
		if err != nil {
			return nil, err
		}
		u := st.Units[unit]
		if u == nil {
			return nil, Failf("unit '%s' is not registered", unit)
		}
		if u.Review != nil && u.Review.SHA == head && (u.Review.Verdict == model.VerdictPass || u.Review.Verdict == model.VerdictBlock) {
			return st, nil
		}
		if !review.InFlight(u.ReviewRunning, head, c.Now()) {
			return st, nil
		}
		if !printed {
			fmt.Fprintf(c.Stderr, "  waiting for in-flight L1 review of '%s' @ %s (pid %d)...\n", unit, review.Short(head), u.ReviewRunning.PID)
			printed = true
		}
		if time.Now().After(deadline) {
			return st, Failf("timed out waiting for L1 review of '%s' @ %s after %s", unit, review.Short(head), timeout)
		}
		select {
		case <-c.Context.Done():
			return st, c.Context.Err()
		case <-time.After(1 * time.Second):
		}
	}
}
