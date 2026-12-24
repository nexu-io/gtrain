package policy

import "time"

// Upstream section.
//
// A repository that keeps an upstream snapshot under its trains names the
// command here; `sync --ref` / `--cmd` override it for one run.
type Upstream struct {
	// SyncCmd runs in the _sync-<train> worktree (zsh -lc) and must leave a
	// `git merge --no-commit` (or commits) there, as in the legacy writer.
	SyncCmd string `yaml:"sync_cmd" json:"sync_cmd,omitempty"`
	// Timeout bounds one sync command (default 600 s).
	Timeout Duration `yaml:"timeout" json:"timeout"`
}

func (u *Upstream) setDefaults() {
	if u.Timeout == 0 {
		u.Timeout = Duration(600 * time.Second)
	}
}

func (u *Upstream) validate(pr *problems) {
	if u.Timeout < 0 {
		pr.add("upstream.timeout", "negative timeout")
	}
}
