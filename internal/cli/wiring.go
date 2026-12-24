package cli

import (
	"slices"

	"github.com/nexu-io/gtrain/internal/assembly"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// Integration wiring: the seams one unit's command leaves for a service of
// another (check → review, assembly; coupling → assembly).

func init() {
	checkStartReview = func(c *Ctx, u *state.Unit, _, head string) (string, error) {
		return startBackgroundReview(c, u.Name, head, false) // check never calls it on a dirty tree
	}
	checkRestackStale = func(c *Ctx, t *state.Train) error { return refreshStaleTrain(c, t.Branch, false) }
	rvRestackStale = func(c *Ctx, t *state.Train) error { return refreshStaleTrain(c, t.Branch, false) }
	checkNarrowDeps = narrowUnitDeps
}

// narrowUnitDeps tests which inferred dependencies are needed:
// after a clean unit check, the positional dependencies the change does
// not edit are dropped from depends_on, recorded as unit.updated
// {reason: narrowed}. It returns the kept and dropped positional deps.
//
// u is the record the check started from and head the commit it checked.
// The narrowing is written only while, under the lock, the unit is still
// that registration (worktree, branch, fork point) on the same target train
// with its branch at head; otherwise a newer check may already have
// narrowed the moved unit, so nothing is written and errCheckUnitMoved is
// returned.
func narrowUnitDeps(c *Ctx, u *state.Unit, head string) (kept, dropped []string, err error) {
	moved := false
	_, err = c.Update(func(st *state.State) (*model.Event, error) {
		cur := st.Units[u.Name]
		if cur == nil {
			return nil, nil
		}
		if cur.Worktree != u.Worktree || cur.Branch != u.Branch || cur.ForkPoint != u.ForkPoint || cur.TargetTrain != u.TargetTrain {
			moved = true
			return nil, nil
		}
		if tip, err := c.Git().RevParse("refs/heads/" + cur.Branch); err != nil || tip != head {
			moved = true
			return nil, nil
		}
		t := st.Train(cur.TargetTrain)
		if t == nil {
			return nil, nil
		}
		n := assembly.Narrow(c.Git(), t, cur.DepsNamed, cur.DepsPosition, cur.DependsOn, cur.ForkPoint, head)
		if n == nil {
			return nil, nil
		}
		kept, dropped = n.Kept, n.Dropped
		if cur.DepsPosition != nil && slices.Equal(n.DependsOn, cur.DependsOn) {
			return nil, nil
		}
		ev, err := model.New(model.UnitSubject(u.Name), model.UnitUpdated{Reason: "narrowed", DependsOn: &n.DependsOn, DepsPosition: &n.DepsPosition})
		return &ev, err
	})
	if err == nil && moved {
		err = errCheckUnitMoved
	}
	return kept, dropped, err
}
