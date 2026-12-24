package importer

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// Source is what the legacy writer left in the state directory, as cheap
// file metadata. Contents are read only when the metadata changed.
type Source struct {
	Dir         string
	StateExists bool
	StateSize   int64
	StateMTime  time.Time
	Reviews     []ReviewFile // sorted by name
	ReviewsHash string
}

// ReviewFile is one file in reviews/.
type ReviewFile struct {
	Name  string
	Size  int64
	MTime time.Time
}

func (s *Source) statePath() string  { return filepath.Join(s.Dir, "state.json") }
func (s *Source) reviewsDir() string { return filepath.Join(s.Dir, "reviews") }

// Scan reads the metadata of state.json and reviews/ in dir. A missing
// file or directory is not an error.
func Scan(dir string) (*Source, error) {
	s := &Source{Dir: dir}
	fi, err := os.Stat(s.statePath())
	switch {
	case err == nil:
		s.StateExists, s.StateSize, s.StateMTime = true, fi.Size(), fi.ModTime()
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	entries, err := os.ReadDir(s.reviewsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	h := sha256.New()
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed while listing
		}
		if err != nil {
			return nil, err
		}
		f := ReviewFile{Name: e.Name(), Size: info.Size(), MTime: info.ModTime()}
		s.Reviews = append(s.Reviews, f)
		var n [16]byte
		binary.BigEndian.PutUint64(n[:8], uint64(f.Size))
		binary.BigEndian.PutUint64(n[8:], uint64(f.MTime.UnixNano()))
		h.Write([]byte(f.Name))
		h.Write([]byte{0})
		h.Write(n[:])
	}
	sort.Slice(s.Reviews, func(i, j int) bool { return s.Reviews[i].Name < s.Reviews[j].Name })
	if len(s.Reviews) > 0 {
		s.ReviewsHash = hex.EncodeToString(h.Sum(nil))
	}
	return s, nil
}

// Empty reports whether there is nothing legacy to import.
func (s *Source) Empty() bool { return !s.StateExists && len(s.Reviews) == 0 }

// Fresh reports whether the cursor already covers this source: nothing to
// import.
func (s *Source) Fresh(c *state.ImportCursor) bool {
	if c == nil {
		return s.Empty()
	}
	return s.StateSize == c.StateSize && mtime(s.StateMTime, s.StateExists) == c.StateMTime &&
		len(s.Reviews) == c.Reviews && s.ReviewsHash == c.ReviewsHash
}

func mtime(t time.Time, exists bool) string {
	if !exists {
		return ""
	}
	return model.FormatTime(t)
}

// readState returns the bytes of state.json and their hash.
func (s *Source) readState() ([]byte, string, error) {
	if !s.StateExists {
		return nil, "", nil
	}
	b, err := os.ReadFile(s.statePath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:]), nil
}

// historyID is the deterministic id of an imported fact: a UUIDv7 whose
// 48-bit timestamp is the fact's own time and whose remaining bits come from
// a hash of key. The same fact always gets the same id, so the ledger turns a
// second import into a no-op, and ids still sort by time.
func historyID(at time.Time, key string) string {
	sum := sha256.Sum256([]byte(key))
	var b [16]byte
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(at.UnixMilli()))
	copy(b[0:6], ms[2:8])
	copy(b[6:], sum[:10])
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 9562 variant
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}
