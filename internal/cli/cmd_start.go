package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

//

func init() {
	register(Command{
		Name:    "start",
		Group:   GroupTrain,
		Summary: "start a train; --stack stacks it on another, --no-switch keeps the active train",
		Spec: Spec{
			Positionals: []Positional{{Name: "name", Nargs: Opt, Help: "Optional train label (default: 1h rolling train main-MMDD-HH in local time; do not name after a feature or release number)"}},
			Flags: []Flag{
				{Name: "base", Kind: Value, Help: "Target trunk ref (default: origin/main; trunk-only, no release/* branches)"},
				{Name: "stack", Kind: Optional, Const: lifecycle.StackActive,
					Help: "Stack on top of the active (or named) sealed train, so collecting goes on while it waits for CI"},
				{Name: "force", Kind: Bool,
					Help: "Override a start limit (requires --reason; emergency parallel train only)"},
				{Name: "reason", Kind: Value, Metavar: "TEXT",
					Help: "Why a start limit is overridden (required with --force)"},
				{Name: "no-switch", Kind: Bool, Help: "Create train without overwriting the repo-wide active_train pointer"},
				{Name: "no-sync", Kind: Bool, Help: "Do not merge the repository's upstream into the new train"},
				{Name: "no-window", Kind: Bool, Help: "Create train without a scheduled cutoff window"},
				{Name: "no-fetch", Kind: Bool, Help: "Skip automatic git fetch origin <base> before opening a non-stacked train"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "Bound the upstream sync command (default: policy upstream.timeout)"},
			},
		},
		Run: func(c *Ctx) error {
			timeout, err := c.Args.Duration("timeout", 0)
			if err != nil {
				return err
			}
			if c.Args.String("reason") != "" && !c.Args.Bool("force") {
				return Usagef("--reason goes with --force")
			}
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Start(e, lifecycle.StartOptions{
					Name: c.Args.String("name"), Base: c.Args.String("base"), Stack: c.Args.String("stack"),
					Force: c.Args.Bool("force"), Reason: c.Args.String("reason"),
					NoSwitch: c.Args.Bool("no-switch"), NoSync: c.Args.Bool("no-sync"),
					NoWindow: c.Args.Bool("no-window"), NoFetch: c.Args.Bool("no-fetch"), Timeout: timeout,
				})
			})
		},
	})
}
