package admission

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/state"
)

// UnitHead returns the commit a unit's evidence is about, and its worktree
// when that is where the head was read. An open unit's head is its
// worktree HEAD; a boarded or landed one's is its archived head
// (refs/train/units/<unit>, else the source head of its train entry).
func UnitHead(g *gitx.Git, st *state.State, u *state.Unit) (head, worktree string, err error) {
	fromWorktree := func() (string, bool) {
		if u.Worktree == "" || u.WorktreeRemoved || !isDir(u.Worktree) {
			return "", false
		}
		h, err := g.In(u.Worktree).RevParse("HEAD")
		return h, err == nil
	}
	archived := func() (string, bool) {
		if h, err := g.RevParse("refs/train/units/" + u.Name); err == nil {
			return h, true
		}
		names := st.TrainNames()
		if u.BoardedTrain != "" {
			names = append([]string{u.BoardedTrain}, names...)
		}
		for _, name := range names {
			t := st.Train(name)
			if t == nil {
				continue
			}
			for _, e := range t.Units {
				if e.Name == u.Name && e.SourceHead != "" && g.Verify(e.SourceHead) {
					return e.SourceHead, true
				}
			}
		}
		return "", false
	}
	if u.Status == state.UnitBoarded || u.Status == state.UnitLanded {
		if h, ok := archived(); ok {
			return h, "", nil
		}
		if h, ok := fromWorktree(); ok {
			return h, u.Worktree, nil
		}
	} else {
		if h, ok := fromWorktree(); ok {
			return h, u.Worktree, nil
		}
		if h, ok := archived(); ok {
			return h, "", nil
		}
	}
	return "", "", fmt.Errorf("unit '%s' has no worktree and no archived head", u.Name)
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// planDir returns a directory whose files are exactly head: the unit
// worktree when it is clean at head, else an export of head.
func planDir(g *gitx.Git, worktree, head string) (string, func(), error) {
	if worktree != "" {
		wg := g.In(worktree)
		if h, err := wg.RevParse("HEAD"); err == nil && h == head {
			if dirty, err := wg.Dirty(); err == nil && !dirty {
				return worktree, func() {}, nil
			}
		}
	}
	sn, err := export(g, head)
	if err != nil {
		return "", nil, err
	}
	return sn.dir, sn.remove, nil
}

// exportTimeout bounds writing out one commit.
const exportTimeout = 10 * time.Minute

// snapshot is a commit written out to a temporary directory with a private
// index.
type snapshot struct {
	tmp, dir, index string
}

func (s *snapshot) remove() { os.RemoveAll(s.tmp) }

// export writes the files of commit into a new temporary directory through
// a private index (read-tree, checkout-index). It reads the object store
// only: no worktree is registered and the repository's index, refs and
// worktree list are left as they are, so read-only commands may use it.
func export(g *gitx.Git, commit string) (*snapshot, error) {
	tmp, err := os.MkdirTemp("", "train-judge-")
	if err != nil {
		return nil, err
	}
	if r, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = r
	}
	s := &snapshot{tmp: tmp, dir: filepath.Join(tmp, "checkout"), index: filepath.Join(tmp, "index")}
	if err := os.Mkdir(s.dir, 0o755); err != nil {
		s.remove()
		return nil, err
	}
	ig := s.git(g)
	if _, err := ig.Run("read-tree", commit); err != nil {
		s.remove()
		return nil, fmt.Errorf("export of %s: %w", short(commit), err)
	}
	if _, err := ig.Run("--work-tree="+s.dir, "checkout-index", "-a", "-f", "-u"); err != nil {
		s.remove()
		return nil, fmt.Errorf("export of %s: %w", short(commit), err)
	}
	return s, nil
}

// git runs in the main repository against the snapshot's private index.
func (s *snapshot) git(g *gitx.Git) *gitx.Git {
	c := g.WithTimeout(exportTimeout)
	env := c.Env
	if env == nil {
		env = os.Environ()
	}
	c.Env = proc.Setenv(append([]string(nil), env...), "GIT_INDEX_FILE", s.index)
	return c
}

// tree is the tree of the snapshot's files as they are now. It writes the
// blobs to the object store (admission only, never a read-only command).
func (s *snapshot) tree(g *gitx.Git) (string, error) {
	ig := s.git(g)
	if _, err := ig.Run("--work-tree="+s.dir, "add", "-A"); err != nil {
		return "", err
	}
	return ig.Out("write-tree")
}

// PolicyAt parses .train/policy as committed at rev (defaults when the
// commit has none).
func PolicyAt(g *gitx.Git, rev string) (*policy.Policy, error) {
	source := fmt.Sprintf("%s at %s", policy.Path, short(rev))
	return policy.LoadFrom(func(rel string) ([]byte, error) {
		out, err := g.Out("ls-tree", "--name-only", rev, "--", rel)
		if err != nil {
			return nil, err
		}
		if out == "" {
			return nil, os.ErrNotExist
		}
		s, err := g.Show(rev, rel)
		return []byte(s), err
	}, source, false)
}

// HarnessHash hashes the blobs at rev whose paths match the harness globs
// (sorted path, mode and blob id) and returns the matched paths. No
// harness: "".
func HarnessHash(g *gitx.Git, rev string, harness []string) (string, []string, error) {
	if len(harness) == 0 {
		return "", nil, nil
	}
	entries, err := blobEntries(g, rev, harness)
	if err != nil {
		return "", nil, err
	}
	paths := make([]string, 0, len(entries))
	for p := range entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		h.Write([]byte(p + "\x00" + entries[p].mode + " " + entries[p].blob + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil)), paths, nil
}

type treeEntry struct{ mode, blob string }

// blobEntries lists the blobs at rev whose paths match the globs.
func blobEntries(g *gitx.Git, rev string, globs []string) (map[string]treeEntry, error) {
	out, err := g.Run("ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	entries := map[string]treeEntry{}
	for _, rec := range strings.Split(out, "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 || f[1] != "blob" || !policy.MatchAny(globs, path) {
			continue
		}
		entries[path] = treeEntry{mode: f[0], blob: f[2]}
	}
	return entries, nil
}

func short(h string) string {
	if len(h) > 7 {
		return h[:7]
	}
	return h
}
