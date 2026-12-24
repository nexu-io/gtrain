package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

func init() {
	register(Command{
		Name:    "retire",
		Group:   GroupUnit,
		Summary: "close superseded/abandoned units or an unmerged scratch train",
		Spec: Spec{
			Positionals: []Positional{{Name: "units", Nargs: Any, Help: "unit name(s) to retire"}},
			Flags: []Flag{
				{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "retire an unmerged train instead of units"},
				{Name: "reason", Kind: Value, Metavar: "TEXT", Help: "why the unit(s) or train are retired"},
				{Name: "keep-branch", Kind: Bool, Help: "keep the local git branch instead of deleting it"},
				{Name: "force", Kind: Bool, Help: "retire even with uncommitted worktree changes or boarded/dispatched train state"},
			},
		},
		Run: func(c *Ctx) error {
			train := c.Args.String("train")
			units := c.Args.Strings("units")
			if train != "" && len(units) > 0 {
				return Usagef("pass either <unit>... or --train <train>, not both")
			}
			if train == "" && len(units) == 0 {
				return Usagef("specify <unit>... or --train <train> to retire")
			}
			return runLifecycle(c, func(e *lifecycle.Env) error {
				if train != "" {
					return lifecycle.RetireTrain(e, lifecycle.RetireTrainOptions{
						Train:      train,
						Reason:     c.Args.String("reason"),
						KeepBranch: c.Args.Bool("keep-branch"),
						Force:      c.Args.Bool("force"),
					})
				}
				return lifecycle.RetireUnits(e, lifecycle.RetireUnitsOptions{
					Units:      units,
					Reason:     c.Args.String("reason"),
					KeepBranch: c.Args.Bool("keep-branch"),
					Force:      c.Args.Bool("force"),
				})
			})
		},
	})
}
