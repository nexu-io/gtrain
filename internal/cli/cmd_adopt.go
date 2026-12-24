package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

//

func init() {
	register(Command{
		Name:    "adopt",
		Group:   GroupUnit,
		Summary: "register existing unit worktrees",
		Spec: Spec{
			Positionals: []Positional{{Name: "targets", Nargs: Any, Help: "Worktree names or paths"}},
			Flags: []Flag{
				{Name: "all", Kind: Bool, Help: "Adopt all unmanaged worktrees for this repo"},
				{Name: "base", Kind: Value, Help: "Override base ref used to compute merge-base"},
				{Name: "spec", Kind: Value, Help: "Attach requirement spec when adopting a single unit"},
				{Name: "spec-file", Kind: Value, Help: "Path to requirement spec file"},
				{Name: "train", Kind: Value, Help: "Target train"},
			},
		},
		Run: func(c *Ctx) error {
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Adopt(e, lifecycle.AdoptOptions{
					Targets: c.Args.Strings("targets"), All: c.Args.Bool("all"), Base: c.Args.String("base"),
					Spec: c.Args.String("spec"), SpecFile: c.Args.String("spec-file"), Train: c.Args.String("train"),
				})
			})
		},
	})
}
