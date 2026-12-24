package cli

import "github.com/nexu-io/gtrain/internal/assembly"

//

func init() {
	register(Command{
		Name:    "bisect",
		Group:   GroupTrouble,
		Summary: "find the unit that breaks the train check",
		Spec: Spec{
			Flags: []Flag{
				{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "target train branch"},
				{Name: "step", Kind: List, Metavar: "NAME", Help: "run only this step of the train check plan (repeatable); patrol passes the steps that failed"},
				{Name: "cmd", Kind: Value, Metavar: "CMD", Help: "command that reproduces the failure (default: the train check plan)"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "per-step timeout (default: the step's, else checks.timeout of the policy)"},
				{Name: "jobs", Kind: Value, Default: "2", Metavar: "N", Help: "probes of a round run side by side, each in its own throwaway checkout (default: 2; 1 probes one at a time)"},
			},
		},
		Run: runBisect,
	})
}

func runBisect(c *Ctx) error {
	timeout, err := c.Args.Duration("timeout", 0)
	if err != nil {
		return err
	}
	jobs, err := c.Args.Int("jobs", assembly.DefaultBisectJobs)
	if err != nil {
		return err
	}
	if jobs < 1 {
		return Usagef("--jobs must be at least 1")
	}
	r, err := newAssembly(c)
	if err != nil {
		return err
	}
	return r.done(c, func() error {
		st, err := c.State()
		if err != nil {
			return err
		}
		t, err := c.ResolveTrain(st, c.Args.String("train"))
		if err != nil {
			return err
		}
		_, err = r.env.Bisect(assembly.BisectOptions{
			Train: t.Branch, Explicit: c.Args.Has("train"), Cmd: c.Args.String("cmd"), Steps: c.Args.Strings("step"), Timeout: timeout, Jobs: jobs,
		})
		return err
	}())
}
