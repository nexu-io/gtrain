package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/proc"
)

// claudeReadTools is the tool allow-list of a read-only claude session.
const claudeReadTools = "Read,Grep,Glob,Bash(git log:*),Bash(git diff:*),Bash(git show:*),Bash(git status:*),Bash(rg:*)"

// CmdLabel is the reviewer label of a custom command: "cmd:<first word>".
func CmdLabel(cmd string) string {
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return "cmd:"
	}
	return "cmd:" + f[0]
}

// Label is the label of the session a request starts.
func (req Request) Label() string {
	if req.Cmd != "" {
		return CmdLabel(req.Cmd)
	}
	return req.Backend.Label()
}

type cliRunner struct{ env []string }

// argv builds the reviewer command line.
// stdoutIsReport says whether stdout is the report (claude, --cmd) or goes
// to the log with stderr (codex, which writes the report itself).
func (req Request) argv() (argv []string, stdoutIsReport bool, err error) {
	if req.Cmd != "" {
		return proc.ShellArgv(req.Cmd), !req.CmdWritesReport, nil
	}
	m := req.Backend.Model
	switch req.Backend.Runner {
	case Claude:
		argv = []string{"claude", "-p", "--model", m}
		if req.ReadOnly {
			argv = append(argv, "--allowedTools", claudeReadTools)
		} else {
			argv = append(argv, "--permission-mode", "bypassPermissions")
		}
		return argv, true, nil
	case Codex:
		m, e := SplitEffort(m)
		effort := `model_reasoning_effort="` + e + `"`
		if req.ReadOnly {
			// Strip desktop MCP/plugin servers during headless read-only reviews so
			// each review does not spawn computer-use/node_repl daemons or stall on
			// background model discovery.
			argv = []string{
				"codex", "exec", "-C", req.Dir, "-m", m, "-c", effort,
				"-c", "mcp_servers.node_repl.enabled=false",
				"--disable", "apps", "--disable", "browser_use", "--disable", "computer_use", "--disable", "chronicle",
				"-s", "read-only", "--ephemeral", "-o", req.ReportPath, "-",
			}
		} else {
			argv = []string{"codex", "exec", "-m", m, "-c", effort, "-s", "workspace-write", "-C", req.Dir, "-o", req.ReportPath, "-"}
		}
		return argv, false, nil
	case Agy:
		// Driven over ACP by runAgy; the report is the agent's last message.
		return agyArgv(), false, nil
	}
	return nil, false, fmt.Errorf("unsupported review runner '%s' (expected auto, codex, claude, or agy)", req.Backend.Runner)
}

// Run starts the session and waits for it. Start problems (missing CLI,
// unknown runner, bad directory) are errors; an exit code, an empty report
// or a timeout are results the caller judges.
func (r *cliRunner) Run(ctx context.Context, req Request) (Result, error) {
	env := req.Env
	if env == nil {
		env = r.env
	}
	res := Result{Label: req.Label(), Log: req.LogPath}
	argv, stdoutIsReport, err := req.argv()
	if err != nil {
		return res, err
	}
	if req.Cmd == "" {
		if _, err := proc.LookPath(argv[0], env); err != nil {
			if req.ReadOnly {
				return res, fmt.Errorf("`%s` CLI not found on PATH", argv[0])
			}
			return res, fmt.Errorf("`%s` CLI is not on PATH; cannot run worker", argv[0])
		}
	}

	guard := req.ReadOnly
	g := gitx.New(req.Dir, env)
	var head0, status0 string
	if guard {
		if head0, err = g.RevParse("HEAD"); err != nil {
			return res, err
		}
		if status0, err = g.StatusPorcelain(); err != nil {
			return res, err
		}
	}

	if req.Cmd == "" && req.Backend.Runner == Agy {
		body, pr, err := runAgy(ctx, req, env)
		if err != nil {
			return res, err
		}
		res.Code, res.Elapsed, res.TimedOut, res.PID = pr.Code, pr.Elapsed, pr.TimedOut, pr.PID
		if pr.Canceled {
			return res, fmt.Errorf("%s interrupted; see %s", res.Label, req.LogPath)
		}
		res.Report = body
		if req.ReportPath != "" && strings.TrimSpace(body) != "" {
			if err := writeFile(req.ReportPath, body+"\n"); err != nil {
				return res, err
			}
		}
		if guard && !res.TimedOut {
			res.Mutated = mutated(g, head0, status0)
		}
		return res, nil
	}

	var stdout bytes.Buffer
	c := proc.Cmd{Argv: argv, Dir: req.Dir, Env: env, Stdin: strings.NewReader(req.Prompt), LogPath: req.LogPath, Timeout: req.Timeout, OnStart: req.OnStart}
	if stdoutIsReport {
		c.Stdout = &stdout
		if req.LogPath == "" {
			c.Stderr = &bytes.Buffer{}
		}
	}
	pr, err := proc.Run(ctx, c)
	if err != nil {
		return res, err
	}
	res.Code, res.Elapsed, res.TimedOut, res.PID = pr.Code, pr.Elapsed, pr.TimedOut, pr.PID
	if pr.Canceled {
		return res, fmt.Errorf("%s interrupted; see %s", res.Label, req.LogPath)
	}

	if stdoutIsReport {
		body := stdout.String()
		if req.ReadOnly {
			body = strings.TrimSpace(body)
		}
		res.Report = body
		// The runner writes the report of a custom command always and a
		// model's only when it said something.
		if req.ReportPath != "" && (req.Cmd != "" || strings.TrimSpace(body) != "") {
			out := body
			if req.ReadOnly {
				out += "\n"
			}
			if err := writeFile(req.ReportPath, out); err != nil {
				return res, err
			}
		}
	} else if req.ReportPath != "" {
		data, err := os.ReadFile(req.ReportPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		res.Report = string(data)
	}

	if guard && !res.TimedOut {
		res.Mutated = mutated(g, head0, status0)
	}
	return res, nil
}

// mutated reports whether HEAD or `git status --porcelain` changed.
func mutated(g *gitx.Git, head0, status0 string) bool {
	head1, err1 := g.RevParse("HEAD")
	status1, err2 := g.StatusPorcelain()
	return err1 != nil || err2 != nil || head1 != head0 || status1 != status0
}

func writeFile(p, s string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(s), 0o644)
}

// codexEfforts are the reasoning levels a Codex model name may end in
// ("<model>-xhigh").
var codexEfforts = []string{"low", "medium", "high", "xhigh", "max", "ultra"}

// SplitEffort splits a trailing "-<effort>" off a Codex model name; a name
// without one runs at high.
func SplitEffort(model string) (string, string) {
	for _, e := range codexEfforts {
		if base, ok := strings.CutSuffix(model, "-"+e); ok && base != "" {
			return base, e
		}
	}
	return model, DefaultEffort
}
