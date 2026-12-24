package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

//

func init() {
	register(Command{
		Name:    "note",
		Group:   GroupCollab,
		Summary: "leave, answer or clear a note on a unit",
		Spec: Spec{
			Positionals: []Positional{
				{Name: "unit", Nargs: One, Help: "Unit name"},
				{Name: "text", Nargs: Opt, Help: "What to tell them (also closes the notes it replies to)"},
			},
			Flags: []Flag{{Name: "clear", Kind: Bool, Help: "Withdraw your own open notes on this unit"}},
		},
		Run: func(c *Ctx) error {
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Note(e, c.Args.String("unit"), c.Args.String("text"), c.Args.Bool("clear"))
			})
		},
	})
}
