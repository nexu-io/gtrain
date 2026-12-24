// Package proc runs every subprocess of train: in its own process group,
// with a timeout (SIGTERM, then SIGKILL after a grace period), optional
// output to a log file, and a result that tells exit code, elapsed time and
// whether the timeout fired. Nothing else in train calls os/exec.
//
// stable contract. Change only additively.
package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// DefaultGrace is the time between SIGTERM and SIGKILL.
const DefaultGrace = 5 * time.Second

// Cmd describes one subprocess. Exactly one of Argv and Shell is set.
type Cmd struct {
	Argv  []string // executed directly; Argv[0] is looked up on the Env PATH
	Shell string   // run as `zsh -lc <Shell>` (login shell, like the legacy writer)
	Dir   string
	// Env is the complete environment (os.Environ form). Nil inherits the
	// process environment.
	Env   []string
	Stdin io.Reader // nil: /dev/null
	// Stdout and Stderr receive the output. When nil and LogPath is set, both
	// go to the log file; when nil otherwise, they are discarded.
	Stdout, Stderr io.Writer
	LogPath        string        // appended to (created with parents)
	Timeout        time.Duration // 0: no timeout
	Grace          time.Duration // 0: DefaultGrace
	// Hold is kept open for as long as the command runs, by a shell that
	// starts the command and waits for it; the command and its children do
	// not get these files, so nothing they do with descriptors closes them.
	Hold []*os.File
	// OnStart, when set, is called with the pid (= process group id) right
	// after the process started.
	OnStart func(pid int)
}

// Result describes how a subprocess ended.
type Result struct {
	// Code is the exit code; -N when killed by signal N.
	Code     int
	Elapsed  time.Duration
	TimedOut bool // the timeout fired and the group was terminated
	Canceled bool // the context was canceled and the group was terminated
	PID      int
}

// OK reports a zero exit that was neither timed out nor canceled.
func (r Result) OK() bool { return r.Code == 0 && !r.TimedOut && !r.Canceled }

// ShellArgv returns the argv the legacy writer used for shell strings:
// /bin/zsh -lc <cmd>, or /bin/sh -c <cmd> where zsh does not exist.
func ShellArgv(cmd string) []string {
	if _, err := os.Stat("/bin/zsh"); err == nil {
		return []string{"/bin/zsh", "-lc", cmd}
	}
	return []string{"/bin/sh", "-c", cmd}
}

// Run starts c and waits for it. Start errors (binary missing, bad dir) are
// returned as error with an empty Result; a process that ran returns a nil
// error whatever its exit code.
func Run(ctx context.Context, c Cmd) (Result, error) {
	argv := c.Argv
	if c.Shell != "" {
		if len(argv) > 0 {
			return Result{}, errors.New("proc: both Argv and Shell set")
		}
		argv = ShellArgv(c.Shell)
	}
	if len(argv) == 0 {
		return Result{}, errors.New("proc: empty command")
	}
	path, err := LookPath(argv[0], c.Env)
	if err != nil {
		return Result{}, err
	}
	if len(c.Hold) > 0 {
		// A list, not one simple command: a shell would exec that in place
		// and the files would have no holder.
		script := `"$@"`
		for i := range c.Hold {
			script += fmt.Sprintf(" %d>&-", 3+i)
		}
		argv = append([]string{"/bin/sh", "-c", script + "; exit $?", "sh", path}, argv[1:]...)
		path = argv[0]
	}
	cmd := exec.Command(path, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	cmd.Stdin = c.Stdin
	cmd.ExtraFiles = c.Hold
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// An orphaned grandchild holding our pipes must not hang Wait forever.
	cmd.WaitDelay = 2 * time.Second

	stdout, stderr := c.Stdout, c.Stderr
	if c.LogPath != "" && (stdout == nil || stderr == nil) {
		if err := os.MkdirAll(filepath.Dir(c.LogPath), 0o755); err != nil {
			return Result{}, err
		}
		f, err := os.OpenFile(c.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return Result{}, err
		}
		defer f.Close()
		if stdout == nil {
			stdout = f
		}
		if stderr == nil {
			stderr = f
		}
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("start %s: %w", argv[0], err)
	}
	pid := cmd.Process.Pid
	if c.OnStart != nil {
		c.OnStart(pid)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var timer <-chan time.Time
	if c.Timeout > 0 {
		t := time.NewTimer(c.Timeout)
		defer t.Stop()
		timer = t.C
	}
	grace := c.Grace
	if grace <= 0 {
		grace = DefaultGrace
	}

	res := Result{PID: pid}
	var waitErr error
	select {
	case waitErr = <-done:
	case <-timer:
		res.TimedOut = true
		waitErr = terminate(pid, grace, done)
	case <-ctx.Done():
		res.Canceled = true
		waitErr = terminate(pid, grace, done)
	}
	res.Elapsed = time.Since(start)
	res.Code = exitCode(cmd.ProcessState, waitErr)
	return res, nil
}

// terminate sends SIGTERM to the process group, waits grace, then SIGKILLs
// the group, and returns Wait's error.
func terminate(pid int, grace time.Duration, done <-chan error) error {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case err := <-done:
		_ = syscall.Kill(-pid, syscall.SIGKILL) // stragglers in the group
		return err
	case <-time.After(grace):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return <-done
	}
}

func exitCode(ps *os.ProcessState, waitErr error) int {
	if ps == nil {
		if waitErr != nil {
			return -1
		}
		return 0
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -int(ws.Signal())
	}
	return ps.ExitCode()
}

// Output runs c capturing stdout and stderr (c.Stdout/c.Stderr are ignored).
func Output(ctx context.Context, c Cmd) (Result, string, string, error) {
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	res, err := Run(ctx, c)
	return res, out.String(), errb.String(), err
}

// LookPath resolves file on the PATH of env (or the process PATH when env
// is nil or has none), so a command sees the PATH the caller computed.
func LookPath(file string, env []string) (string, error) {
	if strings.Contains(file, "/") {
		return file, nil
	}
	pathEnv, ok := Getenv(env, "PATH")
	if env == nil || !ok {
		pathEnv = os.Getenv("PATH")
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		p := filepath.Join(dir, file)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("`%s` not found on PATH: %w", file, exec.ErrNotFound)
}

// Getenv reads key from an os.Environ-style list (last one wins).
func Getenv(env []string, key string) (string, bool) {
	val, found := "", false
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			val, found = v, true
		}
	}
	return val, found
}

// Setenv returns env with key set to val (replacing earlier entries).
func Setenv(env []string, key, val string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && k == key {
			continue
		}
		out = append(out, kv)
	}
	return append(out, key+"="+val)
}

// ToolPath selects existing dirs among
// ~/.local/bin, /opt/homebrew/bin, /usr/local/bin, ~/go/bin
// first, then the rest of path, without duplicates.
func ToolPath(home, path string) string {
	preferred := []string{
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		filepath.Join(home, "go", "bin"),
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range preferred {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	for _, d := range filepath.SplitList(path) {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return strings.Join(out, string(filepath.ListSeparator))
}
