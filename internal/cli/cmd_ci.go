package cli

// `ci`  and the forge helpers that
// `pr` shares: find the train's PR, read its snapshot, record what was
// observed (ci.observed with a CI receipt bound to the PR head, and
// human.confirmed for non-bot approvals), print the status report.

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Flags `ci` and `pr` share.
var dlvPRFlags = []Flag{
	{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "Target train branch"},
	{Name: "pr", Kind: Value, Metavar: "PR", Help: "Explicit PR number"},
	{Name: "remote", Kind: Value, Metavar: "REMOTE", Help: "Git remote (default: policy forge.remote, origin)"},
	{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "Timeout of each forge call (default: policy forge.timeout / forge.mutate_timeout)"},
}

func init() {
	register(Command{
		Name:    "ci",
		Group:   GroupDelivery,
		Summary: "record the PR's remote CI and attribute failures to units",
		Spec: Spec{Flags: append(append([]Flag(nil), dlvPRFlags...),
			Flag{Name: "all-checks", Kind: Bool, Help: "List passing checks in addition to failing/pending"},
		)},
		Run: runCI,
	})
}

func runCI(c *Ctx) error {
	ci, err := dlvFetch(c)
	if err != nil {
		return err
	}
	if err := dlvObserve(c, ci); err != nil {
		return err
	}
	return dlvReport(c, ci, c.Args.Bool("all-checks"))
}

// dlvCI is one look at the train's PR.
type dlvCI struct {
	train *state.Train // nil when no train is known (--pr only)
	forge forge.Forge
	snap  forge.Snapshot
	local string // local train tip, "" when the branch is gone
}

// dlvOut is where human-readable lines go: stderr when stdout carries JSON.
func dlvOut(c *Ctx) io.Writer {
	if c.JSON {
		return c.Stderr
	}
	return c.Stdout
}

// dlvTimeout is --timeout (0: the policy's).
func dlvTimeout(c *Ctx) (time.Duration, error) {
	if c.Args.String("timeout") == "" {
		return 0, nil
	}
	return c.Args.Duration("timeout", 0)
}

// dlvForge is the forge of remote (default: the policy's) with every call
// bounded by timeout when one is given.
func dlvForge(c *Ctx, remote string, timeout time.Duration) (forge.Forge, error) {
	if c.opts.Forge != nil {
		return c.opts.Forge, nil
	}
	pol, err := c.Policy()
	if err != nil {
		return nil, err
	}
	fp := pol.Forge
	if (remote == "" || remote == fp.Remote) && timeout <= 0 {
		return c.Forge()
	}
	if remote != "" {
		fp.Remote = remote
	}
	if timeout > 0 {
		fp.Timeout, fp.MutateTimeout = policy.Duration(timeout), policy.Duration(timeout)
	}
	url, err := c.Git().RemoteURL(fp.Remote)
	if err != nil {
		return nil, Failf("cannot read remote %s: %v", fp.Remote, err)
	}
	repo, err := forge.Route(fp.Remote, url, fp, c.Env)
	if err != nil {
		return nil, err
	}
	return forge.New(repo, fp, c.Repo.Main, c.Env)
}

// dlvFetch resolves the train (only when one is named or active; with --pr
// a resolution error is ignored), finds its PR and reads it.
func dlvFetch(c *Ctx) (*dlvCI, error) {
	st, err := c.State()
	if err != nil {
		return nil, err
	}
	number, err := c.Args.Int("pr", 0)
	if err != nil {
		return nil, err
	}
	ci := &dlvCI{}
	explicit := c.Args.String("train")
	if explicit != "" || c.Session != "" || st.ActiveTrain != "" {
		if ci.train, err = c.ResolveTrain(st, explicit); err != nil {
			if number == 0 {
				return nil, err
			}
			ci.train = nil
		}
	}
	timeout, err := dlvTimeout(c)
	if err != nil {
		return nil, err
	}
	if ci.forge, err = dlvForge(c, c.Args.String("remote"), timeout); err != nil {
		return nil, err
	}
	if number == 0 && ci.train != nil {
		number = ci.train.PR.Number
		if number == 0 {
			if prs, err := ci.forge.ListOpen(c.Context); err == nil {
				if n := delivery.FindPR(prs, ci.train.Branch); n != 0 {
					number = n
				}
			}
		}
	}
	if number == 0 {
		return nil, Failf("no remote PR found for this train (run `%s` first or pass `--pr <num>`)", c.Remedy("dispatch"))
	}
	if ci.snap, err = ci.forge.Snapshot(c.Context, number); err != nil {
		return nil, Failf("%v", err)
	}
	// The PR belongs to the train only when it is the recorded PR (or, with
	// none recorded, its head is the train branch) and its head is not
	// another branch: another PR, even an older one from the same branch,
	// must never be recorded on, merged for or land this train.
	if t := ci.train; t != nil {
		head := ci.snap.HeadRef
		belongs := head == t.Branch || (head == "" && t.PR.Number != 0)
		if t.PR.Number != 0 && number != t.PR.Number {
			belongs = false
		}
		if !belongs {
			of := t.Branch
			if t.PR.Number != 0 {
				of = fmt.Sprintf("%s (#%d)", t.Branch, t.PR.Number)
			}
			if explicit != "" {
				return nil, Failf("PR #%d (head %s) is not the PR of %s", number, dlvOr(head, "unknown"), of)
			}
			fmt.Fprintf(c.Stderr, "  note: PR #%d (head %s) is not the PR of %s; nothing is recorded on the train\n", number, dlvOr(head, "unknown"), of)
			ci.train = nil
		}
	}
	if ci.train != nil {
		if ci.snap.URL == "" {
			ci.snap.URL = ci.train.PR.URL
		}
		ci.local, _ = c.Git().RevParse(ci.train.Branch)
	}
	return ci, nil
}

// dlvObserve records what the forge said about a Go-managed train: a
// ci.observed (with a CI receipt bound to the tree of the PR head) when
// anything changed since the last one, and a human.confirmed for each
// non-bot approval of the PR head not recorded yet.
func dlvObserve(c *Ctx, ci *dlvCI) error {
	t, snap := ci.train, ci.snap
	if t == nil {
		return nil
	}
	if t.Owner == state.OwnerPython {
		fmt.Fprintf(c.Stderr, "  note: %s is managed by legacy state; this CI observation is not recorded\n", t.Branch)
		return nil
	}
	subj := model.TrainSubject(t.Branch)
	content := ""
	if snap.HeadSHA != "" {
		content, _ = c.Git().Tree(snap.HeadSHA) // unknown locally: no receipt, unbound event
	}
	var evs []model.Event
	obs := delivery.Observation(snap)
	if !delivery.SameObservation(t.CI, obs) || (content != "" && t.CI.Receipt == "") {
		if content != "" {
			now := model.FormatTime(c.Now())
			pass, fail, pend := dlvCount(snap.Checks)
			rc := &model.Receipt{
				Kind: model.ReceiptCI, Check: model.CIReceiptCheck, Content: content, Commit: snap.HeadSHA, Subject: subj, Level: "train",
				Result: obs.Result, ExitCode: obs.Result.ExitCode(), Problems: obs.Problems, Origin: "forge", Actor: c.Identity.Actor(),
				Started: now, Finished: now, Log: snap.URL,
				Tail: fmt.Sprintf("PR #%d (%s): %d pass, %d fail, %d pending", snap.Number, snap.State, pass, fail, pend),
			}
			if err := c.Ledger.Receipts().Put(rc); err != nil {
				return err
			}
			obs.Receipt = rc.ID
		}
		ev := model.MustNew(subj, obs)
		ev.Content = content
		evs = append(evs, ev)
	}
	for _, r := range delivery.Approvals(snap, snap.HeadSHA) {
		if delivery.Confirmed(t, "pr-approval", r.Author, snap.HeadSHA) {
			continue
		}
		ev := model.MustNew(subj, model.HumanConfirmed{Gate: string(judge.GateMerge), Source: "pr-approval", Login: r.Author, Number: snap.Number, Head: snap.HeadSHA})
		ev.Content = content
		evs = append(evs, ev)
	}
	if len(evs) == 0 {
		return nil
	}
	_, err := c.CommitAll(evs)
	return err
}

func dlvCount(checks []forge.Check) (pass, fail, pend int) {
	for _, ch := range checks {
		switch ch.Bucket {
		case forge.BucketPass:
			pass++
		case forge.BucketFail:
			fail++
		default:
			pend++
		}
	}
	return
}

func dlvOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// dlvPyRepr prints the snapshot's mergeable in the legacy format.
func dlvPyRepr(m string) string {
	switch m {
	case "true":
		return "True"
	case "false":
		return "False"
	case "":
		return "None"
	}
	return m
}

// dlvReport prints the `ci` report (or its JSON) and exits 1 when a
// check fails.
func dlvReport(c *Ctx, ci *dlvCI, allChecks bool) error {
	pol, err := c.Policy()
	if err != nil {
		return err
	}
	snap := ci.snap
	suspects, unattributed := delivery.Attribute(ci.train, snap, &pol.Scopes)
	blockers := delivery.Blockers(snap, ci.local, c.Prog)
	pass, fail, pend := dlvCount(snap.Checks)
	exit := Exit(0)
	if fail > 0 {
		exit = Exit(model.ExitFail)
	}
	if c.JSON {
		raw, err := json.Marshal(snap)
		if err != nil {
			return err
		}
		out := map[string]any{}
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		if blockers == nil {
			blockers = []string{}
		}
		out["suspect_units"], out["unattributed_checks"], out["gate_ready"], out["blockers"] = suspects, unattributed, len(blockers) == 0, blockers
		if err := c.PrintJSON(out); err != nil {
			return err
		}
		return exit
	}
	w := c.Stdout
	draft := ""
	if snap.Draft {
		draft = " [DRAFT]"
	}
	fmt.Fprintf(w, "PR #%d%s (%s) : %s\n", snap.Number, draft, snap.State, snap.URL)
	fmt.Fprintf(w, "Branch     : %s (%s) -> %s  mergeable=%s\n", snap.HeadRef, delivery.Short(snap.HeadSHA), snap.BaseRef, dlvPyRepr(snap.Mergeable))
	fmt.Fprintf(w, "CI Checks  : %d pass, %d fail, %d pending (total %d)\n", pass, fail, pend, len(snap.Checks))
	for _, ch := range snap.Checks {
		if ch.Bucket == forge.BucketPass && !allChecks {
			continue
		}
		tag := map[string]string{forge.BucketPass: "PASS", forge.BucketFail: "FAIL"}[ch.Bucket]
		if tag == "" {
			tag = "PEND"
		}
		url := ""
		if ch.URL != "" && ch.Bucket == forge.BucketFail {
			url = "  " + ch.URL
		}
		fmt.Fprintf(w, "  [%s] %s (%s)%s\n", tag, ch.Name, ch.State, url)
	}
	if n := len(snap.Reviews); n > 0 {
		var parts []string
		for _, r := range snap.Reviews[max(0, n-6):] {
			parts = append(parts, fmt.Sprintf("@%s:%s", r.Author, r.State))
		}
		fmt.Fprintf(w, "Reviews    : %s\n", strings.Join(parts, ", "))
	}
	if n := len(snap.Comments); n > 0 {
		fmt.Fprintf(w, "Comments   : %d inline review comment(s)\n", n)
		for _, ic := range snap.Comments[:min(8, n)] {
			fmt.Fprintf(w, "  - @%s %s:%d: %s\n", ic.Author, ic.Path, ic.Line, ic.Body)
		}
	}
	if len(suspects) > 0 {
		fmt.Fprintln(w, "\nSuspect unit attribution (candidate poison-pill eviction):")
		for _, s := range suspects {
			fmt.Fprintf(w, "  ! unit `%s`:\n", s.Unit)
			for _, r := range s.Reasons {
				fmt.Fprintf(w, "      - %s\n", r)
			}
			fmt.Fprintf(w, "      -> Evict & fix without blocking healthy units: %s\n", c.Remedy("drop", s.Unit, "--restore-worktree"))
		}
	}
	if len(unattributed) > 0 {
		fmt.Fprintln(w, "\nFailing checks that do not point at a single unit:")
		for _, ua := range unattributed {
			cands := strings.Join(ua.Candidates, ", ")
			if cands == "" {
				cands = "none by scope"
			}
			fmt.Fprintf(w, "  ? %s  (candidates: %s)\n", ua.Check, cands)
		}
		fmt.Fprintf(w, "      -> Locate the unit: %s bisect --cmd '<command that reproduces the failure>'\n", c.Prog)
	}
	if len(blockers) == 0 {
		fmt.Fprintln(w, "\nGate       : GREEN (all CI checks passed, no blocking reviews)")
	} else {
		fmt.Fprintln(w, "\nGate       : NOT READY")
		for _, b := range blockers {
			fmt.Fprintf(w, "  - %s\n", b)
		}
	}
	return exit
}
