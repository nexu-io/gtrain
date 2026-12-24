package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

//

func init() {
	register(Command{
		Name:    "unseal",
		Group:   GroupTrain,
		Summary: "reopen a sealed train",
		Spec: Spec{
			Positionals: []Positional{{Name: "train", Nargs: Opt, Help: "Train (default: active train)"}},
			Flags:       []Flag{{Name: "force", Kind: Bool, Help: "Reopen even though another train is collecting units"}},
		},
		Run: func(c *Ctx) error {
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Unseal(e, c.Args.String("train"), c.Args.Bool("force"))
			})
		},
	})
}
