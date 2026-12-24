package upstream

import (
	"context"
	"regexp"
	"strings"

	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
)

// Resolve picks the sync command in priority order:
// --ref merges that ref with `git merge --no-ff --no-commit`, else --cmd,
// else policy upstream.sync_cmd, else ErrNotConfigured. The timeout is
// o.Timeout when set, else upstream.timeout.
func Resolve(pol policy.Upstream, o Override) (Sync, error) {
	timeout := pol.Timeout.D()
	if o.Timeout > 0 {
		timeout = o.Timeout
	}
	switch {
	case o.Ref != "":
		return Sync{Cmd: "git merge --no-ff --no-commit " + ShellQuote(o.Ref), Timeout: timeout, Source: SourceFlag}, nil
	case o.Cmd != "":
		return Sync{Cmd: o.Cmd, Timeout: timeout, Source: SourceFlag}, nil
	case strings.TrimSpace(pol.SyncCmd) != "":
		return Sync{Cmd: pol.SyncCmd, Timeout: timeout, Source: SourcePolicy}, nil
	}
	return Sync{}, ErrNotConfigured
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// ShellQuote quotes s for a POSIX shell the way Python's shlex.quote does.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// New returns the proc-backed syncer.
func New() Syncer { return shell{} }

type shell struct{}

// Run runs s.Cmd in dir as `zsh -lc`, its output appended to logPath, with
// the tool directories of env's PATH first (a login shell may reorder PATH;
// the legacy writer re-exported its preferred directories the same way).
func (shell) Run(ctx context.Context, dir string, s Sync, logPath string, env []string) (proc.Result, error) {
	cmd := s.Cmd
	if path, ok := proc.Getenv(env, "PATH"); ok && path != "" {
		cmd = "export PATH=" + ShellQuote(path) + `:"$PATH"; ` + cmd
	}
	return proc.Run(ctx, proc.Cmd{Shell: cmd, Dir: dir, Env: env, LogPath: logPath, Timeout: s.Timeout})
}
