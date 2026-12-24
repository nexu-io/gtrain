package sink

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"

	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
)

// New builds the sinks the policy configures; stateDir holds cursors
// (<state dir>/sinks/).
func New(pol policy.Sinks, stateDir string, env []string) (Sink, error) {
	var out Multi
	if pol.File != nil && pol.File.Path != "" {
		out = append(out, &File{Path: resolvePath(pol.File.Path, stateDir, env)})
	}
	if notify := pol.Notifier; notify != nil && len(notify.Bind) > 0 {
		out = append(out, NewNotifier(*notify, stateDir, env))
	}
	switch len(out) {
	case 0:
		return Nop{}, nil
	case 1:
		return out[0], nil
	}
	return out, nil
}

// resolvePath expands "~/" with HOME and makes a relative path relative to
// the state directory.
func resolvePath(p, stateDir string, env []string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := proc.Getenv(env, "HOME")
		return filepath.Join(home, p[1:])
	}
	if !filepath.IsAbs(p) {
		return filepath.Join(stateDir, p)
	}
	return p
}

// label is the gtrain-notify identity of this repository's train:
// agent:train-<first 8 hex of sha256(state dir)>.
func label(stateDir string) string {
	sum := sha256.Sum256([]byte(stateDir))
	return "agent:train-" + hex.EncodeToString(sum[:])[:8]
}
