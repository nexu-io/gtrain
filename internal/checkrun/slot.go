package checkrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/policy"
)

// slotPoll is how often a waiting step looks for a free slot (plus up to
// half as much again, so two that collide do not collide every time).
const slotPoll = 500 * time.Millisecond

// defaultSlotDir is where every gtrain process of this user keeps the slot
// lock files, so the cap holds across repositories and worktrees. It is
// under the account's home directory, not $HOME or a cache variable: two
// processes started with different environments still share it. Empty when
// the account cannot be looked up; holdSlot then fails.
func defaultSlotDir() string {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		return ""
	}
	return filepath.Join(u.HomeDir, ".cache", "gtrain", "slots")
}

func slotPath(dir, name string, i int) string {
	return filepath.Join(dir, fmt.Sprintf("%s.%d.lock", name, i))
}

// holdSlot takes one of the slot's Max lock files (an exclusive flock on
// <dir>/<name>.<i>.lock) and returns it, waiting while all are held.
// waiting is called once before the first wait. dropSlot gives it back.
//
// The step's command must run under the file (proc.Cmd.Hold): the lock
// belongs to the open file, so it lasts until dropSlot or, when gtrain is
// killed, until the command it started has ended too. Nothing is left
// taken by processes that no longer exist.
//
// Steps that give one slot name different maxima never run together: the
// holder writes its max into the lock file and a step with another max
// waits for it, so the smaller cap holds while a policy change is under way.
func holdSlot(ctx context.Context, dir string, s *policy.Slot, waiting func()) (*os.File, error) {
	if dir == "" {
		return nil, errors.New("no slot directory: this account's home directory is unknown")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	told := false
	for {
		if f, err := trySlot(dir, s); f != nil || err != nil {
			return f, err
		}
		if !told {
			waiting()
			told = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(slotPoll + rand.N(slotPoll/2)):
		}
	}
}

// HoldSlot is holdSlot for a caller outside Execute that runs a step itself
// (bisect), so its runs count against the same cap; dir "" is the directory
// every check uses. The command runs under the file (proc.Cmd.Hold) and
// DropSlot gives it back.
func HoldSlot(ctx context.Context, dir string, s *policy.Slot, waiting func()) (*os.File, error) {
	if dir == "" {
		dir = defaultSlotDir()
	}
	return holdSlot(ctx, dir, s, waiting)
}

// DropSlot gives back a slot HoldSlot took.
func DropSlot(f *os.File) { dropSlot(f) }

// acquireSlot is holdSlot for a caller that runs nothing under the slot:
// it returns the release alone.
func acquireSlot(ctx context.Context, dir string, s *policy.Slot, waiting func()) (func(), error) {
	f, err := holdSlot(ctx, dir, s, waiting)
	if err != nil {
		return nil, err
	}
	return func() { dropSlot(f) }, nil
}

func dropSlot(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// lockNow takes the exclusive lock on f; false when another holds it.
func lockNow(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// trySlot returns a held lock file of the slot, or nil while it is full.
func trySlot(dir string, s *policy.Slot) (*os.File, error) {
	var mine *os.File
	at := 0
	for i := 0; i < s.Max && mine == nil; i++ {
		f, err := os.OpenFile(slotPath(dir, s.Name, i), os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		got, err := lockNow(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if got {
			mine, at = f, i
		} else {
			_ = f.Close()
		}
	}
	if mine == nil {
		return nil, nil
	}
	max := strconv.Itoa(s.Max)
	err := mine.Truncate(0)
	if err == nil {
		_, err = mine.WriteAt([]byte(max), 0)
	}
	var other bool
	if err == nil {
		other, err = otherMaxHeld(dir, s.Name, max, at)
	}
	if err != nil || other {
		dropSlot(mine)
		return nil, err
	}
	return mine, nil
}

// otherMaxHeld reports whether a lock file of the slot other than the one
// at index mine is held by a step that declared another max. A lock file it
// cannot examine is an error: the cap cannot be vouched for.
func otherMaxHeld(dir, name, max string, mine int) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		// Names are compared as a case-insensitive disk does: there
		// "RACE.0.lock" is the file slot "race" locks.
		n := e.Name()
		if len(n) <= len(name) || !strings.EqualFold(n[:len(name)+1], name+".") {
			continue
		}
		idx, ok := strings.CutSuffix(strings.ToLower(n[len(name)+1:]), ".lock")
		i, err := strconv.Atoi(idx)
		if !ok || err != nil {
			continue // another slot whose name starts with this one
		}
		if i == mine {
			continue
		}
		held, err := heldWithOtherMax(filepath.Join(dir, n), max)
		if err != nil || held {
			return held, err
		}
	}
	return false, nil
}

func heldWithOtherMax(path, max string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	wrote, err := io.ReadAll(f)
	if err != nil {
		return false, err
	}
	if w := strings.TrimSpace(string(wrote)); w == "" || w == max {
		return false, nil
	}
	free, err := lockNow(f)
	if free {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}
	return !free && err == nil, err
}
