package cli

import "github.com/nexu-io/gtrain/internal/assembly"

//

func init() {
	register(Command{
		Name:    "drop",
		Group:   GroupTrouble,
		Summary: "take a unit off a train and replay the rest",
		Spec: Spec{
			Positionals: []Positional{{Name: "unit", Nargs: Opt, Help: "boarded unit name to evict"}},
			Flags: []Flag{
				{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "target train branch"},
				{Name: "restore-worktree", Kind: Bool, Help: "recreate ~/code/.worktree/<repo>/<unit> at its boarded commit"},
				{Name: "cascade", Kind: Bool, Help: "also evict boarded units that were built on top of this one"},
				{Name: "ignore-deps", Kind: Bool, Help: "evict only this unit even if boarded units were built on top of it"},
				{Name: "continue", Kind: Bool, Help: "continue a replay paused on a conflict"},
				{Name: "abort", Kind: Bool, Help: "abort a paused replay, leaving the train unchanged"},
			},
		},
		Run: runDrop,
	})
}

func runDrop(c *Ctx) error {
	r, err := newAssembly(c)
	if err != nil {
		return err
	}
	return r.done(c, func() error {
		if done, err := r.resumeReplay(c); done {
			return err
		}
		unit := c.Args.String("unit")
		if unit == "" {
			return Failf("specify the boarded <unit> to evict (or --continue / --abort)")
		}
		st, err := c.State()
		if err != nil {
			return err
		}
		t, err := c.ResolveTrain(st, c.Args.String("train"))
		if err != nil {
			return err
		}
		return r.env.Drop(assembly.DropOptions{
			Train: t.Branch, Unit: unit, Restore: c.Args.Bool("restore-worktree"),
			Cascade: c.Args.Bool("cascade"), IgnoreDeps: c.Args.Bool("ignore-deps"),
		})
	}())
}
