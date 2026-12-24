package cli

import (
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/importer"
)

// `status` (alias `ls`) lists trains, open units, paused syncs and replays, unmanaged
// worktrees; `--json` prints the raw records in the legacy layout. Read-only:
// it takes no lock and never persists displayed notes.

func init() {
	register(Command{
		Name:     "status",
		Group:    GroupTrain,
		Summary:  "show trains, units, gates and notes",
		ReadOnly: true,
		Aliases:  []string{"ls"},
		Spec: Spec{Flags: []Flag{
			{Name: "json", Kind: Bool, Help: "Emit machine-readable JSON"},
		}},
		Run: runStatus,
	})
}

func runStatus(c *Ctx) error {
	st, err := currentState(c)
	if err != nil {
		return err
	}
	v := &importer.StatusView{
		State: st, Repo: c.Repo.Name, Main: c.Repo.Main, WorktreeBase: c.WorktreeBase(),
		Session: c.Session, Me: c.Identity.Label, Prog: c.Prog, Now: c.Now(),
		Git: func(dir string) *gitx.Git { return c.GitAt(dir) },
	}
	if c.JSON {
		return v.JSON(c.Stdout)
	}
	return v.Text(c.Stdout)
}
