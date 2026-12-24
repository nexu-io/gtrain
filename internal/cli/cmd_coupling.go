package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/checkrun"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/modelcfg"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

// `coupling`.

func init() {
	register(Command{
		Name:    "coupling",
		Group:   GroupGate,
		Summary: "run or record the L2 cross-unit coupling review of a train",
		Spec: Spec{
			Flags: []Flag{
				{Name: "train", Kind: Value, Help: "Target train branch"},
				{Name: "model", Kind: Value, Help: "Review model: a model ID or an alias of the model configuration (or env TRAIN_REVIEW_MODEL; default: the configured review.l2)"},
				{Name: "runner", Kind: Value, Default: runner.Auto, Choices: []string{runner.Auto, runner.Codex, runner.Claude, runner.Agy}, Help: "CLI runner backend (default: auto-detect from model)"},
				{Name: "cmd", Kind: Value, Help: "Custom read-only review command (receives prompt on stdin)"},
				{Name: "print-prompt", Kind: Bool, Help: "Print L2 coupling prompt for native subagent review"},
				{Name: "force-llm", Kind: Bool, Help: "Run LLM L2 review even for a single-unit train"},
				{Name: "record", Kind: Value, Choices: []string{model.VerdictPass, model.VerdictBlock}, Help: "Record coordinator-verified coupling verdict"},
				{Name: "summary", Kind: Value, Help: "Summary when using --record"},
				{Name: "reviewer", Kind: Value, Help: "Model that reviewed, required with --record (scouting tier is rejected)"},
				{Name: "reviewed-sha", Kind: Value, Help: "Train commit the reviewer inspected, required with --record pass; its content must equal the train head"},
				{Name: "no-restack", Kind: Bool, Help: "Review a stale stacked train as it is instead of replaying it first"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "Reviewer timeout (default: policy review.l2.timeout); a timeout is UNKNOWN"},
			},
		},
		Run: runCoupling,
	})
}

// rvRestackStale replays a stale stacked train onto its parent before
// coupling reads it. When the restack hook is nil, a stale train is refused
// with the restack remedy instead of being reviewed as it is.
var rvRestackStale func(c *Ctx, t *state.Train) error

// rvEphemeralWorktree checks commit out detached and locked in a throwaway
// worktree under ~/code/.worktree/<repo>.
func rvEphemeralWorktree(c *Ctx, commit string) (string, func(), error) {
	g := c.Git()
	if err := os.MkdirAll(c.WorktreeBase(), 0o755); err != nil {
		return "", nil, err
	}
	checkrun.SweepOrphans(g, c.WorktreeBase())
	pid := os.Getpid()
	wt := filepath.Join(c.WorktreeBase(), fmt.Sprintf(".train-ops-%d-%d", pid, time.Now().UnixMilli()))
	if err := g.WorktreeAdd(wt, commit, gitx.WorktreeAddOptions{Detach: true, LockReason: fmt.Sprintf("train pid %d", pid)}); err != nil {
		return "", nil, Failf("could not create a throwaway worktree for %s: %v", commit, err)
	}
	return wt, func() {
		_ = g.WorktreeRemove(wt, 2)
		_ = g.WorktreePrune()
	}, nil
}

func runCoupling(c *Ctx) error {
	a := c.Args
	out := rvOut(c)
	st, err := c.State()
	if err != nil {
		return err
	}
	t, err := c.ResolveTrain(st, a.String("train"))
	if err != nil {
		return err
	}
	if (t.StaleReason != "" || t.ParentTrain != "") && !a.Bool("no-restack") && rvGetenv(c, "TRAIN_AUTO_RESTACK") != "0" {
		if rvRestackStale == nil {
			return Failf("%s is stale (%s); replay it first with `%s`, or pass --no-restack to review it as it is", t.Branch, t.StaleReason, c.Remedy("restack", t.Branch))
		}
		if err := rvRestackStale(c, t); err != nil {
			return err
		}
		if st, err = c.State(); err != nil {
			return err
		}
		branch := t.Branch
		if t = st.Train(branch); t == nil {
			return Failf("train '%s' not found in state", branch)
		}
	}
	branch := t.Branch
	subj := model.TrainSubject(branch)
	if !t.Reviewable() {
		return Failf("%s has no boarded units", branch)
	}
	pol, err := c.Policy()
	if err != nil {
		return err
	}
	g := c.Git()
	sha, err := g.RevParse(branch)
	if err != nil {
		return Failf("cannot resolve git commit ref: %s", branch)
	}
	content, err := g.Tree(sha)
	if err != nil {
		return err
	}
	surface := review.ComputeSurface(t, pol.Review.Chokepoints)
	stem := fmt.Sprintf("L2-%s-%s", rvLabel(strings.ReplaceAll(strings.TrimPrefix(branch, "train/"), "/", "-")), review.Short(sha))
	reviewsDir := filepath.Join(c.Ledger.LogsDir(), "reviews")
	started := c.Now()
	p := model.ReviewFinished{Level: model.ReviewL2, SHA: sha, ReviewedSHA: sha, Converges: true}
	// seen is the review this one continues from. Another that is recorded
	// while this one runs overtakes it.
	seen := ""
	if t.CouplingPrev != nil {
		seen = t.CouplingPrev.Event
	}

	// answer reports what the ledger now says of this content: this review
	// under the rules, or the newer one that overtook it.
	answer := func(after *state.State, root model.Event, limited bool) error {
		result := model.UNKNOWN
		if at := after.Train(branch); at != nil && at.Coupling.BoundTo(content, sha) {
			result = after.L2Status(at)
		}
		if p.Overtaken {
			fmt.Fprintf(out, "L2 coupling review of %s @ %s was overtaken by a newer review; kept in history only.\n", branch, review.Short(sha))
		}
		rvReportCoupling(c, out, root, limited)
		switch result {
		case model.PASS:
			if p.Verdict == model.VerdictBlock && !p.Overtaken {
				c.Eprintf("  the reviewer blocked, but no finding is an open blocker (file:line, trigger, repro, a blocking category, real-path=yes and introduced=new); they are suggestions or follow-ups and do not block\n")
			}
			fmt.Fprintf(out, "L2 coupling review PASSED @ %s\n", review.Short(sha))
			return nil
		case model.FAIL:
			for _, f := range after.OpenTrainBlockers(branch) {
				c.Eprintf("  %s %s — %s\n", f.P, f.Where, f.Title)
			}
			c.Eprintf("L2 coupling review BLOCKED; drop conflicting unit via `%s drop <unit> --restore-worktree` or fix.\n", c.Prog)
			return Exit(model.ExitFail)
		}
		c.Eprintf("L2 coupling review INCOMPLETE (no VERDICT line in the report; re-run: %s)\n", c.Remedy("coupling", "--train", branch))
		return Exit(model.ExitUnknown)
	}

	// A train on a sync layer is never auto-passed: the layer had no L1 review.
	single := len(t.Units) == 1 && t.Sync == nil && !a.Bool("force-llm") && a.String("record") == "" && !a.Bool("print-prompt")
	if single {
		// A single-unit train has no cross-unit coupling; its L1 review covers it.
		if err := c.RequireGo(subj, t.Owner); err != nil {
			return err
		}
		if p.ReportPath, err = rvUniquePath(reviewsDir, stem, ".md"); err != nil {
			return err
		}
		p.Verdict, p.Auto = model.VerdictPass, true
		p.Summary = fmt.Sprintf("Single-unit train (%s); covered by L1 review", t.Units[0].Name)
		if err := os.WriteFile(p.ReportPath, []byte(fmt.Sprintf("# L2 Coupling (%s @ %s)\n\n%s\n\nVERDICT: PASS\n", branch, sha, p.Summary)), 0o644); err != nil {
			return err
		}
		after, root, err := rvCommitCoupling(c, subj, content, sha, seen, started, &p)
		if err != nil {
			return err
		}
		if p.Overtaken {
			// A review recorded meanwhile decides, not this pass.
			return answer(after, root, false)
		}
		fmt.Fprintf(out, "L2 coupling auto-PASSED (%s).\n", p.Summary)
		return nil
	}

	// The round continues from the train's latest decided L2 review: its
	// open blockers are accounted for, and only what changed since is new.
	limited := rules.CouplingBudgetSpent(t, content, pol)
	guidance, err := repositoryGuidance(g, sha)
	if err != nil {
		return err
	}
	in := review.L2Input{
		RepositoryGuidance: guidance,
		Repo:               c.Repo.Name, Train: t, Head: sha, Surface: surface, Chokepoints: pol.Review.Chokepoints,
		Prev: t.CouplingPrev, Open: st.OpenTrainBlockers(branch),
		Head1: rules.CouplingHead(t, content), Max: pol.Review.L2.MaxHeads, Limited: limited, Tags: pol.Review.BlockerTags,
	}
	if prev := in.Prev; prev != nil {
		if b, err := os.ReadFile(prev.ReportPath); err == nil && prev.ReportPath != "" {
			in.PrevReport = string(b)
		}
		if prev.SHA != "" && prev.SHA != sha {
			if changed, err := g.DiffNames(prev.SHA, sha, false); err == nil {
				in.PrevReachable, in.Touched = true, rvUnitsTouching(t, changed)
			}
		}
	}
	prompt, labels := review.L2Prompt(in)
	if a.Bool("print-prompt") {
		if c.JSON {
			return c.PrintJSON(map[string]any{"train": branch, "sha": sha, "content": content, "prompt": prompt})
		}
		c.Printf("%s\n", prompt)
		return nil
	}
	if err := c.RequireGo(subj, t.Owner); err != nil {
		return err
	}
	if p.ReportPath, err = rvUniquePath(reviewsDir, stem, ".md"); err != nil {
		return err
	}

	if rec := a.String("record"); rec != "" {
		reviewer, reviewed, err := rvRecorded(c, g, sha)
		if err != nil {
			return err
		}
		summary := a.String("summary")
		if summary == "" {
			summary = "Cross-unit coupling clean"
			if rec == model.VerdictBlock {
				summary = "Cross-unit conflict"
			}
		}
		text := fmt.Sprintf("# L2 Coupling (%s @ %s)\n\nReviewer: %s\nSummary: %s\n\nVERDICT: %s\n", branch, sha, reviewer, summary, strings.ToUpper(rec))
		if err := os.WriteFile(p.ReportPath, []byte(text), 0o644); err != nil {
			return err
		}
		p.Verdict, p.Reviewer, p.Summary, p.ReviewedSHA, p.Recorded, p.Models = rec, reviewer, summary, reviewed, true, []string{reviewer}
	} else {
		timeout, err := c.Args.Duration("timeout", pol.Review.L2.Timeout.D())
		if err != nil {
			return err
		}
		req := runner.Request{Cmd: a.String("cmd"), ReadOnly: true, Prompt: prompt, ReportPath: p.ReportPath, Timeout: timeout, Env: c.Env,
			LogPath: filepath.Join(c.Ledger.LogsDir(), fmt.Sprintf("coupling-%s-%s.log", rvLabel(strings.TrimPrefix(branch, "train/")), rvStamp(c)))}
		if req.Cmd == "" {
			if req.Backend, err = rvBackend(c, pol.Review.L2, modelcfg.KeyL2); err != nil {
				return err
			}
		}
		wt, cleanup, err := rvEphemeralWorktree(c, sha)
		if err != nil {
			return err
		}
		req.Dir = wt
		// As in L1: a reviewer picked by default that keeps failing hands
		// the round to the default of another model family.
		var fallback *runner.Request
		if req.Cmd == "" && a.String("model") == "" && a.String("runner") == runner.Auto {
			mc, err := c.Models()
			if err != nil {
				cleanup()
				return err
			}
			if alt, err := rvSecond(mc, pol, modelcfg.KeyFallback, req.Backend, rvHas(c)); err == nil && rvHas(c)(alt.Runner) {
				fb := req
				fb.Backend = alt
				fallback = &fb
			}
		}
		fmt.Fprintf(out, "Running L2 cross-unit coupling review (%d units, %d shared files, %d shared dirs)...\n", len(t.Units), len(surface.SharedFiles), len(surface.SharedDirs))
		res, err := rvRun(c, subj, model.ReviewL2, sha, content, 0, req, nil, fallback, fmt.Sprintf("L2 coupling review of %s", branch))
		if res == nil {
			cleanup()
			if ee := (*ExitError)(nil); errors.As(err, &ee) && ee.Code == model.ExitUnknown {
				c.Eprintf("  re-run: %s\n", c.Remedy("coupling", "--train", branch))
			}
			return err
		}
		cleanup()
		items := review.ParseL2Findings(res.Body, pol.Review.BlockerTags, limited)
		// A blocker whose repro names no command is a suggestion, as in L1.
		// The repro itself is not run here: it is the reviewer's text, and
		// nothing of an L2 review runs outside the reviewer's read-only
		// checkout. The next round answers for it with a PRIOR line.
		for _, d := range review.SanitizeUnrunnableRepros(items, pol.Review.BlockerTags, limited) {
			c.Eprintf("  demoted unrunnable repro to suggestion: %s\n", d)
		}
		p.Verdict, p.Reviewer, p.Summary, p.Models = res.Verdict, res.Reviewer, res.Summary, res.Models
		p.Items, p.Findings, p.Prior = items, review.LegacyFindings(items), review.ParsePrior(res.Body, labels)
		fmt.Fprintf(out, "%s\n\nReport saved: %s\n", strings.TrimSpace(res.Body), p.ReportPath)
	}
	after, root, err := rvCommitCoupling(c, subj, content, sha, seen, started, &p)
	if err != nil {
		return err
	}
	return answer(after, root, limited)
}

// rvUnitsTouching names the boarded units that own one of the changed files,
// in train order.
func rvUnitsTouching(t *state.Train, changed []string) []string {
	is := map[string]bool{}
	for _, f := range changed {
		is[f] = true
	}
	var out []string
	for _, u := range t.Units {
		for _, f := range u.Files {
			if is[f] {
				out = append(out, u.Name)
				break
			}
		}
	}
	return out
}

// rvCommitCoupling records review.finished (L2), from which the
// review-convergence rule derives the train's findings, and, for a decided
// verdict, the L2 receipt bound to the train's tree. As for L1 the receipt
// carries the evidence under the rules (state.L2Status), not the
// reviewer's verdict. seen is the review this one continued from: when
// another was recorded meanwhile, this one accounted for blockers it never
// saw, so it stays in history only (Overtaken) and writes no receipt. It
// returns the state after the commit and the event.
func rvCommitCoupling(c *Ctx, subj model.Subject, content, sha, seen string, started time.Time, p *model.ReviewFinished) (*state.State, model.Event, error) {
	if p.Findings == nil {
		p.Findings = []model.ReviewFinding{}
	}
	p.Elapsed = c.Now().Sub(started).Seconds()
	cm, err := c.Update(func(st *state.State) (*model.Event, error) {
		cur := st.Train(subj.Name)
		if cur == nil {
			return nil, Failf("train '%s' not found in state", subj.Name)
		}
		if err := c.RequireGo(subj, cur.Owner); err != nil {
			return nil, err
		}
		latest := ""
		if cur.CouplingPrev != nil {
			latest = cur.CouplingPrev.Event
		}
		p.Overtaken = latest != seen
		ev, err := model.New(subj, *p)
		ev.Content = content
		return &ev, err
	})
	if err != nil {
		return nil, model.Event{}, err
	}
	root := cm.Events[0]
	if t := cm.State.Train(subj.Name); t != nil && !p.Overtaken {
		if res := cm.State.L2Status(t); res != model.UNKNOWN {
			rvReceipt(c, model.ReviewL2, subj, model.LevelTrain, content, sha, res, started, p.ReportPath, p.Summary)
		}
	}
	if c.JSON {
		return cm.State, root, c.PrintJSON(root)
	}
	return cm.State, root, nil
}

// rvReportCoupling prints what the review-convergence rule derived from an
// L2 review.
func rvReportCoupling(c *Ctx, out io.Writer, root model.Event, limited bool) {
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
		fmt.Fprintf(out, "L2 review budget spent (%d of %d train contents): only real-path data-loss, permission and crash findings block now; the rest are follow-ups listed in the train's PR.\n", exhausted.Used, exhausted.Limit)
	case limited:
		fmt.Fprintf(out, "L2 review budget already spent: only real-path data-loss, permission and crash findings block this round.\n")
	}
}
