package assembly

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/state"
)

// The replay engine  rebuilds a train in the detached
// _replay-<train> worktree: the floor (upstream sync merge, contract
// commits) when the base moved, then every kept unit. The train branch
// moves only once every step applied; a conflict pauses the job in the
// ledger (replay.paused) for --continue / --abort.

const (
	stepUnit     = "unit"
	stepContract = "contract"
	stepSync     = "sync"
)

func (e *Env) startReplay(st *state.State, t *state.Train, newBase string, keep []model.TrainUnit, fin model.ReplayFinish) error {
	if pr := st.PendingReplay; pr != nil {
		return Failf("a replay of %s is paused; run `%s restack --continue` or `%s restack --abort` first", pr.Train, e.Prog, e.Prog)
	}
	if pb := st.PendingBoard; pb != nil && pb.Train == t.Branch {
		return Failf("%s has an unfinished board; run `%s board --continue` or `%s board --abort` first", t.Branch, e.Prog, e.Prog)
	}
	if err := e.refuseWhileSyncing(t); err != nil {
		return err
	}
	g := e.git()
	rebased := newBase != t.BaseSHA
	var queue []model.ReplayStep
	dropSync := false
	if t.ContractSHA != "" && rebased {
		lower := t.BaseSHA
		if s := t.Sync; s != nil {
			lower = s.MergeSHA
			if anc, err := g.IsAncestor(s.VendorSHA, newBase); err == nil && anc {
				dropSync = true
				fin.Notes = append(fin.Notes, "the new base already contains the upstream sync, so the train no longer carries it")
			} else {
				rec := *s
				queue = append(queue, model.ReplayStep{Kind: stepSync, MergeSHA: s.MergeSHA, VendorSHA: s.VendorSHA, Record: &rec})
			}
		}
		commits, err := g.RevList("--reverse", lower+".."+t.ContractSHA)
		if err != nil {
			return err
		}
		if len(commits) > 0 {
			queue = append(queue, model.ReplayStep{Kind: stepContract, Commits: commits})
		}
	}
	for _, u := range keep {
		entry := u
		queue = append(queue, model.ReplayStep{Kind: stepUnit, Entry: &entry})
	}

	if err := e.refuseCheckedOut(t.Branch); err != nil {
		return err
	}
	wt := e.replayWorktree(t.Branch)
	if exists(wt) {
		if pid := e.liveOwner(wt); pid != 0 {
			return Failf("a replay of %s is running in %s (pid %d); wait for it to finish", t.Branch, wt, pid)
		}
		// Only a replay worktree a train process left behind is removed.
		if !lockedByTrain(g, wt) {
			return Failf("%s is in the way: it is not a replay worktree left by %s; move it away and run the command again", wt, e.Prog)
		}
		if err := g.WorktreeRemove(wt, 2); err != nil {
			return err
		}
		_ = g.WorktreePrune()
	}
	if err := os.MkdirAll(e.WorktreeBase, 0o755); err != nil {
		return err
	}
	start, contract := newBase, ""
	if t.ContractSHA != "" && !rebased {
		start, contract = t.ContractSHA, t.ContractSHA
	}
	tip, err := g.RevParse(t.Branch)
	if err != nil {
		return err
	}
	if err := g.WorktreeAdd(wt, start, gitx.WorktreeAddOptions{Detach: true, LockReason: lockReason()}); err != nil {
		return err
	}
	job := &model.PendingReplay{
		Train: t.Branch, Worktree: wt, NewBaseSHA: newBase, NewContractSHA: contract, DropSync: dropSync,
		Queue: queue, Done: []model.TrainUnit{}, PreSHA: start, Finish: fin,
		Start: replayStart(t, tip),
	}
	return e.runReplay(t, job)
}

func (e *Env) runReplay(t *state.Train, job *model.PendingReplay) error {
	wg := e.Git(job.Worktree)
	for len(job.Queue) > 0 {
		step := &job.Queue[0]
		pre, err := wg.RevParse("HEAD")
		if err != nil {
			return err
		}
		job.PreSHA = pre
		ok, err := e.applyStep(wg, step)
		if err != nil {
			return err
		}
		if !ok {
			if _, err := e.Commit(model.MustNew(model.TrainSubject(t.Branch), model.ReplayPaused{Pending: *job})); err != nil {
				return err
			}
			// Paused: no process owns it until --continue locks it again.
			g := e.git()
			_ = g.WorktreeUnlock(job.Worktree)
			_ = g.WorktreeLock(job.Worktree, "train paused replay")
			what := "unit '" + stepName(step) + "'"
			switch step.Kind {
			case stepContract:
				what = "the contract commits"
			case stepSync:
				what = "the upstream sync merge"
			}
			return Failf("conflict replaying %s on %s; the train branch is untouched.\n"+
				"  Resolve in: %s  (stage the files; `git cherry-pick --skip` drops a commit that became empty)\n"+
				"  Then run  : %s restack --continue   (or `%s restack --abort`)", what, t.Branch, job.Worktree, e.Prog, e.Prog)
		}
		if err := e.completeStep(wg, job); err != nil {
			return err
		}
	}
	return e.finishReplay(t, job)
}

func stepName(s *model.ReplayStep) string {
	if s.Entry != nil {
		return s.Entry.Name
	}
	return s.Kind
}

func pick(wg *gitx.Git, commits []string) bool {
	if len(commits) == 0 {
		return true
	}
	return wg.CherryPick(commits, gitx.CherryPickOptions{}) == nil
}

// applyStep applies one step; false leaves a conflict in the worktree.
func (e *Env) applyStep(wg *gitx.Git, step *model.ReplayStep) (bool, error) {
	switch step.Kind {
	case stepContract:
		return pick(wg, step.Commits), nil
	case stepSync:
		// The merge's whole change, hand resolutions included; its upstream
		// parent is put back in completeStep.
		return wg.CherryPick([]string{step.MergeSHA}, gitx.CherryPickOptions{Mainline: 1, KeepRedundant: true}) == nil, nil
	}
	entry := step.Entry
	g := e.git()
	// The boarded commits carry any conflict resolution made on the train,
	// so they go first; the unit's own commits are the fallback when what
	// they were resolved against is gone.
	boarded := entry.TrainSHAs
	for _, s := range boarded {
		if !g.Verify(s) {
			boarded = nil
			break
		}
	}
	source, _ := g.RevList("--reverse", "--no-merges", entry.ForkPoint+".."+entry.SourceHead)
	var candidates [][]string
	for _, c := range [][]string{boarded, source} {
		if len(c) > 0 {
			candidates = append(candidates, c)
		}
	}
	if len(candidates) == 0 {
		return false, Failf("no commits recorded for unit '%s'", entry.Name)
	}
	if len(candidates) == 2 && strings.Join(candidates[0], " ") == strings.Join(candidates[1], " ") {
		candidates = candidates[:1]
	}
	for i, c := range candidates {
		if pick(wg, c) {
			if i > 0 {
				entry.ResolvedConflict = false
				e.printf("  note: '%s' replayed from its own commits (its boarded commits no longer apply)\n", entry.Name)
			}
			return true, nil
		}
		_ = wg.CherryPickAbort()
	}
	pick(wg, candidates[0])
	return false, nil
}

func (e *Env) completeStep(wg *gitx.Git, job *model.PendingReplay) error {
	step := job.Queue[0]
	job.Queue = job.Queue[1:]
	post, err := wg.RevParse("HEAD")
	if err != nil {
		return err
	}
	switch step.Kind {
	case stepContract:
		job.NewContractSHA = post
	case stepSync:
		who, err := wg.Out("log", "-1", "--format=%an%x1f%ae%x1f%aI", step.MergeSHA)
		if err != nil {
			return err
		}
		msg, err := wg.Out("log", "-1", "--format=%B", step.MergeSHA)
		if err != nil {
			return err
		}
		parts := strings.SplitN(who, "\x1f", 3)
		for len(parts) < 3 {
			parts = append(parts, "")
		}
		mg := *wg
		mg.Env = wg.Env
		if mg.Env == nil {
			mg.Env = os.Environ()
		}
		mg.Env = proc.Setenv(proc.Setenv(proc.Setenv(append([]string(nil), mg.Env...),
			"GIT_AUTHOR_NAME", parts[0]), "GIT_AUTHOR_EMAIL", parts[1]), "GIT_AUTHOR_DATE", parts[2])
		merged, err := mg.Out("commit-tree", post+"^{tree}", "-p", job.PreSHA, "-p", step.VendorSHA, "-m", strings.TrimSpace(msg))
		if err != nil {
			return Failf("could not rebuild the upstream sync merge: %s", gitMsg(err))
		}
		merged = strings.TrimSpace(merged)
		if _, err := wg.Run("reset", "--hard", merged); err != nil {
			return err
		}
		rec := model.SyncRecord{}
		if step.Record != nil {
			rec = *step.Record
		}
		rec.MergeSHA, rec.ReplayedConflict = merged, step.ResolvedAgain
		job.NewSync, job.NewContractSHA = &rec, merged
	default:
		updated := *step.Entry
		shas, err := wg.RevList("--reverse", job.PreSHA+".."+post)
		if err != nil {
			return err
		}
		updated.TrainSHAs = orEmpty(shas)
		job.Done = append(job.Done, updated)
	}
	return nil
}

// finishReplay moves the train branch, settles evicted units and records
// it all on one ledger line.
func (e *Env) finishReplay(t *state.Train, job *model.PendingReplay) error {
	g := e.git()
	wg := e.Git(job.Worktree)
	final, err := wg.RevParse("HEAD")
	if err != nil {
		return err
	}
	st, err := e.State()
	if err != nil {
		return err
	}
	fin := job.Finish
	// The branch moves only while the train's record is still the one the
	// replay started from, and only from the tip it started from (a
	// compare-and-swap in git).
	moved := trainMoved(st, t.Branch, job)
	if !moved {
		_, err := g.Run("update-ref", "-m", e.Prog+" "+fin.Op, "refs/heads/"+t.Branch, final, job.Start.Tip)
		moved = err != nil
	}
	if moved {
		_ = g.WorktreeRemove(job.Worktree, 2)
		_ = g.WorktreePrune()
		if pr := st.PendingReplay; pr != nil && pr.Train == t.Branch {
			if _, err := e.Commit(model.MustNew(model.TrainSubject(t.Branch), model.ReplayAborted{})); err != nil {
				return err
			}
		}
		return Failf("%s changed while it was being replayed; nothing was moved. Run the command again", t.Branch)
	}
	content, _ := g.Tree(final)
	restacked := model.TrainRestacked{
		Op: fin.Op, BaseSHA: job.NewBaseSHA, Base: fin.Base, ClearParent: fin.Base != "",
		ContractSHA: job.NewContractSHA, Sync: job.NewSync, DropSync: job.DropSync && job.NewSync == nil,
		Units: job.Done, OntoRef: fin.OntoRef, Final: final, Notes: fin.Notes,
	}
	ev := model.MustNew(model.TrainSubject(t.Branch), restacked)
	ev.Content = content
	events := []model.Event{ev}
	var failed []string
	for _, x := range fin.Evicted {
		dropped, problem := e.settleEvicted(st, t.Branch, x, fin.RestoreWorktree)
		if dropped != nil {
			events = append(events, *dropped)
		}
		if problem != "" {
			failed = append(failed, problem)
		}
	}
	if _, err := e.CommitAll(events); err != nil {
		return err
	}
	_ = g.WorktreeRemove(job.Worktree, 2)
	_ = g.WorktreePrune()
	if fin.Op == "drop" {
		var quoted []string
		for _, x := range fin.Evicted {
			quoted = append(quoted, "'"+x.Name+"'")
		}
		e.printf("Evicted %s from %s -> new tip %s (%d unit(s) remain)\n", strings.Join(quoted, ", "), t.Branch, short(final), len(job.Done))
	} else {
		e.printf("Restacked %s onto %s (%s) -> new tip %s\n", t.Branch, fin.OntoRef, short(job.NewBaseSHA), short(final))
	}
	for _, n := range fin.Notes {
		e.printf("Note: %s\n", n)
	}
	if len(failed) > 0 {
		return Failf("%s", strings.Join(failed, "\n"))
	}
	return nil
}

// settleEvicted: the unit leaves the train,
// back to an open worktree at its boarded head with --restore-worktree,
// evicted (notes closed) otherwise. A worktree that cannot be restored
// leaves the unit evicted and says how to restore it by hand.
func (e *Env) settleEvicted(st *state.State, train string, x model.ReplayEvicted, restore bool) (*model.Event, string) {
	u := st.Units[x.Name]
	if u == nil {
		return nil, ""
	}
	problem := ""
	if restore {
		g := e.git()
		var err error
		if exists(u.Worktree) {
			err = e.restoredAt(u.Worktree, x.SourceHead)
		} else {
			if err = os.MkdirAll(e.WorktreeBase, 0o755); err == nil {
				if g.Verify("refs/heads/" + u.Branch) {
					// A branch that moved on since boarding is not reset.
					var tip string
					if tip, err = g.RevParse("refs/heads/" + u.Branch); err == nil && tip != x.SourceHead {
						err = fmt.Errorf("branch %s is at %s, not at the boarded %s", u.Branch, short(tip), short(x.SourceHead))
					} else if err == nil {
						err = g.WorktreeAdd(u.Worktree, u.Branch, gitx.WorktreeAddOptions{})
					}
				} else {
					err = g.WorktreeAdd(u.Worktree, x.SourceHead, gitx.WorktreeAddOptions{NewBranch: u.Branch})
				}
			}
		}
		if err == nil {
			e.printf("Restored worktree for '%s' at %s (@ %s)\n", x.Name, u.Worktree, short(x.SourceHead))
			ev := model.MustNew(model.UnitSubject(x.Name), model.UnitDropped{Train: train, Restored: true, Worktree: u.Worktree, Head: x.SourceHead})
			return &ev, ""
		}
		hand := "git -C " + e.Main + " worktree add -B " + u.Branch + " " + u.Worktree + " " + x.SourceHead
		if g.Verify("refs/heads/" + u.Branch) {
			hand = "git -C " + e.Main + " worktree add " + u.Worktree + " " + u.Branch + " (the branch as it is now), or with -B " + u.Branch + " at " + x.SourceHead
		}
		if exists(u.Worktree) {
			hand = "move " + u.Worktree + " away, then " + hand
		}
		problem = "could not restore the worktree of '" + x.Name + "' (" + gitMsg(err) + "); it is evicted. Restore it by hand: " + hand
	}
	for _, n := range u.OpenNotes() {
		e.printf("Unanswered note on '%s' from %s closed with the unit: %s\n", x.Name, n.By, n.Text)
	}
	ev := model.MustNew(model.UnitSubject(x.Name), model.UnitDropped{Train: train, Head: x.SourceHead})
	return &ev, problem
}

// ContinueReplay implements `restack/drop --continue`: finish the paused step
// in the replay worktree and run the rest of the job.
func (e *Env) ContinueReplay() error {
	st, err := e.State()
	if err != nil {
		return err
	}
	job := st.PendingReplay
	if job == nil {
		return Failf("no paused replay to continue")
	}
	t, err := e.train(st, job.Train)
	if err != nil {
		return err
	}
	wt := job.Worktree
	if !exists(wt) {
		return Failf("replay worktree %s is gone; run `%s restack --abort` and start over", wt, e.Prog)
	}
	if pid := e.liveOwner(wt); pid != 0 {
		return Failf("a replay of %s is running in %s (pid %d); wait for it to finish", t.Branch, wt, pid)
	}
	if err := e.refuseCheckedOut(t.Branch); err != nil {
		return err
	}
	wg := e.Git(wt)
	if cherryPickInProgress(wg) {
		if err := wg.CherryPickContinue(); err != nil {
			return Failf("conflicts remain in %s: %s", wt, gitMsg(err))
		}
	} else if dirty, err := wg.Dirty(); err != nil {
		return err
	} else if dirty {
		return Failf("uncommitted changes in %s; commit them or finish the cherry-pick", wt)
	}
	if len(job.Queue) == 0 {
		return e.finishReplay(t, job)
	}
	head, err := wg.RevParse("HEAD")
	if err != nil {
		return err
	}
	step := &job.Queue[0]
	switch step.Kind {
	case stepUnit:
		if head == job.PreSHA {
			return Failf("no commit of unit '%s' was applied in %s; if the new base already contains it, run `%s restack --abort` and `%s drop %s` instead",
				step.Entry.Name, wt, e.Prog, e.Prog, step.Entry.Name)
		}
		step.Entry.ResolvedConflict = true
	case stepSync:
		if head == job.PreSHA {
			return Failf("the upstream sync merge was not applied in %s; finish the cherry-pick or run `%s restack --abort`", wt, e.Prog)
		}
		step.ResolvedAgain = true
	}
	g := e.git()
	_ = g.WorktreeUnlock(wt)
	_ = g.WorktreeLock(wt, lockReason())
	if err := e.completeStep(wg, job); err != nil {
		return err
	}
	return e.runReplay(t, job)
}

// AbortReplay implements `restack/drop --abort`: the paused replay is dropped
// and its train left as it was.
func (e *Env) AbortReplay() error {
	st, err := e.State()
	if err != nil {
		return err
	}
	job := st.PendingReplay
	if job == nil {
		return Failf("no paused replay to abort")
	}
	t, err := e.train(st, job.Train)
	if err != nil {
		return err
	}
	if exists(job.Worktree) {
		g := e.git()
		_ = e.Git(job.Worktree).CherryPickAbort()
		_ = g.WorktreeRemove(job.Worktree, 2)
		_ = g.WorktreePrune()
	}
	if _, err := e.Commit(model.MustNew(model.TrainSubject(t.Branch), model.ReplayAborted{})); err != nil {
		return err
	}
	e.printf("Aborted the paused replay; %s is unchanged.\n", job.Train)
	return nil
}

// replayStart captures what a replay of t reads or rewrites: its tip,
// status, base, parent, contract, upstream sync and every entry in order.
func replayStart(t *state.Train, tip string) *model.ReplayStart {
	out := &model.ReplayStart{
		Tip: tip, Status: t.Status, Base: t.Base, BaseSHA: t.BaseSHA, ParentTrain: t.ParentTrain,
		ContractSHA: t.ContractSHA, Units: append([]model.TrainUnit{}, t.Units...),
	}
	if t.Sync != nil {
		sync := *t.Sync
		out.Sync = &sync
	}
	return out
}

// trainMoved reports whether the train's record is no longer the one job
// started from (the tip aside, which the branch update compares), or a
// board onto it is paused. A job without its starting record counts as
// moved.
func trainMoved(st *state.State, branch string, job *model.PendingReplay) bool {
	cur := st.Train(branch)
	if job.Start == nil || cur == nil {
		return true
	}
	now := replayStart(cur, job.Start.Tip)
	a, err1 := json.Marshal(now)
	b, err2 := json.Marshal(job.Start)
	if err1 != nil || err2 != nil || string(a) != string(b) {
		return true
	}
	pb := st.PendingBoard
	return pb != nil && pb.Train == branch
}

// refuseCheckedOut refuses to rewrite a train branch that a checkout has
// checked out (git branch -f would refuse too).
func (e *Env) refuseCheckedOut(branch string) error {
	list, err := e.git().WorktreeList()
	if err != nil {
		return err
	}
	for _, w := range list {
		if w.Branch == branch {
			return Failf("%s is checked out in %s; switch that checkout to another branch first", branch, w.Path)
		}
	}
	return nil
}

// restoredAt accepts a path already present at a restore only when it is
// a clean worktree of this repository at the boarded head (a worktree kept
// with board --keep-worktree that did not move).
func (e *Env) restoredAt(path, head string) error {
	wg := e.Git(path)
	top, err := wg.Out("rev-parse", "--show-toplevel")
	if err != nil || !samePath(strings.TrimSpace(top), path) {
		return fmt.Errorf("%s exists and is not a worktree", path)
	}
	common, err1 := wg.Out("rev-parse", "--path-format=absolute", "--git-common-dir")
	mine, err2 := e.git().Out("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err1 != nil || err2 != nil || !samePath(strings.TrimSpace(common), strings.TrimSpace(mine)) {
		return fmt.Errorf("%s exists and belongs to another repository", path)
	}
	at, err := wg.RevParse("HEAD")
	if err != nil {
		return err
	}
	if at != head {
		return fmt.Errorf("%s exists at %s, not at the boarded %s", path, short(at), short(head))
	}
	if dirty, err := wg.Dirty(); err != nil || dirty {
		return fmt.Errorf("%s exists with uncommitted changes", path)
	}
	return nil
}
