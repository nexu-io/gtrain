package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

//

func init() {
	register(Command{
		Name:    "join",
		Group:   GroupCollab,
		Summary: "report in on a unit",
		Spec: Spec{
			Positionals: []Positional{{Name: "unit", Nargs: Opt, Help: "Unit name (defaults to current worktree)"}},
			Flags: []Flag{{Name: "reach", Kind: Value,
				Help: "How to reach this session, in your own words (a resume command, a session address, a chat handle)"}},
		},
		Run: func(c *Ctx) error {
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Join(e, c.Args.String("unit"), c.Args.String("reach"))
			})
		},
	})
}
