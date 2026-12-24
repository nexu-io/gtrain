package cli

import "github.com/nexu-io/gtrain/internal/lifecycle"

//

func init() {
	register(Command{
		Name:    "sync",
		Group:   GroupBase,
		Summary: "merge an upstream snapshot into an empty train",
		Spec: Spec{
			Flags: []Flag{
				{Name: "train", Kind: Value, Help: "Target train branch"},
				{Name: "ref", Kind: Value, Help: "Upstream ref to merge with a plain `git merge --no-ff`"},
				{Name: "cmd", Kind: Value, Help: "Command that prepares the merge without committing it (overrides policy upstream.sync_cmd)"},
				{Name: "continue", Kind: Bool, Help: "Commit the resolved merge and seal it as the train's base layer"},
				{Name: "abort", Kind: Bool, Help: "Drop the prepared merge, leaving the train unchanged"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "Bound the sync command (default: policy upstream.timeout)"},
			},
		},
		Run: func(c *Ctx) error {
			timeout, err := c.Args.Duration("timeout", 0)
			if err != nil {
				return err
			}
			return runLifecycle(c, func(e *lifecycle.Env) error {
				return lifecycle.Sync(e, lifecycle.SyncOptions{
					Train: c.Args.String("train"), Ref: c.Args.String("ref"), Cmd: c.Args.String("cmd"),
					Continue: c.Args.Bool("continue"), Abort: c.Args.Bool("abort"), Timeout: timeout,
				})
			})
		},
	})
}
