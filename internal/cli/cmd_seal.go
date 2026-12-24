package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

//

func init() {
	register(Command{
		Name:    "seal",
		Group:   GroupTrain,
		Summary: "seal a train: only --fix boards and drops from now on",
		Spec: Spec{
			Positionals: []Positional{{Name: "train", Nargs: Opt, Help: "Train (default: active train)"}},
		},
		Run: func(c *Ctx) error {
			return runLifecycle(c, func(e *lifecycle.Env) error { return lifecycle.Seal(e, c.Args.String("train")) })
		},
	})
}
