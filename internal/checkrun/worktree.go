package checkrun

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/proc"
)

var lockReasonRE = regexp.MustCompile(`^train pid (\d+)$`)

// PIDAlive reports whether pid runs (EPERM counts as alive).
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// ownerGone reports a worktree left behind by a throwaway checkout whose
// process no longer exists.
func ownerGone(main *gitx.Git, wt string) bool {
	list, err := main.WorktreeList()
	if err != nil {
		return false
	}
	for _, w := range list {
		if samePath(w.Path, wt) {
			m := lockReasonRE.FindStringSubmatch(w.Reason)
			if !w.Locked || m == nil {
				return false
			}
			pid, _ := strconv.Atoi(m[1])
			return !PIDAlive(pid)
		}
	}
	return false
}

func samePath(a, b string) bool {
	if r, err := filepath.EvalSymlinks(a); err == nil {
		a = r
	}
	if r, err := filepath.EvalSymlinks(b); err == nil {
		b = r
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// SweepOrphans removes the one-off ".train-ops-<pid>-<ms>" checkouts under
// base whose locking process is gone. Their cleanup runs in a defer, which a
// killed process (an agent's command timeout) never reaches, and their names
// are never asked for again, so nothing else would remove them.
func SweepOrphans(main *gitx.Git, base string) {
	list, err := main.WorktreeList()
	if err != nil {
		return
	}
	swept := false
	for _, w := range list {
		if !samePath(filepath.Dir(w.Path), base) || !strings.HasPrefix(filepath.Base(w.Path), ".train-ops-") {
			continue
		}
		m := lockReasonRE.FindStringSubmatch(w.Reason)
		if !w.Locked || m == nil {
			continue
		}
		if pid, _ := strconv.Atoi(m[1]); PIDAlive(pid) {
			continue
		}
		_ = main.WorktreeRemove(w.Path, 2)
		swept = true
	}
	if swept {
		_ = main.WorktreePrune()
	}
}

// Ephemeral: a detached checkout
// of commit under base, locked with "train pid <pid>". stable asks for the
// same path every time (Go keys its build cache on the path); a stable path
// left by a dead process is removed first, one in use falls back to a
// one-off ".train-ops-<pid>-<ms>". The returned cleanup removes it.
func Ephemeral(main *gitx.Git, base, commit, stable string, now time.Time) (string, func(), error) {
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", nil, err
	}
	SweepOrphans(main, base)
	pid := os.Getpid()
	candidates := []string{filepath.Join(base, fmt.Sprintf(".train-ops-%d-%d", pid, now.UnixMilli()))}
	if stable != "" {
		sp := filepath.Join(base, stable)
		if exists(sp) && ownerGone(main, sp) {
			_ = main.WorktreeRemove(sp, 2)
		}
		if !exists(sp) {
			candidates = append([]string{sp}, candidates...)
		}
	}
	var lastErr error
	for _, wt := range candidates {
		lastErr = main.WorktreeAdd(wt, commit, gitx.WorktreeAddOptions{Detach: true, LockReason: fmt.Sprintf("train pid %d", pid)})
		if lastErr == nil {
			return wt, func() {
				_ = main.WorktreeRemove(wt, 2)
				_ = main.WorktreePrune()
			}, nil
		}
	}
	return "", nil, fmt.Errorf("could not create a throwaway worktree for %s: %w", commit, lastErr)
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// WorktreeTree returns the tree hash of the checkout's files as they are,
// untracked ones included (ignored ones not): `git add -A` into a copy of
// its index. A check of a dirty worktree binds its receipts to this tree,
// so they never stand for the committed content.
func WorktreeTree(g *gitx.Git) (string, error) {
	idx, err := g.GitPath("index")
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp("", "train-index-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if src, err := os.Open(idx); err == nil {
		_, err = io.Copy(tmp, src)
		src.Close()
		if err != nil {
			tmp.Close()
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	env := g.Env
	if env == nil {
		env = os.Environ()
	}
	gi := *g
	gi.Env = proc.Setenv(env, "GIT_INDEX_FILE", tmp.Name())
	if _, err := gi.Run("add", "-A"); err != nil {
		return "", err
	}
	return gi.Out("write-tree")
}
