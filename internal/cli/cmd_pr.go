package cli

// `pr` : mark the PR ready, or merge it
// through the merge gate (CI receipt PASS on the PR head, PR head = train
// tip, human.confirmed on sensitive paths) with rebase or a merge commit,
// then land. Without --merge it reports like `ci`.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
)

func init() {
	flags := append([]Flag(nil), dlvPRFlags...)
	flags = append(flags,
		Flag{Name: "ready", Kind: Bool, Help: "Mark a draft PR ready for review"},
		Flag{Name: "merge", Kind: Bool, Help: "Merge the PR through the merge gate, then land the train"},
		Flag{Name: "merge-commit", Kind: Bool, Help: "Merge with a merge commit instead of the policy's forge.merge"},
	)
	register(Command{
		Name:    "pr",
		Group:   GroupDelivery,
		Summary: "mark the PR ready or merge it through the merge gate",
		Spec:    Spec{Flags: append(flags, dlvGateFlags...)},
		Run:     runPR,
	})
}

// dlvIsTerminal reports whether r is an interactive terminal.
var dlvIsTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// dlvConfirm asks the person at the terminal to confirm the merge.
func dlvConfirm(c *Ctx, snap forge.Snapshot) bool {
	fmt.Fprintf(c.Stderr, "PR #%d changes sensitive paths and no human approval covers %s.\nConfirm it as %s? Type 'yes': ",
		snap.Number, delivery.Short(snap.HeadSHA), c.Identity.Actor())
	line, _ := bufio.NewReader(c.Stdin).ReadString('\n')
	return strings.TrimSpace(line) == "yes"
}

func runPR(c *Ctx) error {
	if err := dlvNoForce(c); err != nil {
		return err
	}
	ready, merge := c.Args.Bool("ready"), c.Args.Bool("merge")
	if merge {
		st, err := c.State()
		if err != nil {
			return err
		}
		t, err := c.ResolveTrain(st, c.Args.String("train"))
		if err != nil {
			return err
		}
		p, err := c.Policy()
		if err != nil {
			return err
		}
		if t.Squash != nil || p.Forge.PerPRSquash {
			return mergeSquash(c, t)
		}
	}
	ci, err := dlvFetch(c)
	if err != nil {
		return err
	}
	t := ci.train
	if (ready || merge) && t == nil {
		return Failf("--ready and --merge need the PR's train: pass --train <train>")
	}
	if ready || merge {
		if err := c.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
			return err
		}
	}
	if err := dlvObserve(c, ci); err != nil {
		return err
	}
	f, snap := ci.forge, &ci.snap
	repo, out := f.Repo(), dlvOut(c)

	var subj model.Subject
	if t != nil { // a plain report needs no train
		subj = model.TrainSubject(t.Branch)
	}
	gated := false
	if ready && snap.Draft {
		if err := dlvMergeGate(c, t.Branch, *snap, fmt.Sprintf("mark PR #%d ready", snap.Number)); err != nil {
			return err
		}
		gated = true
		err := f.Ready(c.Context, snap.Number)
		switch {
		case errors.Is(err, forge.ErrUnsupported) && repo.Kind == forge.Managed:
			return Failf("%s is Managed-governed (`forge-helper gh pr` does not expose `ready`); re-dispatch with `%s` or mark ready in GitHub UI.",
				repo.Slug, c.Remedy("dispatch", "--ready"))
		case err != nil:
			return Failf("%v", err)
		}
		snap.Draft = false
		if _, err := c.Commit(model.MustNew(subj, model.PRReady{Number: snap.Number})); err != nil {
			return err
		}
		fmt.Fprintf(out, "Marked PR #%d ready for review.\n", snap.Number)
		if merge {
			// The gate judged the draft, whose mergeability Forgejo does not
			// report: read it again before merging.
			s, err := f.Snapshot(c.Context, snap.Number)
			if err != nil {
				return Failf("re-reading PR #%d after marking it ready: %v", snap.Number, err)
			}
			if delivery.Conflicting(s.Mergeable) {
				return Failf("refusing to merge PR #%d: it has merge conflicts with %s (run `%s` + `%s`)", snap.Number, s.BaseRef,
					c.Remedy("restack"), c.Remedy("dispatch"))
			}
		}
	}
	if !merge {
		return dlvReport(c, ci, false)
	}

	if snap.State == "MERGED" { // re-entry: the merge went through, landing did not
		fmt.Fprintf(out, "PR #%d is already merged.\n", snap.Number)
		return dlvLand(c, t.Branch, true, false, snap.HeadSHA, snap.MergeCommit)
	}
	if !gated {
		if err := dlvMergeGate(c, t.Branch, *snap, fmt.Sprintf("merge PR #%d", snap.Number)); err != nil {
			return err
		}
	}

	pol, err := c.Policy()
	if err != nil {
		return err
	}
	style := pol.Forge.Merge
	if c.Args.Bool("merge-commit") {
		style = "merge"
	}
	if t.Sync != nil && style != "merge" {
		style = "merge"
		fmt.Fprintln(out, "This train carries an upstream sync; merging with a merge commit so the sync keeps its upstream parent.")
	}
	if snap.Draft && repo.Kind == forge.GitHub {
		if err := f.Ready(c.Context, snap.Number); err != nil {
			return Failf("%v", err)
		}
	}
	err = f.Merge(c.Context, forge.MergeRequest{Number: snap.Number, Style: style})
	switch {
	case errors.Is(err, forge.ErrUnsupported) && repo.Kind == forge.Managed:
		return Failf("%s is Managed-governed (the Managed bot App does not merge PRs directly). Merge PR #%d via rebase/merge-commit in GitHub after review approval, then run `%s`.",
			repo.Slug, snap.Number, c.Remedy("land", "--merged"))
	case err != nil:
		return Failf("%v", err)
	}
	ev := model.MustNew(subj, model.PRMerged{Number: snap.Number, Style: style, Head: snap.HeadSHA})
	ev.Content, _ = c.Git().Tree(snap.HeadSHA)
	if _, err := c.Commit(ev); err != nil {
		return err
	}
	fmt.Fprintf(out, "Merged PR #%d via %s.\n", snap.Number, style)
	merged := ""
	if s, err := f.Snapshot(c.Context, snap.Number); err == nil {
		merged = s.MergeCommit // what a rebase onto a moved base became
	}
	return dlvLand(c, t.Branch, true, false, snap.HeadSHA, merged)
}

// dlvMergeGate passes the merge gate of branch for snap's PR (what says
// what for): a missing human confirmation may be given at an interactive
// terminal when no agent identity is set; anything else not PASS needs
// --override --reason.
func dlvMergeGate(c *Ctx, branch string, snap forge.Snapshot, what string) error {
	subj := model.TrainSubject(branch)
	v, err := c.Verdict(judge.GateMerge, subj)
	if err != nil {
		return err
	}
	if v.Result != model.PASS && dlvHumanMissing(v) && !c.Identity.IsAgent() && dlvIsTerminal(c.Stdin) && dlvConfirm(c, snap) {
		ev := model.MustNew(subj, model.HumanConfirmed{Gate: string(judge.GateMerge), Source: "tty", Login: c.Identity.Actor(), Number: snap.Number, Head: snap.HeadSHA})
		ev.Content, _ = c.Git().Tree(snap.HeadSHA)
		if _, err := c.Commit(ev); err != nil {
			return err
		}
		if v, err = c.Verdict(judge.GateMerge, subj); err != nil {
			return err
		}
	}
	if v.Result == model.PASS {
		return nil
	}
	if !c.Args.Bool("override") {
		return dlvRefuse(c, v, fmt.Sprintf("refusing to %s: merge gate is %s on %s; fix what it lists or pass --override --reason \"<why>\"",
			what, v.Result, branch))
	}
	return dlvOverride(c, v, "--override")
}

// dlvHumanMissing reports whether a human confirmation keeps v from PASS.
func dlvHumanMissing(v judge.Verdict) bool {
	for _, it := range dlvBlocking(v) {
		if it.Kind == judge.ItemHuman {
			return true
		}
	}
	return false
}
