// Package gitx runs git through proc: always `git -C <dir>`, always with a
// timeout, errors carrying stderr. It holds no train knowledge.
//
// stable contract. Change only additively.
package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/proc"
)

// DefaultTimeout bounds every local git call; network calls (fetch, push)
// should use WithTimeout.
const DefaultTimeout = 2 * time.Minute

// Git runs git in Dir.
type Git struct {
	Dir     string
	Env     []string // nil: the process environment
	Timeout time.Duration
	Ctx     context.Context // nil: context.Background()
}

// New returns a Git for dir with the default timeout.
func New(dir string, env []string) *Git {
	return &Git{Dir: dir, Env: env, Timeout: DefaultTimeout}
}

// In returns a copy running in another directory.
func (g *Git) In(dir string) *Git {
	c := *g
	c.Dir = dir
	return &c
}

// WithTimeout returns a copy with another timeout.
func (g *Git) WithTimeout(d time.Duration) *Git {
	c := *g
	c.Timeout = d
	return &c
}

// Error is a failed git invocation.
type Error struct {
	Dir      string
	Args     []string
	Code     int
	Stdout   string
	Stderr   string
	TimedOut bool
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = strings.TrimSpace(e.Stdout)
	}
	if e.TimedOut {
		msg = "timed out"
	}
	return fmt.Sprintf("git %s failed in %s: %s", strings.Join(e.Args, " "), e.Dir, msg)
}

// ExitCode returns the git exit code of err, or -1 when err is not a git
// exit (start failure, timeout).
func ExitCode(err error) int {
	var ge *Error
	if errors.As(err, &ge) && !ge.TimedOut {
		return ge.Code
	}
	return -1
}

// Run runs git with args and returns raw stdout. A non-zero exit is an *Error.
func (g *Git) Run(args ...string) (string, error) {
	return g.RunInput("", args...)
}

// RunInput is Run with stdin.
func (g *Git) RunInput(stdin string, args ...string) (string, error) {
	ctx := g.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	c := proc.Cmd{Argv: append([]string{"git", "-C", g.Dir}, args...), Env: g.Env, Timeout: timeout}
	if stdin != "" {
		c.Stdin = strings.NewReader(stdin)
	}
	res, out, errOut, err := proc.Output(ctx, c)
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	if !res.OK() {
		return out, &Error{Dir: g.Dir, Args: args, Code: res.Code, Stdout: out, Stderr: errOut, TimedOut: res.TimedOut || res.Canceled}
	}
	return out, nil
}

// Out runs git and returns stdout without the trailing newline.
func (g *Git) Out(args ...string) (string, error) {
	out, err := g.Run(args...)
	return strings.TrimRight(out, "\n"), err
}

// Lines runs git and returns the non-empty lines of stdout.
func (g *Git) Lines(args ...string) ([]string, error) {
	out, err := g.Run(args...)
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimRight(l, "\r"); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// CommonDir returns `rev-parse --git-common-dir`, made absolute.
func (g *Git) CommonDir() (string, error) {
	out, err := g.Out("rev-parse", "--path-format=absolute", "--git-common-dir")
	return out, err
}

// TopLevel returns the worktree top of Dir.
func (g *Git) TopLevel() (string, error) {
	return g.Out("rev-parse", "--show-toplevel")
}

// RevParse resolves ref to a commit SHA (`rev-parse --verify <ref>^{commit}`).
func (g *Git) RevParse(ref string) (string, error) {
	return g.Out("rev-parse", "--verify", "--quiet", ref+"^{commit}")
}

// Verify reports whether ref resolves to a commit.
func (g *Git) Verify(ref string) bool {
	_, err := g.RevParse(ref)
	return err == nil
}

// Tree returns the tree hash of a commit (`rev-parse <rev>^{tree}`): the
// content hash evidence binds to.
func (g *Git) Tree(rev string) (string, error) {
	return g.Out("rev-parse", "--verify", "--quiet", rev+"^{tree}")
}

// MergeBase returns the merge base of a and b.
func (g *Git) MergeBase(a, b string) (string, error) {
	return g.Out("merge-base", a, b)
}

// IsAncestor reports whether a is an ancestor of b. Exit 1 is "no"; any
// other failure is an error.
func (g *Git) IsAncestor(a, b string) (bool, error) {
	_, err := g.Run("merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	if ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

// DiffNames lists changed paths. threeDot compares the merge base of a and b
// with b (`a...b`), as unit checks do; otherwise `a b`.
func (g *Git) DiffNames(a, b string, threeDot bool) ([]string, error) {
	if threeDot {
		return g.Lines("diff", "--name-only", a+"..."+b)
	}
	return g.Lines("diff", "--name-only", a, b)
}

// Unmerged lists paths with unresolved conflicts in the worktree.
func (g *Git) Unmerged() ([]string, error) {
	return g.Lines("diff", "--name-only", "--diff-filter=U")
}

// StatusPorcelain returns `status --porcelain` (empty when clean).
func (g *Git) StatusPorcelain() (string, error) {
	return g.Out("status", "--porcelain")
}

// Dirty reports uncommitted or untracked files.
func (g *Git) Dirty() (bool, error) {
	out, err := g.StatusPorcelain()
	return out != "", err
}

// RevList runs `rev-list <args>` and returns the SHAs.
func (g *Git) RevList(args ...string) ([]string, error) {
	return g.Lines(append([]string{"rev-list"}, args...)...)
}

// RevListCount runs `rev-list --count <args>`.
func (g *Git) RevListCount(args ...string) (int, error) {
	out, err := g.Out(append([]string{"rev-list", "--count"}, args...)...)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

// LsFiles runs `ls-files -- <patterns>`.
func (g *Git) LsFiles(patterns ...string) ([]string, error) {
	return g.Lines(append([]string{"ls-files", "--"}, patterns...)...)
}

// ConfigGet returns a config value; ok is false when unset.
func (g *Git) ConfigGet(key string) (string, bool, error) {
	out, err := g.Out("config", "--get", key)
	if err != nil {
		if ExitCode(err) == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	return out, true, nil
}

// ConfigSet sets a config value in the repository config.
func (g *Git) ConfigSet(key, value string) error {
	_, err := g.Run("config", key, value)
	return err
}

// BranchCreate creates branch at start.
func (g *Git) BranchCreate(name, start string) error {
	_, err := g.Run("branch", name, start)
	return err
}

// BranchForce moves (or creates) branch to commit (`branch -f`).
func (g *Git) BranchForce(name, commit string) error {
	_, err := g.Run("branch", "-f", name, commit)
	return err
}

// BranchDelete deletes a branch (-D when force).
func (g *Git) BranchDelete(name string, force bool) error {
	flag := "-d"
	if force {
		flag = "-D"
	}
	_, err := g.Run("branch", flag, name)
	return err
}

// UpdateRef points ref at sha; DeleteRef removes it.
func (g *Git) UpdateRef(ref, sha string) error {
	_, err := g.Run("update-ref", ref, sha)
	return err
}

func (g *Git) DeleteRef(ref string) error {
	_, err := g.Run("update-ref", "-d", ref)
	return err
}

// WorktreeAddOptions controls `worktree add`.
type WorktreeAddOptions struct {
	NewBranch  string // -b <branch>
	Detach     bool   // --detach
	LockReason string // --lock --reason <r>
	Force      bool   // --force
}

// WorktreeAdd runs `worktree add [opts] <path> <commitish>`.
func (g *Git) WorktreeAdd(path, commitish string, o WorktreeAddOptions) error {
	args := []string{"worktree", "add"}
	if o.Force {
		args = append(args, "--force")
	}
	if o.LockReason != "" {
		args = append(args, "--lock", "--reason", o.LockReason)
	}
	if o.Detach {
		args = append(args, "--detach")
	}
	if o.NewBranch != "" {
		args = append(args, "-b", o.NewBranch)
	}
	args = append(args, path)
	if commitish != "" {
		args = append(args, commitish)
	}
	_, err := g.Run(args...)
	return err
}

// WorktreeRemove runs `worktree remove`; force 1 passes --force once, 2
// twice (removes locked worktrees too).
func (g *Git) WorktreeRemove(path string, force int) error {
	args := []string{"worktree", "remove"}
	for i := 0; i < force; i++ {
		args = append(args, "--force")
	}
	_, err := g.Run(append(args, path)...)
	return err
}

// WorktreePrune runs `worktree prune`.
func (g *Git) WorktreePrune() error {
	_, err := g.Run("worktree", "prune")
	return err
}

// WorktreeLock / WorktreeUnlock lock a worktree with a reason.
func (g *Git) WorktreeLock(path, reason string) error {
	args := []string{"worktree", "lock"}
	if reason != "" {
		args = append(args, "--reason", reason)
	}
	_, err := g.Run(append(args, path)...)
	return err
}

func (g *Git) WorktreeUnlock(path string) error {
	_, err := g.Run("worktree", "unlock", path)
	return err
}

// Worktree is one entry of `worktree list --porcelain`.
type Worktree struct {
	Path     string
	Head     string
	Branch   string // short name ("unit/x"); empty when detached
	Detached bool
	Bare     bool
	Locked   bool
	Reason   string // lock reason
}

// WorktreeList parses `worktree list --porcelain`; the first entry is the
// main checkout.
func (g *Git) WorktreeList() ([]Worktree, error) {
	out, err := g.Run("worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var list []Worktree
	var cur *Worktree
	for _, line := range strings.Split(out, "\n") {
		key, val, _ := strings.Cut(line, " ")
		switch key {
		case "worktree":
			list = append(list, Worktree{Path: val})
			cur = &list[len(list)-1]
		case "HEAD":
			if cur != nil {
				cur.Head = val
			}
		case "branch":
			if cur != nil {
				cur.Branch = strings.TrimPrefix(val, "refs/heads/")
			}
		case "detached":
			if cur != nil {
				cur.Detached = true
			}
		case "bare":
			if cur != nil {
				cur.Bare = true
			}
		case "locked":
			if cur != nil {
				cur.Locked, cur.Reason = true, val
			}
		}
	}
	return list, nil
}

// CherryPickOptions controls `cherry-pick`.
type CherryPickOptions struct {
	Mainline      int  // -m <n> (picking a merge)
	KeepRedundant bool // --keep-redundant-commits
	AllowEmpty    bool // --allow-empty
	NoCommit      bool // --no-commit
}

// CherryPick picks commits in order with `-c core.editor=true`, so it never
// waits for an editor.
func (g *Git) CherryPick(commits []string, o CherryPickOptions) error {
	args := []string{"-c", "core.editor=true", "cherry-pick"}
	if o.Mainline > 0 {
		args = append(args, "-m", strconv.Itoa(o.Mainline))
	}
	if o.KeepRedundant {
		args = append(args, "--keep-redundant-commits")
	}
	if o.AllowEmpty {
		args = append(args, "--allow-empty")
	}
	if o.NoCommit {
		args = append(args, "--no-commit")
	}
	_, err := g.Run(append(args, commits...)...)
	return err
}

// CherryPickContinue / Abort / Skip drive an in-progress cherry-pick.
func (g *Git) CherryPickContinue() error {
	_, err := g.Run("-c", "core.editor=true", "cherry-pick", "--continue")
	return err
}

func (g *Git) CherryPickAbort() error {
	_, err := g.Run("cherry-pick", "--abort")
	return err
}

func (g *Git) CherryPickSkip() error {
	_, err := g.Run("cherry-pick", "--skip")
	return err
}

// RebaseContinue advances an in-progress rebase non-interactively, overriding
// any GIT_EDITOR in the caller's environment (such as GIT_EDITOR=false in CI
// or non-interactive harnesses).
func (g *Git) RebaseContinue() error {
	c := *g
	base := c.Env
	if base == nil {
		base = os.Environ()
	}
	c.Env = append(append([]string(nil), base...), "GIT_EDITOR=true")
	_, err := c.Run("-c", "core.editor=true", "rebase", "--continue")
	return err
}

// GitPath resolves `rev-parse --git-path <name>` (e.g. CHERRY_PICK_HEAD).
func (g *Git) GitPath(name string) (string, error) {
	return g.Out("rev-parse", "--path-format=absolute", "--git-path", name)
}

// SymbolicRef returns `symbolic-ref --quiet --short <ref>`.
func (g *Git) SymbolicRef(ref string) (string, error) {
	return g.Out("symbolic-ref", "--quiet", "--short", ref)
}

// AbbrevRef returns the current branch (`rev-parse --abbrev-ref HEAD`).
func (g *Git) AbbrevRef() (string, error) {
	return g.Out("rev-parse", "--abbrev-ref", "HEAD")
}

// Show returns `show <rev>:<path>` (file content at a revision).
func (g *Git) Show(rev, path string) (string, error) {
	return g.Run("show", rev+":"+path)
}

// RemoteURL returns `remote get-url <remote>`.
func (g *Git) RemoteURL(remote string) (string, error) {
	return g.Out("remote", "get-url", remote)
}
