package lifecycle

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

// RebaseOptions are the flags of `rebase`.
type RebaseOptions struct {
	Unit        string
	Onto        string
	Train       string
	Continue    bool
	Abort       bool
	AutoResolve bool   // enable automatic conflict resolution
	ResolveMode string // "", "off", "mechanical", "agent"
	Runner      string // optional worker runner for agent resolution
	Model       string // optional worker model for agent resolution
	Cmd         string // optional one-off resolver command
	Timeout     time.Duration
	MaxFiles    int
	MaxSteps    int
}

// Rebase replays an open/evicted unit's own commits onto a newer floor
// (explicit --onto, a moved --on dependency, the train's sealed contract, or
// the train's base) and atomically updates fork_point and dep_heads in the
// ledger. Clean rebases preserve the net patch fingerprint so L1 PASS inherits.
func Rebase(e *Env, o RebaseOptions) error {
	if o.Continue && o.Abort {
		return refuse("--continue and --abort cannot be combined")
	}
	st, err := e.State()
	if err != nil {
		return err
	}
	u, err := e.unit(st, o.Unit)
	if err != nil {
		return err
	}
	if err := e.RequireGo(model.UnitSubject(u.Name), u.Owner); err != nil {
		return err
	}
	if u.Status != state.UnitOpen && u.Status != state.UnitEvicted {
		return fail("unit '%s' is %s and cannot be rebased", u.Name, u.Status)
	}
	if u.Worktree == "" || !exists(u.Worktree) {
		return fail("worktree missing for unit '%s': %s", u.Name, u.Worktree)
	}
	w := e.git(u.Worktree)

	if o.Abort {
		if _, err := w.Run("rebase", "--abort"); err != nil {
			return fail("git rebase --abort failed in %s: %v", u.Worktree, err)
		}
		e.printf("Aborted rebase of unit '%s' in %s.\n", u.Name, u.Worktree)
		return nil
	}

	ontoRef, ontoSHA, targetTrain, depHeads, err := e.resolveRebaseTarget(st, u, o.Onto, o.Train)
	if err != nil {
		return err
	}

	pol, err := e.Policy()
	if err != nil {
		return err
	}
	resolveMode, err := resolveAutoMode(o.ResolveMode, o.AutoResolve, pol)
	if err != nil {
		return err
	}

	var resolved ResolveSummary
	if o.Continue {
		if rebaseInProgress(w) {
			if err := w.RebaseContinue(); err != nil {
				return &Failure{Code: model.ExitUnknown, Msg: fmt.Sprintf("rebase of '%s' still has unresolved conflicts in %s; resolve and `git add`, then run `%s rebase %s --continue` (or `--abort`)", u.Name, u.Worktree, e.Prog, u.Name)}
			}
		}
		// Compute actual fork point against the resolved target (or merge-base).
		if mb, merr := w.MergeBase(ontoSHA, "HEAD"); merr == nil && mb != "" {
			ontoSHA = mb
		}
	} else {
		if rebaseInProgress(w) {
			return fail("a rebase is already in progress in %s; finish with `%s rebase %s --continue` or `%s rebase %s --abort`",
				u.Worktree, e.Prog, u.Name, e.Prog, u.Name)
		}
		dirty, err := w.Dirty()
		if err != nil {
			return err
		}
		if dirty {
			return fail("worktree %s has uncommitted changes; commit or stash them before rebasing", u.Worktree)
		}
		if ontoSHA == u.ForkPoint {
			e.printf("Unit '%s' is already based on %s (%s); nothing to rebase.\n", u.Name, shortSHA(ontoSHA), ontoRef)
			return nil
		}
		rebaseArgs := []string{"rebase", "--onto", ontoSHA, u.ForkPoint}
		if resolveMode != policy.AutoResolveOff {
			rebaseArgs = append([]string{"-c", "merge.conflictStyle=diff3"}, rebaseArgs...)
		}
		if _, err := w.Run(rebaseArgs...); err != nil {
			if resolveMode == policy.AutoResolveOff || !rebaseInProgress(w) {
				return &Failure{Code: model.ExitUnknown, Msg: fmt.Sprintf("rebase conflict for unit '%s' in %s!\n  Resolve conflicts, run `git add`, then: %s rebase %s --continue   (or `%s rebase %s --abort`)",
					u.Name, u.Worktree, e.Prog, u.Name, e.Prog, u.Name)}
			}
			e.printf("Rebase conflict for unit '%s'; running auto-resolve (%s)...\n", u.Name, resolveMode)
			resolved, err = resolveRebaseConflicts(e, u, w, pol, ontoRef, ontoSHA, o, resolveMode)
			if err != nil {
				return err
			}
		}
	}

	newHead, err := e.resolveSHA(u.Worktree, "HEAD")
	if err != nil {
		return err
	}
	t := st.Train(targetTrain)
	var pos []string
	var deps []string
	if t != nil {
		pos = minus(e.inferDeps(t, ontoSHA), u.DepsNamed)
		deps = append(append([]string{}, u.DepsNamed...), pos...)
	}

	reason := "rebased"
	if resolved.Steps > 0 {
		reason = fmt.Sprintf("rebased (auto-resolved: %s, %d step(s))", resolved.Tier, resolved.Steps)
	}
	upd := model.UnitUpdated{
		Reason:    reason,
		ForkPoint: &ontoSHA,
		DepHeads:  &depHeads,
	}
	if targetTrain != "" && targetTrain != u.TargetTrain {
		upd.TargetTrain = &targetTrain
	}
	if t != nil {
		upd.DependsOn = &deps
		upd.DepsPosition = &pos
	}
	ev, err := unitEvent(u.Name, upd)
	if err != nil {
		return err
	}
	if ev.Content, err = w.Tree(newHead); err != nil {
		return err
	}
	if _, err := e.Commit(ev); err != nil {
		return err
	}
	if resolved.Steps > 0 {
		e.printf("Auto-resolved rebase conflicts for unit '%s' (tier=%s, steps=%d, files=%s)\n",
			u.Name, resolved.Tier, resolved.Steps, strings.Join(resolved.Files, ", "))
	}
	e.printf("Rebased unit '%s' onto %s (%s): head=%s, fork_point=%s\n",
		u.Name, ontoRef, shortSHA(ontoSHA), shortSHA(newHead), shortSHA(ontoSHA))
	if resolved.Steps > 0 {
		e.printf("Next: run `%s check %s` — conflict resolution changed the patch, so check and L1 review must pass before boarding.\n", e.Prog, u.Name)
	} else {
		e.printf("Next: run `%s check %s` (a clean rebase with unchanged net patch inherits prior L1 PASS).\n", e.Prog, u.Name)
	}
	return nil
}

func (e *Env) resolveRebaseTarget(st *state.State, u *state.Unit, explicitOnto, explicitTrain string) (ref, sha, targetTrain string, depHeads map[string]string, err error) {
	depHeads = map[string]string{}
	for k, v := range u.DepHeads {
		depHeads[k] = v
	}
	targetTrain = u.TargetTrain
	var t *state.Train
	if explicitTrain != "" {
		if t, err = e.ResolveTrain(st, explicitTrain); err != nil {
			return "", "", "", nil, err
		}
		targetTrain = t.Branch
	} else if targetTrain != "" {
		t = st.Train(targetTrain)
	}
	if t == nil || t.Closed() {
		if col := rules.Collecting(st); len(col) == 1 {
			t = col[0]
			targetTrain = t.Branch
		}
	}

	if strings.TrimSpace(explicitOnto) != "" {
		ref = strings.TrimSpace(explicitOnto)
		sha, err = e.resolveSHA(e.Main, ref)
		return ref, sha, targetTrain, depHeads, err
	}

	// If a named dependency moved, rebase onto its updated tip.
	if len(u.DepsNamed) == 1 {
		dep := u.DepsNamed[0]
		if tip := e.unitTip(st, dep); tip != "" {
			depHeads[dep] = tip
			if tip != u.ForkPoint {
				return "unit:" + dep, tip, targetTrain, depHeads, nil
			}
		}
	}

	if t != nil {
		if t.ContractSHA != "" {
			return t.Branch + " contract", t.ContractSHA, targetTrain, depHeads, nil
		}
		if t.BaseSHA != "" {
			return t.Branch + " base (" + t.Base + ")", t.BaseSHA, targetTrain, depHeads, nil
		}
	}
	ref = "origin/main"
	if !e.git(e.Main).Verify(ref) {
		ref = "main"
	}
	sha, err = e.resolveSHA(e.Main, ref)
	return ref, sha, targetTrain, depHeads, err
}

func rebaseInProgress(w interface {
	Out(...string) (string, error)
}) bool {
	gd, err := w.Out("rev-parse", "--git-dir")
	if err != nil {
		return false
	}
	gd = strings.TrimSpace(gd)
	return exists(filepath.Join(gd, "rebase-merge")) || exists(filepath.Join(gd, "rebase-apply"))
}
