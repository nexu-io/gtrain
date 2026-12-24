package cli

import (
	"github.com/nexu-io/gtrain/internal/assembly"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

// Also the wiring the assembly commands share (assemblyRun) and
// the auto-restack that check --train, coupling and dispatch call first
// (refreshStaleTrain).

func init() {
	register(Command{
		Name:    "restack",
		Group:   GroupTrain,
		Summary: "replay a train onto its moved base or landed parent",
		Spec: Spec{
			Positionals: []Positional{{Name: "train", Nargs: Opt, Help: "train to restack (default: the active train)"}},
			Flags: []Flag{
				{Name: "onto", Kind: Value, Metavar: "REF", Help: "explicit new base ref (e.g. origin/main)"},
				{Name: "continue", Kind: Bool, Help: "continue a replay paused on a conflict"},
				{Name: "abort", Kind: Bool, Help: "abort a paused replay, leaving the train unchanged"},
			},
		},
		Run: runRestack,
	})
}

func runRestack(c *Ctx) error {
	r, err := newAssembly(c)
	if err != nil {
		return err
	}
	return r.done(c, func() error {
		if done, err := r.resumeReplay(c); done {
			return err
		}
		st, err := c.State()
		if err != nil {
			return err
		}
		t, err := c.ResolveTrain(st, c.Args.String("train"))
		if err != nil {
			return err
		}
		return r.env.Restack(t.Branch, c.Args.String("onto"))
	}())
}

// assemblyRun is one assembly command: the Env wired from Ctx, and what it
// wrote and asked the judge, for --json (human output then goes to stderr
// and stdout gets {"events", "verdicts"}).
type assemblyRun struct {
	env      assembly.Env
	events   []model.Event
	verdicts []judge.Verdict
}

func newAssembly(c *Ctx) (*assemblyRun, error) {
	pol, err := c.Policy()
	if err != nil {
		return nil, err
	}
	r := &assemblyRun{}
	out := c.Stdout
	if c.JSON {
		out = c.Stderr
	}
	r.env = assembly.Env{
		Prog: c.Prog, Main: c.Repo.Main, Dir: c.Dir, WorktreeBase: c.WorktreeBase(), LogsDir: c.Ledger.LogsDir(),
		Env: c.Env, Context: c.Context, Out: out, Err: c.Stderr, Now: c.Now, Policy: pol, SlotDir: c.opts.SlotDir,
		Receipts: c.Ledger.Receipts(),
		Git:      c.GitAt, State: c.State, RequireGo: c.RequireGo, Remedy: c.Remedy, Plan: c.Plan,
		Commit: func(ev model.Event) (model.Event, error) {
			cm, err := c.Commit(ev)
			if err != nil {
				return model.Event{}, err
			}
			r.events = append(r.events, cm.Events...)
			return cm.Events[0], nil
		},
		CommitAll: func(evs []model.Event) ([]model.Event, error) {
			cm, err := c.CommitAll(evs)
			if err != nil {
				return nil, err
			}
			r.events = append(r.events, cm.Events...)
			return cm.Events, nil
		},
		Verdict: func(g judge.Gate, s model.Subject, train string) (judge.Verdict, error) {
			v, err := c.VerdictOn(g, s, train)
			if err == nil {
				r.verdicts = append(r.verdicts, v)
			}
			return v, err
		},
		Override: func(v judge.Verdict, reason string) (string, error) {
			cm, err := c.RecordOverride(v, reason)
			if err != nil {
				return "", err
			}
			r.events = append(r.events, cm.Events...)
			return cm.Events[0].ID, nil
		},
	}
	r.env.BoardRules = func(st *state.State, t *state.Train, units []string) error {
		return boardLimits(c, pol, st, t, units)
	}
	return r, nil
}

// boardLimits asks the versioned board limits (fix-only, ride-alone,
// train-capacity) for each unit in boarding order, the earlier ones of the
// same command counted as aboard, and refuses with the first reason.
func boardLimits(c *Ctx, pol *policy.Policy, st *state.State, t *state.Train, units []string) error {
	var earlier []model.TrainUnit
	for _, name := range units {
		u := st.Units[name]
		if u == nil {
			continue
		}
		g := c.GitAt(u.Worktree)
		head, err := g.RevParse("HEAD")
		if err != nil {
			return err
		}
		files, err := g.DiffNames(u.ForkPoint, head, true)
		if err != nil {
			return err
		}
		limits := rules.BoardLimits(rules.Current, rules.BoardInput{
			State: st, Policy: pol, Train: t, Unit: name, Files: files, Fix: c.Args.Bool("fix"), Aboard: earlier, Now: c.Now(), Prog: c.Prog,
		})
		if len(limits) > 0 {
			return Failf("%s", limits[0].Reason)
		}
		earlier = append(earlier, model.TrainUnit{Name: name, Files: files})
	}
	return nil
}

// done maps assembly errors to exit codes and prints the --json summary.
func (r *assemblyRun) done(c *Ctx, err error) error {
	if ae, ok := assembly.AsError(err); ok {
		err = &ExitError{Code: ae.Code, Msg: ae.Msg}
	}
	if c.JSON {
		events, verdicts := r.events, r.verdicts
		if events == nil {
			events = []model.Event{}
		}
		if verdicts == nil {
			verdicts = []judge.Verdict{}
		}
		if perr := c.PrintJSON(map[string]any{"events": events, "verdicts": verdicts}); perr != nil && err == nil {
			err = perr
		}
	}
	return err
}

// resumeReplay handles --abort / --continue of drop and restack: they act
// on the repository's one paused replay, whatever train is named.
func (r *assemblyRun) resumeReplay(c *Ctx) (bool, error) {
	switch {
	case c.Args.Bool("abort"):
		return true, r.env.AbortReplay()
	case c.Args.Bool("continue"):
		return true, r.env.ContinueReplay()
	}
	return false, nil
}

// refreshStaleTrain updates the base for `check --train`,
// `coupling` and `dispatch`: a stacked train
// marked STALE (or whose parent moved) is replayed once, unless noRestack
// (--no-restack) or TRAIN_AUTO_RESTACK=0.
func refreshStaleTrain(c *Ctx, explicit string, noRestack bool) error {
	if v, _ := proc.Getenv(c.Env, "TRAIN_AUTO_RESTACK"); noRestack || v == "0" {
		return nil
	}
	st, err := c.State()
	if err != nil {
		return err
	}
	t, err := c.ResolveTrain(st, explicit)
	if err != nil {
		return err
	}
	r, err := newAssembly(c)
	if err != nil {
		return err
	}
	err = r.env.RefreshStale(t.Branch)
	if ae, ok := assembly.AsError(err); ok {
		err = &ExitError{Code: ae.Code, Msg: ae.Msg}
	}
	return err
}
