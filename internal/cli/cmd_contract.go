package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

//

func init() {
	register(Command{
		Name:    "contract",
		Group:   GroupBase,
		Summary: "open or seal the shared-contract worktree of a train",
		Spec: Spec{
			Flags: []Flag{
				{Name: "train", Kind: Value, Help: "Target train branch"},
				{Name: "open", Kind: Bool, Help: "Open a temporary worktree on the empty train to author shared contracts"},
				{Name: "seal", Kind: Bool, Help: "Seal committed contracts on the train and remove temporary worktree"},
			},
			Exclusive: [][]string{{"open", "seal"}},
		},
		Run: func(c *Ctx) error {
			open := c.Args.Bool("open")
			if !open && !c.Args.Bool("seal") {
				return Usagef("one of the arguments --open --seal is required")
			}
			return runLifecycle(c, func(e *lifecycle.Env) error { return lifecycle.Contract(e, c.Args.String("train"), open) })
		},
	})
}
