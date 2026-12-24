// Package runner starts agent sessions: claude, codex, agy (Antigravity over
// the Agent Client Protocol) or a custom --cmd, read-only for reviews and
// writable for `run` workers.
//
// No model is named here. Every
// model, alias and family comes from the model configuration (modelcfg).
package runner

import (
	"context"
	"errors"
	"time"
)

// Runner kinds.
const (
	Auto   = "auto"
	Claude = "claude"
	Codex  = "codex"
	Agy    = "agy" // Antigravity CLI, driven over ACP (`agy acp`)
	Cmd    = "cmd" // custom --cmd
)

// Backend is a resolved runner and model.
type Backend struct {
	Runner string `json:"runner"`
	Model  string `json:"model"`
}

// Label is the reviewer label, "<runner>:<model>".
func (b Backend) Label() string { return b.Runner + ":" + b.Model }

// Request is one session.
type Request struct {
	Backend Backend
	Cmd     string // custom command (zsh -lc), replaces Backend
	// CmdWritesReport: the Cmd's stdout goes to the log with its stderr and
	// the command writes ReportPath itself (worker launch templates).
	CmdWritesReport bool
	// OnStart, when set, gets the session's process group id once it started.
	OnStart func(pgid int)
	// ReadOnly sessions must leave HEAD and `git status --porcelain` of Dir
	// unchanged; a change is reported in Result.Mutated.
	ReadOnly   bool
	Dir        string
	Prompt     string // stdin
	ReportPath string // where the report ends up
	LogPath    string
	Timeout    time.Duration // 0 = none
	Env        []string
}

// Result of a session. A timeout is a result, not an error: reviews map it
// to UNKNOWN.
type Result struct {
	Label    string        `json:"label"`
	Report   string        `json:"report"` // report text (also written to ReportPath)
	Code     int           `json:"exit_code"`
	Elapsed  time.Duration `json:"elapsed"`
	TimedOut bool          `json:"timed_out"`
	Mutated  bool          `json:"mutated"` // read-only guard tripped
	PID      int           `json:"pid"`
	Log      string        `json:"log"`
}

// Runner runs sessions.
type Runner interface {
	Run(ctx context.Context, req Request) (Result, error)
}

// ErrNotImplemented is returned by the stubs.
var ErrNotImplemented = errors.New("runner adapter not implemented")
