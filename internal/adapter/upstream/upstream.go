// Package upstream resolves and runs the upstream sync command that merges
// an upstream snapshot into an empty train.
//

package upstream

import (
	"context"
	"errors"
	"time"

	"github.com/nexu-io/gtrain/internal/proc"
)

// Sources of the sync command.
const (
	SourceFlag   = "flag"   // --cmd
	SourcePolicy = "policy" // upstream.sync_cmd
	SourceLegacy = "config.json"
)

// Override carries the command-line overrides.
type Override struct {
	Ref     string // --ref: upstream ref to merge
	Cmd     string // --cmd: full command
	Timeout time.Duration
}

// Sync is a resolved sync command.
type Sync struct {
	Cmd     string        `json:"cmd"`
	Timeout time.Duration `json:"timeout"`
	Source  string        `json:"source"`
}

// Syncer runs a sync command in the _sync-<train> worktree. The command
// leaves a merge (possibly with conflicts) for the caller to inspect.
type Syncer interface {
	Run(ctx context.Context, dir string, s Sync, logPath string, env []string) (proc.Result, error)
}

// ErrNotConfigured: no sync command in flags or policy.
var ErrNotConfigured = errors.New("no upstream sync command: set upstream.sync_cmd in .train/policy or pass --cmd")

// ErrNotImplemented is returned by the stubs.
var ErrNotImplemented = errors.New("upstream adapter not implemented")
