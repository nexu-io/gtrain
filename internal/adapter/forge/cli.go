package forge

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
)

// ErrUnsupported: the forge cannot do this through its CLI (Managed does not
// expose ready or merge; an unknown forge has no PRs). Callers say what to
// do instead.
var ErrUnsupported = errors.New("not supported by this forge")

// CmdError is a failed forge CLI call: "<label> failed: <stderr or stdout>",
// as the legacy writer reported them.
type CmdError struct {
	Label string
	Msg   string
}

func (e *CmdError) Error() string { return e.Label + " failed: " + e.Msg }

// call is one CLI invocation.
type call struct {
	argv    []string
	dir     string
	timeout time.Duration
	label   string // "tea pr create": names the call in errors
}

// runFunc runs a call and returns its stdout; tests replace it.
type runFunc func(ctx context.Context, c call) (string, error)

// execRun runs calls through proc: own process group, timeout, captured
// output. A missing CLI and a timeout are clean errors.
func execRun(env []string) runFunc {
	return func(ctx context.Context, c call) (string, error) {
		res, out, errOut, err := proc.Output(ctx, proc.Cmd{Argv: c.argv, Dir: c.dir, Env: env, Timeout: c.timeout})
		if err != nil {
			if errors.Is(err, exec.ErrNotFound) {
				return "", &CmdError{c.label, fmt.Sprintf("the %s CLI is not installed (not found on PATH)", c.argv[0])}
			}
			return "", &CmdError{c.label, err.Error()}
		}
		head := c.argv
		if len(head) > 3 {
			head = head[:3]
		}
		switch {
		case res.TimedOut:
			return out, &CmdError{c.label, fmt.Sprintf("%s timed out after %s", strings.Join(head, " "), c.timeout)}
		case res.Canceled:
			return out, &CmdError{c.label, "canceled"}
		case res.Code != 0:
			msg := strings.TrimSpace(errOut)
			if msg == "" {
				msg = strings.TrimSpace(out)
			}
			if msg == "" {
				msg = fmt.Sprintf("exit status %d", res.Code)
			}
			return out, &CmdError{c.label, msg}
		}
		return out, nil
	}
}

// base is what every CLI forge shares.
type base struct {
	repo   Repo
	pol    policy.Forge
	dir    string // main checkout
	read   time.Duration
	mutate time.Duration
	run    runFunc
}

func (b *base) Repo() Repo { return b.repo }

func (b *base) get(ctx context.Context, dir, label string, argv ...string) (string, error) {
	return b.run(ctx, call{argv: argv, dir: dir, timeout: b.read, label: label})
}

func (b *base) set(ctx context.Context, dir, label string, argv ...string) (string, error) {
	return b.run(ctx, call{argv: argv, dir: dir, timeout: b.mutate, label: label})
}

// gitPush publishes the branch (`git push --force-with-lease -u
// <remote> <branch>:<branch>`, now with a timeout).
func (b *base) gitPush(ctx context.Context, req PushRequest) error {
	dir := req.Dir
	if dir == "" {
		dir = b.dir
	}
	_, err := b.set(ctx, "", "git push", "git", "-C", dir, "push", "--force-with-lease", "-u", b.repo.Remote, req.Branch+":"+req.Branch)
	return err
}

// unknown is a remote that is no known forge: push only.
type unknown struct{ base }

func (f *unknown) ListOpen(ctx context.Context) ([]PR, error) { return nil, nil }
func (f *unknown) Push(ctx context.Context, req PushRequest) error {
	return f.gitPush(ctx, req)
}
func (f *unknown) Create(ctx context.Context, req CreateRequest) (PR, error) {
	return PR{}, ErrUnsupported
}
func (f *unknown) UpdateBody(ctx context.Context, number int, bodyFile string) error {
	return ErrUnsupported
}
func (f *unknown) Snapshot(ctx context.Context, number int) (Snapshot, error) {
	return Snapshot{}, fmt.Errorf("unsupported remote forge '%s' for PR inspection", f.repo.Kind)
}
func (f *unknown) Ready(ctx context.Context, number int) error       { return ErrUnsupported }
func (f *unknown) Merge(ctx context.Context, req MergeRequest) error { return ErrUnsupported }

// checkStyle refuses anything but rebase and merge: squash would collapse a
// multi-unit train into one commit.
func checkStyle(style string) error {
	if style != "rebase" && style != "merge" {
		return fmt.Errorf("merge style %q: only rebase or merge (never squash)", style)
	}
	return nil
}
