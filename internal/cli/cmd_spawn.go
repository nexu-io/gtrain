package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

func init() {
	register(Command{
		Name:    "spawn",
		Group:   GroupUnit,
		Summary: "create a unit worktree and branch for one scoped change",
		Spec: Spec{
			Positionals: []Positional{{Name: "unit", Nargs: One, Help: "Short unit slug (e.g. seed-index)"}},
			Flags: []Flag{
				{Name: "scope", Kind: Value, Help: "Comma-separated domain scopes (e.g. seeds,orchard,garden) to guard against parallel collisions"},
				{Name: "spec", Kind: Value, Help: "Authoritative requirement / acceptance summary verified during L1 review"},
				{Name: "spec-file", Kind: Value, Help: "Path to file containing authoritative requirement spec"},
				{Name: "from", Kind: Value, Metavar: "FROM_REF", Help: "Override fork commit/ref"},
				{Name: "on", Kind: Value, Metavar: "ON_UNITS",
					Help: "Comma-separated unit(s) this one builds on, boarded or still open: forks from their commits and boards only after them"},
				{Name: "train", Kind: Value, Help: "Target train branch"},
			},
		},
		Run: func(c *Ctx) error {
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Spawn(e, lifecycle.SpawnOptions{
					Unit: c.Args.String("unit"), Scope: c.Args.String("scope"), Spec: c.Args.String("spec"), SpecFile: c.Args.String("spec-file"),
					From: c.Args.String("from"), On: c.Args.String("on"), Train: c.Args.String("train"),
				})
			})
		},
	})
}
