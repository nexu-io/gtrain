package cli

import (
	"errors"
	"time"

	"github.com/nexu-io/gtrain/internal/lifecycle"
	"github.com/nexu-io/gtrain/internal/model"
)

//

func init() {
	register(Command{
		Name:    "run",
		Group:   GroupUnit,
		Summary: "run a worker agent in a unit's worktree until its commits pass the check and the L1 review",
		Spec: Spec{
			Positionals: []Positional{{Name: "unit", Nargs: Opt, Help: "Unit name (defaults to current worktree)"}},
			Flags: []Flag{
				{Name: "model", Kind: Value, Help: "Worker model, passed to the runner as given (or env TRAIN_WORKER_MODEL, or policy worker.model; default: the model configuration's execution entry)"},
				{Name: "runner", Kind: Value, Help: "Worker runner: claude, codex or one under policy worker.runners (default: worker.runner, else picked from the model name, else the model configuration's execution entry)"},
				{Name: "cmd", Kind: Value, Metavar: "CMD", Help: "One-off launch command (zsh -lc in the worktree; prompt on stdin; env TRAIN_UNIT/TRAIN_WORKTREE/TRAIN_REPORT/TRAIN_MODEL/TRAIN_EFFORT; write the report to $TRAIN_REPORT)"},
				{Name: "prompt", Kind: Value, Help: "Task prompt (uses unit --spec if omitted)"},
				{Name: "prompt-file", Kind: Value, Help: "Path to task prompt file"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "Bound each worker round (default: policy worker.timeout); the check and the L1 review are not counted"},
				{Name: "rounds", Kind: Value, Metavar: "N", Help: "Worker rounds at most: a timed-out round, a failed check or a blocking L1 review starts the next one with that result (default: 3)"},
				{Name: "reap", Kind: Bool, Help: "Record the end of a run whose `run` process died without recording it (outcome unknown); starts no worker"},
				{Name: "force", Kind: Bool, Help: "With --reap: reap although the worker's process group was not recorded (you made sure no worker is left)"},
			},
		},
		Run: func(c *Ctx) error {
			timeout, err := c.Args.Duration("timeout", 0)
			if err != nil {
				return err
			}
			rounds, err := c.Args.Int("rounds", lifecycle.DefaultRounds)
			if err != nil {
				return err
			}
			if rounds < 1 {
				return Usagef("argument --rounds: must be at least 1")
			}
			o := lifecycle.RunOptions{
				Rounds: rounds,
				Unit:   c.Args.String("unit"), Model: c.Args.String("model"), Runner: c.Args.String("runner"), Cmd: c.Args.String("cmd"),
				Prompt: c.Args.String("prompt"), PromptFile: c.Args.String("prompt-file"), Timeout: timeout, Reap: c.Args.Bool("reap"), Force: c.Args.Bool("force"),
			}
			o.Check = func(unit, head string, onStart func(int)) error {
				err := runUnitCheck(c, unit, 0, &unitCheckHook{Head: head, OnStart: onStart})
				if oe := (*overlapError)(nil); errors.As(err, &oe) {
					return &lifecycle.Failure{Code: model.ExitFail, Msg: oe.Error()}
				}
				return err
			}
			return runLifecycle(c, func(e *lifecycle.Env) error { return lifecycle.Run(e, o) })
		},
	})
	register(Command{
		Name:     "brief",
		Group:    GroupUnit,
		ReadOnly: true,
		Summary:  "print the worker prompt of a unit, to hand the task to any agent",
		Spec: Spec{
			Positionals: []Positional{{Name: "unit", Nargs: Opt, Help: "Unit name (defaults to current worktree)"}},
			Flags: []Flag{
				{Name: "prompt", Kind: Value, Help: "Extra task prompt (the unit --spec is used too)"},
				{Name: "prompt-file", Kind: Value, Help: "Path to an extra task prompt file"},
			},
		},
		Run: func(c *Ctx) error {
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Brief(e, lifecycle.BriefOptions{
					Unit: c.Args.String("unit"), Prompt: c.Args.String("prompt"), PromptFile: c.Args.String("prompt-file"),
				})
			})
		},
	})
}

// runUnitCheck runs `check <unit>` in this invocation, as if typed.
func runUnitCheck(c *Ctx, unit string, timeout time.Duration, hook *unitCheckHook) error {
	cmd := Lookup("check")
	args, err := cmd.Spec.Parse([]string{unit})
	if err != nil {
		return err
	}
	sub := *c
	sub.Cmd, sub.Args, sub.unitCheck = cmd, args, hook
	if c.JSON {
		// One JSON document per invocation: run's events. The check reports
		// in text, on stderr.
		sub.JSON, sub.Stdout = false, c.Stderr
	}
	return checkUnit(&sub, timeout)
}
