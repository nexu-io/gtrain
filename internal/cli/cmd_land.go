package cli

// `land` : the train is in its base; mark
// it and its units landed, drop unit refs and the local branch, promote the
// stacked child, prune logs/go per policy logs.keep_trains.

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// dlvFetchTimeout bounds `git fetch` of the base before the ancestry check.
const dlvFetchTimeout = 2 * time.Minute

func init() {
	register(Command{
		Name:    "land",
		Group:   GroupDelivery,
		Summary: "close a merged train: clean branches, promote stacked trains, prune logs",
		Spec: Spec{Flags: []Flag{
			{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "Target train branch"},
			{Name: "merged", Kind: Bool, Help: "The PR is merged although the train tip is not in the base (rebased on the remote)"},
			{Name: "force", Kind: Bool, Help: "Skip the ancestry check (recorded on train.landed)"},
		}},
		Run: func(c *Ctx) error {
			return dlvLand(c, c.Args.String("train"), c.Args.Bool("merged"), c.Args.Bool("force"), "", "")
		},
	})
}

// dlvLand lands the train explicit names (or the session's/active one).
// Landing a train that is landed already only repeats the cleanup. head is
// the PR head the forge merged and mergeCommit the base commit it reports
// the PR became ("" from `land`): the release is tagged from them rather
// than from the local branch, which may lag the PR.
func dlvLand(c *Ctx, explicit string, merged, force bool, head, mergeCommit string) error {
	st, err := c.State()
	if err != nil {
		return err
	}
	t, err := c.ResolveTrain(st, explicit)
	if err != nil {
		return err
	}
	branch, subj := t.Branch, model.TrainSubject(t.Branch)
	if err := c.RequireGo(subj, t.Owner); err != nil {
		return err
	}
	g := c.Git()
	pol, err := c.Policy()
	if err != nil {
		return err
	}
	if pol.Forge.PerPRSquash && t.Squash == nil && t.Status != state.TrainLanded {
		return Failf("no squash batch to verify; dispatch first")
	}
	if t.Squash != nil && t.Status != state.TrainLanded {
		if force {
			return Failf("cannot force a squash landing")
		}
		mergeCommit, err = verifySquashLand(c, t)
		if err != nil {
			return err
		}
		merged = true
	} else if b, ok := strings.CutPrefix(t.Base, "origin/"); ok {
		_, _ = g.WithTimeout(dlvFetchTimeout).Run("fetch", "origin", b) // offline: check against what we have
	}
	tip, _ := g.RevParse(branch)
	if !force && !merged && t.Status != state.TrainLanded {
		// Fail closed: without both refs nothing shows the train landed.
		switch {
		case tip == "":
			return Failf("cannot tell whether %s landed: the branch is missing locally. Pass --merged if its PR is merged.", branch)
		case !g.Verify(t.Base):
			return Failf("cannot tell whether %s landed: %s does not resolve. Fetch it, or pass --merged if the PR is merged.", branch, t.Base)
		}
		if in, err := g.IsAncestor(tip, t.Base); err != nil {
			return Failf("cannot tell whether %s landed: %v", branch, err)
		} else if !in {
			return Failf("%s (%s) is not yet an ancestor of %s. Merge the PR via rebase/merge-commit first (or pass --merged if rebased on remote).",
				branch, delivery.Short(tip), t.Base)
		}
	}

	if mergeCommit == "" && t.PR.Number > 0 && relPrefix(c, g, t.Base) != "" {
		// `land --merged` after a merge on the forge: what the PR became
		// decides before any guess from trees or patches.
		if f, err := c.Forge(); err == nil {
			if s, err := f.Snapshot(c.Context, t.PR.Number); err == nil {
				mergeCommit = s.MergeCommit
			}
		}
	}
	shipped := dlvShipped(g, t, tip, head, mergeCommit)

	var notes []string
	var promo delivery.Promotion
	cm, err := c.Update(func(st *state.State) (*model.Event, error) {
		t := st.Train(branch)
		if t == nil {
			return nil, Failf("train '%s' not found in state", branch)
		}
		promo = delivery.Promote(st, branch, t.Base)
		if t.Status == state.TrainLanded {
			return nil, nil
		}
		p := model.TrainLanded{Units: []string{}, Activate: promo.Activate, ActiveTrain: promo.Active, Merged: merged, Forced: force, Shipped: shipped}
		for _, u := range t.Units {
			p.Units = append(p.Units, u.Name)
			if rec := st.Units[u.Name]; rec != nil {
				for _, n := range rec.OpenNotes() {
					notes = append(notes, fmt.Sprintf("Unanswered note on '%s' from %s closed with the unit: %s", u.Name, n.By, n.Text))
				}
			}
		}
		ev := model.MustNew(subj, p)
		if tip != "" {
			ev.Content, _ = g.Tree(tip)
		}
		return &ev, nil
	})
	if err != nil {
		return err
	}
	out := dlvOut(c)
	for _, n := range notes {
		fmt.Fprintln(out, n)
	}

	for _, u := range t.Units {
		_ = g.DeleteRef("refs/train/units/" + u.Name)
	}
	if g.Verify("refs/heads/" + branch) {
		_ = g.BranchDelete(branch, true) // kept when checked out somewhere
	}
	_ = g.WorktreePrune()

	pruned, err := dlvPrune(c, cm.State, branch)
	if err != nil {
		fmt.Fprintf(c.Stderr, "  warning: log retention: %v\n", err)
	}

	fmt.Fprintf(out, "Marked %s as LANDED and cleaned up archived unit refs & worktrees.\n", branch)
	if pruned.Files > 0 {
		fmt.Fprintf(out, "Pruned %d log file(s) (%d bytes) older than the last %d train(s).\n", pruned.Files, pruned.Bytes, len(pruned.KeptTrains))
	}
	release := dlvLandRelease(c, out, g, t.Base, shipped, subj)
	if promo.Child != "" {
		msg := fmt.Sprintf("Stacked child '%s' is ready. ", promo.Child)
		if promo.Activate && promo.Active == promo.Child {
			msg = fmt.Sprintf("Active train switched to stacked child '%s'. ", promo.Child)
		}
		dlvRestackChild(c, out, msg, promo)
	}
	if c.JSON {
		return c.PrintJSON(map[string]any{"train": branch, "landed": true, "merged": merged, "forced": force, "release": release,
			"child": promo.Child, "active_train": cm.State.ActiveTrain, "pruned": map[string]any{"files": pruned.Files, "bytes": pruned.Bytes, "kept_trains": pruned.KeptTrains}})
	}
	return nil
}

// dlvRestackChild replays the stacked child onto its base now, through
// `restack <child>` in-process. Landing is done either way: when restack is
// unavailable or stops (a conflict), its remedy is printed instead.
func dlvRestackChild(c *Ctx, out io.Writer, msg string, promo delivery.Promotion) {
	remedy := c.Remedy("restack", promo.Child)
	rs := Lookup("restack")
	var args *Args
	var err error
	if rs != nil {
		spec := commandSpec(rs)
		args, err = spec.Parse([]string{promo.Child})
	}
	if rs == nil || err != nil {
		fmt.Fprintf(out, "%sIt is replayed onto %s before its next check (or now: `%s`).\n", msg, promo.ChildBase, remedy)
		return
	}
	fmt.Fprintf(out, "%sReplaying it onto %s now.\n", msg, promo.ChildBase)
	sub := *c
	sub.Cmd, sub.Args = rs, args
	switch err := rs.Run(&sub); {
	case errors.Is(err, ErrNotImplemented):
		fmt.Fprintf(out, "It is replayed onto %s before its next check (or now: `%s`).\n", promo.ChildBase, remedy)
	case err != nil:
		fmt.Fprintf(c.Stderr, "  warning: %s was not replayed: %v (finish with `%s`)\n", promo.Child, err, remedy)
	}
}

// dlvPrune applies policy logs.keep_trains to logs/go and records what it
// removed.
func dlvPrune(c *Ctx, st *state.State, branch string) (delivery.Pruned, error) {
	pol, err := c.Policy()
	if err != nil {
		return delivery.Pruned{}, err
	}
	p, err := delivery.PruneLogs(c.Ledger.LogsDir(), st, branch, pol.Logs.KeepTrains)
	if p.Files > 0 {
		if _, cerr := c.Commit(model.MustNew(model.TrainSubject(branch), model.LogsPruned{Files: p.Files, Bytes: p.Bytes, KeptTrains: p.KeptTrains})); cerr != nil && err == nil {
			err = cerr
		}
	}
	return p, err
}

// dlvLandRelease tags the commit the train landed as with the next release
// when policy release.tag_prefix is set. Landing stands either way: when the
// commit cannot be told or the push fails, the remedy is printed. It returns
// the release number, "" when none was tagged.
func dlvLandRelease(c *Ctx, out io.Writer, g *gitx.Git, base, commit string, subj model.Subject) string {
	prefix := relPrefix(c, g, commit, base)
	if prefix == "" {
		return ""
	}
	if commit == "" {
		fmt.Fprintf(c.Stderr, "  warning: no release tagged: cannot tell which commit of %s this train landed as. Tag it with `%s`.\n",
			base, c.Remedy("release", "--commit", "<commit on "+base+">"))
		return ""
	}
	pol, err := c.Policy()
	if err != nil {
		fmt.Fprintf(c.Stderr, "  warning: no release tagged: %v (retry with `%s`)\n", err, c.Remedy("release", "--commit", commit))
		return ""
	}
	r, err := dlvRelease(c, g, prefix, pol.Forge.Remote, base, commit, "", false, subj)
	if err != nil {
		fmt.Fprintf(c.Stderr, "  warning: no release tagged: %v (retry with `%s`)\n", err, c.Remedy("release", "--commit", commit))
		return ""
	}
	dlvReleaseReport(c, out, r)
	return r.Version
}

// dlvShipped is the base commit the train landed as: the merge commit the
// forge reported when it is on the base, else the one the PR head (or the
// local tip) is found as, else what an earlier landing recorded. "" when
// none can be told.
func dlvShipped(g *gitx.Git, t *state.Train, tip, head, mergeCommit string) string {
	if mergeCommit != "" && g.Verify(mergeCommit+"^{commit}") {
		if in, _ := g.IsAncestor(mergeCommit, t.Base); in {
			return mergeCommit
		}
	}
	from := tip
	if head != "" {
		from = head
	}
	if c := dlvLandedCommit(g, from, t.Base); c != "" {
		return c
	}
	return t.Shipped
}
