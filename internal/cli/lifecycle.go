package cli

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/lifecycle"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

func newLifecycleEnv(c *Ctx, out io.Writer, onCommit func(*ledger.Commit, error) (*ledger.Commit, error)) *lifecycle.Env {
	ctx := c.Context
	if ctx == nil {
		ctx = context.Background()
	}
	dir := c.Dir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	wrap := onCommit
	if wrap == nil {
		wrap = func(cm *ledger.Commit, err error) (*ledger.Commit, error) { return cm, err }
	}
	return &lifecycle.Env{
		Prog: c.Prog, Dir: dir, Main: c.Repo.Main, Base: c.WorktreeBase(), LogsDir: c.Ledger.LogsDir(),
		Identity: c.Identity, Session: c.Session, Context: ctx, ProcEnv: c.Env, Now: c.Now,
		Out: out, Err: c.Stderr,
		State:     c.State,
		Commit:    func(ev model.Event) (*ledger.Commit, error) { return wrap(c.Commit(ev)) },
		CommitAll: func(evs []model.Event) (*ledger.Commit, error) { return wrap(c.CommitAll(evs)) },
		Update: func(fn func(st *state.State) (*model.Event, error)) (*ledger.Commit, error) {
			return wrap(c.Update(fn))
		},
		Policy: c.Policy, ResolveTrain: c.ResolveTrain, RequireGo: c.RequireGo, UnitHere: c.UnitHere,
		Syncer: c.Syncer(), Runner: c.Runner(), Models: c.Models,
	}
}

func mapLifecycleErr(err error) error {
	var f *lifecycle.Failure
	if errors.As(err, &f) {
		if f.Code == model.ExitOK {
			return nil
		}
		return &ExitError{Code: f.Code, Msg: f.Msg}
	}
	return err
}

// runLifecycle hands the invocation to a lifecycle service.
//
// Writes go through the Ctx (rules.Commit). With --json the human text
// goes to stderr and stdout gets the events this invocation wrote.
func runLifecycle(c *Ctx, fn func(*lifecycle.Env) error) error {
	written := []model.Event{}
	keep := func(cm *ledger.Commit, err error) (*ledger.Commit, error) {
		if err == nil && cm != nil && cm.Written {
			written = append(written, cm.Events...)
		}
		return cm, err
	}
	out := c.Stdout
	if c.JSON {
		out = c.Stderr
	}
	e := newLifecycleEnv(c, out, keep)
	err := mapLifecycleErr(fn(e))
	if c.JSON {
		if jerr := c.PrintJSON(written); jerr != nil && err == nil {
			err = jerr
		}
	}
	return err
}
