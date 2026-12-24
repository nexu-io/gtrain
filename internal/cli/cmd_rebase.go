package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

func init() {
	register(Command{
		Name:    "rebase",
		Group:   GroupUnit,
		Summary: "rebase an open unit onto the latest contract, dependency, or train base and update fork_point",
		Spec: Spec{
			Positionals: []Positional{{Name: "unit", Nargs: Opt, Help: "Unit name (defaults to current worktree)"}},
			Flags: []Flag{
				{Name: "onto", Kind: Value, Metavar: "REF", Help: "Explicit commit/ref to rebase onto (default: moved --on dep, sealed contract, or train base)"},
				{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "Target train whose contract/base to rebase onto"},
				{Name: "continue", Kind: Bool, Help: "Finish an in-progress conflicted rebase and update fork_point"},
				{Name: "abort", Kind: Bool, Help: "Abort an in-progress conflicted rebase"},
				{Name: "auto-resolve", Kind: Bool, Help: "Automatically resolve rebase conflicts (mechanical tier first, then worker agent unless --resolve-mode mechanical)"},
				{Name: "resolve-mode", Kind: Value, Metavar: "MODE", Help: "Conflict auto-resolution mode: off, mechanical, or agent (implies --auto-resolve when not off)"},
				{Name: "resolve-runner", Kind: Value, Help: "Worker runner for agent conflict resolution (codex, claude, or policy worker.runners name)"},
				{Name: "resolve-model", Kind: Value, Help: "Worker model for agent conflict resolution"},
				{Name: "resolve-cmd", Kind: Value, Metavar: "CMD", Help: "One-off shell command for agent conflict resolution"},
				{Name: "resolve-timeout", Kind: Value, Metavar: "DURATION", Help: "Per-step timeout for agent conflict resolution (default: policy schedule.auto_resolve_timeout)"},
				{Name: "resolve-max-files", Kind: Value, Metavar: "N", Help: "Maximum conflicted files per commit eligible for auto-resolve"},
			},
		},
		Run: func(c *Ctx) error {
			timeout, err := c.Args.Duration("resolve-timeout", 0)
			if err != nil {
				return err
			}
			maxFiles, err := c.Args.Int("resolve-max-files", 0)
			if err != nil {
				return err
			}
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Rebase(e, lifecycle.RebaseOptions{
					Unit:        c.Args.String("unit"),
					Onto:        c.Args.String("onto"),
					Train:       c.Args.String("train"),
					Continue:    c.Args.Bool("continue"),
					Abort:       c.Args.Bool("abort"),
					AutoResolve: c.Args.Bool("auto-resolve"),
					ResolveMode: c.Args.String("resolve-mode"),
					Runner:      c.Args.String("resolve-runner"),
					Model:       c.Args.String("resolve-model"),
					Cmd:         c.Args.String("resolve-cmd"),
					Timeout:     timeout,
					MaxFiles:    maxFiles,
				})
			})
		},
	})
}
