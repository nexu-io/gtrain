package assembly

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// fetchTimeout bounds the `git fetch` before a restack onto origin/<x>.
const fetchTimeout = 2 * time.Minute

// acquireRestackLock serializes concurrent restack/refresh attempts on the same
// train (for example, `land` auto-restacking a child while `patrol` advances it)
// so two processes never race on `_replay-<train>`.
func (e *Env) acquireRestackLock(branch string) (func(), error) {
	dir := e.LogsDir
	if dir == "" {
		dir = e.WorktreeBase
	}
	if dir == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, ".restack-"+slug(branch)+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// Restack replays every unit onto the specified base, or
// onto the parent train's tip, or onto the base once the parent landed.
func (e *Env) Restack(branch, onto string) error {
	unlock, err := e.acquireRestackLock(branch)
	if err != nil {
		return err
	}
	defer unlock()
	return e.restackLocked(branch, onto)
}

func (e *Env) restackLocked(branch, onto string) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t, err := e.train(st, branch)
	if err != nil {
		return err
	}
	var ontoRef, newBase string // newBase: the recorded base changes only when set
	switch {
	case onto != "":
		ontoRef, newBase = onto, onto
	case t.ParentTrain != "":
		if p := st.Train(t.ParentTrain); p != nil && p.Status == state.TrainLanded {
			ontoRef = t.Base
			if ontoRef == "" {
				ontoRef = p.Base
			}
			newBase = ontoRef
		} else {
			ontoRef = t.ParentTrain
		}
	default:
		ontoRef = t.Base
	}
	g := e.git()
	if rest, ok := strings.CutPrefix(ontoRef, "origin/"); ok {
		_, _ = g.WithTimeout(fetchTimeout).Run("fetch", "origin", rest)
	}
	sha, err := g.RevParse(ontoRef)
	if err != nil {
		return Failf("cannot resolve git commit ref: %s", ontoRef)
	}
	fin := model.ReplayFinish{Op: "restack", OntoRef: ontoRef, Base: newBase}
	return e.startReplay(st, t, sha, t.Units, fin)
}

// StaleReason: why a stacked train no longer
// sits on its parent, or "" when it does.
func StaleReason(g *gitx.Git, st *state.State, t *state.Train) (string, error) {
	if t.ParentTrain == "" || t.Status == state.TrainLanded {
		return "", nil
	}
	if p := st.Train(t.ParentTrain); p != nil && p.Status == state.TrainLanded {
		return t.ParentTrain + " landed", nil
	}
	if !g.Verify(t.ParentTrain) {
		return "", nil
	}
	tip, err := g.RevParse(t.ParentTrain)
	if err != nil || tip == t.BaseSHA {
		return "", err
	}
	anc, err := g.IsAncestor(t.BaseSHA, tip)
	if err != nil {
		return "", err
	}
	if anc {
		n, err := g.RevListCount(t.BaseSHA + ".." + tip)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%d commit(s) behind %s", n, t.ParentTrain), nil
	}
	return t.ParentTrain + " was rewritten", nil
}

// RefreshStale: a stacked train is not kept in
// step with every change of its parent; it catches up here, right before
// something reads it as a whole (train check, coupling, dispatch). The
// ledger's STALE mark (rule stale-stacked) and git both count.
func (e *Env) RefreshStale(branch string) error {
	unlock, err := e.acquireRestackLock(branch)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := e.State()
	if err != nil {
		return err
	}
	t := st.Train(branch)
	if t == nil {
		return Failf("train '%s' not found in state", branch)
	}
	why, err := StaleReason(e.git(), st, t)
	if err != nil {
		return err
	}
	if why == "" {
		why = t.StaleReason
	}
	if why == "" {
		return nil
	}
	e.printf("%s is stale (%s); replaying it first...\n", t.Branch, why)
	return e.restackLocked(t.Branch, "")
}
