package cli

import (
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/importer"
)

// `who` lists the sessions
// registered on a unit, how to reach them, and its notes. Notes are settled for display only.

func init() {
	register(Command{
		Name:     "who",
		Group:    GroupCollab,
		Summary:  "show who is working on what",
		ReadOnly: true,
		NoNotes:  func(*Args) bool { return true },
		Spec: Spec{Positionals: []Positional{
			{Name: "unit", Nargs: Opt, Help: "Unit name (default: every unit not yet landed)"},
		}},
		Run: runWho,
	})
}

func runWho(c *Ctx) error {
	st, err := currentState(c)
	if err != nil {
		return err
	}
	v := &importer.WhoView{
		State: st, Unit: c.Args.String("unit"), Me: c.Identity.Label, Prog: c.Prog,
		Git: func(dir string) *gitx.Git { return c.GitAt(dir) },
	}
	r, err := v.Report()
	if err != nil {
		return Failf("%s", err)
	}
	if c.JSON {
		return c.PrintJSON(r)
	}
	return v.Text(c.Stdout, r)
}
