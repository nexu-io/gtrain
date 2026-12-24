package lifecycle

import (
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

// RetireUnitsOptions are the flags of `retire <units...>`.
type RetireUnitsOptions struct {
	Units      []string
	Reason     string
	KeepBranch bool
	Force      bool
}

// RetireTrainOptions are the flags of `retire --train <train>`.
type RetireTrainOptions struct {
	Train      string
	Reason     string
	KeepBranch bool
	Force      bool
}

// RetireUnits closes superseded or abandoned unboarded units, removing their
// worktrees and local unit branches (unless KeepBranch).
func RetireUnits(e *Env, o RetireUnitsOptions) error {
	if len(o.Units) == 0 {
		return fail("specify at least one <unit> (or --train <train>) to retire")
	}
	st, err := e.State()
	if err != nil {
		return err
	}
	g := e.git(e.Main)
	// Validate every unit up front before mutating git or ledger.
	type item struct {
		u     *state.Unit
		hasWT bool
	}
	var todo []item
	for _, name := range o.Units {
		u := st.Units[name]
		if u == nil {
			return fail("unit '%s' is not registered", name)
		}
		if err := e.RequireGo(model.UnitSubject(name), u.Owner); err != nil {
			return err
		}
		if u.Closed() {
			e.printf("  skipping '%s': already %s\n", name, u.Status)
			continue
		}
		if u.Status == state.UnitBoarded {
			return fail("unit '%s' is boarded on %s; drop it first (`%s drop %s --train %s`)",
				name, u.BoardedTrain, e.Prog, name, shortTrain(u.BoardedTrain))
		}
		hasWT := u.Worktree != "" && exists(u.Worktree)
		if hasWT && !o.Force {
			dirty, err := e.git(u.Worktree).StatusPorcelain()
			if err != nil {
				return fail("cannot inspect worktree %s: %v", u.Worktree, err)
			}
			if strings.TrimSpace(dirty) != "" {
				return fail("worktree %s has uncommitted changes; commit/stash them or pass --force", u.Worktree)
			}
		}
		todo = append(todo, item{u: u, hasWT: hasWT})
	}
	if len(todo) == 0 {
		return nil
	}

	reason := strings.TrimSpace(o.Reason)
	for _, it := range todo {
		u := it.u
		review.CancelStale(u.ReviewRunning, "")
		ev, err := unitEvent(u.Name, model.UnitRetired{Reason: reason})
		if err != nil {
			return err
		}
		if _, err := e.Commit(ev); err != nil {
			return err
		}
		if it.hasWT {
			_ = g.WorktreeRemove(u.Worktree, 1)
		}
		_ = g.DeleteRef("refs/train/units/" + u.Name)
		if !o.KeepBranch && u.Branch != "" && g.Verify("refs/heads/"+u.Branch) {
			_ = g.BranchDelete(u.Branch, true)
		}
		e.printf("Retired unit '%s'.\n", u.Name)
	}
	_ = g.WorktreePrune()
	return nil
}

// RetireTrain closes an unmerged scratch/abandoned train, deleting its local
// branch (unless KeepBranch) and updating active_train if needed.
func RetireTrain(e *Env, o RetireTrainOptions) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t, err := e.ResolveTrain(st, o.Train)
	if err != nil {
		return err
	}
	if err := e.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
		return err
	}
	if t.Closed() {
		e.printf("%s is already %s.\n", t.Branch, t.Status)
		return nil
	}
	if t.Status == state.TrainDispatched && !o.Force {
		return fail("%s has been dispatched (PR #%d); close/land the PR or pass --force to retire it", t.Branch, t.PR.Number)
	}
	if len(t.Units) > 0 && !o.Force {
		return fail("%s still has %d boarded unit(s); drop them first or pass --force to retire the train with them", t.Branch, len(t.Units))
	}

	reason := strings.TrimSpace(o.Reason)
	var nextActive string
	var switched bool
	if _, err := e.Update(func(st *state.State) (*model.Event, error) {
		cur := st.Train(t.Branch)
		if cur == nil {
			return nil, fail("train '%s' not found in state", t.Branch)
		}
		if cur.Closed() {
			return nil, nil
		}
		p := model.TrainRetired{Reason: reason}
		if st.ActiveTrain == cur.Branch {
			p.Activate = true
			switched = true
			for _, c := range rules.Collecting(st) {
				if c.Branch != cur.Branch {
					p.ActiveTrain = c.Branch
					break
				}
			}
			nextActive = p.ActiveTrain
		}
		ev, err := trainEvent(cur.Branch, p)
		return &ev, err
	}); err != nil {
		return err
	}

	g := e.git(e.Main)
	for _, u := range t.Units {
		_ = g.DeleteRef("refs/train/units/" + u.Name)
	}
	if !o.KeepBranch && g.Verify("refs/heads/"+t.Branch) {
		_ = g.BranchDelete(t.Branch, true)
	}
	_ = g.WorktreePrune()
	e.printf("Retired train %s.\n", t.Branch)
	if switched {
		if nextActive != "" {
			e.printf("Active train switched to %s.\n", nextActive)
		} else {
			e.printf("Active train cleared.\n")
		}
	}
	return nil
}
