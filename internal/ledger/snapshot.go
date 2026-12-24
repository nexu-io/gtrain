// Readers and writers share one replaceable checkpoint of the append-only
// log. IDs index root line offsets (-1 for derived events), so replaying an
// old operation returns its original event without retaining every payload.
package ledger

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

const checkpointInterval = 1 << 20 // amortize snapshot serialization over log growth

type checkpointFile struct {
	CRC        uint32          `json:"crc32"`
	Projection json.RawMessage `json:"projection"`
}

type snapshot struct {
	Version int                        `json:"version"`
	Fold    string                     `json:"fold"`
	Device  uint64                     `json:"device"`
	Inode   uint64                     `json:"inode"`
	Offset  int64                      `json:"offset"`
	LastOff int64                      `json:"last_off"`
	LastID  string                     `json:"last_id"`
	IDs     map[string]int64           `json:"ids"`
	State   *state.State               `json:"state"`
	Trains  map[string]json.RawMessage `json:"raw_trains,omitempty"`
	Units   map[string]json.RawMessage `json:"raw_units,omitempty"`
}

func emptySnapshot() *snapshot {
	return &snapshot{State: state.New(), IDs: make(map[string]int64)}
}

func (l *Ledger) SnapshotPath() string { return filepath.Join(l.ProjectionsDir(), "state.json") }

var foldKey = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s|%d|%d", exe, fi.Size(), fi.ModTime().UnixNano())
})

func (l *Ledger) readSnapshot() *snapshot {
	b, err := os.ReadFile(l.SnapshotPath())
	if err != nil {
		return nil
	}
	// A torn or damaged cache can still be valid JSON (for instance, a
	// changed offset). Verify it before using it to decide a write.
	var file checkpointFile
	if json.Unmarshal(b, &file) != nil || len(file.Projection) == 0 || crc32.ChecksumIEEE(file.Projection) != file.CRC {
		return nil
	}
	s := emptySnapshot() // maps omitted by the JSON projection start empty
	if json.Unmarshal(file.Projection, s) != nil || s.Version != 2 || s.Fold != foldKey() || s.Fold == "" ||
		s.State == nil || s.IDs == nil || int64(len(s.IDs)) != s.State.Seq ||
		s.LastOff < 0 || s.LastOff >= s.Offset || s.LastID == "" {
		return nil
	}
	if offset, ok := s.IDs[s.LastID]; !ok || offset != s.LastOff {
		return nil
	}
	for name, raw := range s.Trains {
		if t := s.State.Trains[name]; t != nil {
			t.Raw = raw
		}
	}
	for name, raw := range s.Units {
		if u := s.State.Units[name]; u != nil {
			u.Raw = raw
		}
	}
	return s
}

// matches checks both the file identity and the last checkpointed root.
// A replaced file, truncated log, or different binary starts a fresh fold.
func (s *snapshot) matches(f *os.File, fi os.FileInfo) bool {
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || uint64(stat.Dev) != s.Device || uint64(stat.Ino) != s.Inode || fi.Size() < s.Offset {
		return false
	}
	var head struct{ ID string }
	r := io.NewSectionReader(f, s.LastOff, s.Offset-s.LastOff)
	var end [1]byte
	if _, err := f.ReadAt(end[:], s.Offset-1); err != nil || end[0] != '\n' {
		return false
	}
	dec := json.NewDecoder(r)
	return dec.Decode(&head) == nil && head.ID == s.LastID && dec.Decode(&struct{}{}) == io.EOF
}

// catchUp validates the checkpoint against this file before folding the tail.
// The returned offset marks the last complete line, even after blank lines.
func catchUp(f *os.File, s *snapshot, fi os.FileInfo, end int64) (*snapshot, int64, error) {
	if s == nil || s.Offset > end || !s.matches(f, fi) {
		s = emptySnapshot()
	}
	base := s.Offset
	r := io.NewSectionReader(f, base, end-base)
	n, err := scan(r, base, func(start int64, ev model.Event) error {
		s.IDs[ev.ID] = start
		for _, d := range ev.Derived {
			s.IDs[d.ID] = -1
		}
		s.LastOff, s.LastID = start, ev.ID
		return s.State.ApplyLine(ev)
	})
	if err != nil {
		return nil, 0, err
	}
	s.Offset = base + n
	if stat, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.Device, s.Inode = uint64(stat.Dev), uint64(stat.Ino)
	}
	return s, base, nil
}

func (s *snapshot) save(l *Ledger) error {
	if s.Offset == 0 || s.LastID == "" || foldKey() == "" {
		return nil
	}
	s.Version, s.Fold = 2, foldKey()
	s.Trains, s.Units = nil, nil
	for name, t := range s.State.Trains {
		if t.Raw != nil {
			if s.Trains == nil {
				s.Trains = make(map[string]json.RawMessage)
			}
			s.Trains[name] = t.Raw
		}
	}
	for name, u := range s.State.Units {
		if u.Raw != nil {
			if s.Units == nil {
				s.Units = make(map[string]json.RawMessage)
			}
			s.Units[name] = u.Raw
		}
	}
	dir := l.ProjectionsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	body, err := json.Marshal(s)
	if err == nil {
		err = json.NewEncoder(f).Encode(checkpointFile{CRC: crc32.ChecksumIEEE(body), Projection: body})
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), l.SnapshotPath())
}

// committedPrefix excludes a crash-truncated last line. Writers can replace
// those bytes on retry, so only the bytes through the last newline stay
// immutable after the lock is released.
func (l *Ledger) committedPrefix(f *os.File) (os.FileInfo, int64, error) {
	unlock, err := l.lock()
	if err != nil {
		return nil, 0, err
	}
	defer unlock()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	var tail [4096]byte
	for end := fi.Size(); end > 0; {
		n := min(end, int64(len(tail)))
		start := end - n
		if _, err := f.ReadAt(tail[:n], start); err != nil {
			return nil, 0, err
		}
		if i := bytes.LastIndexByte(tail[:n], '\n'); i >= 0 {
			return fi, start + int64(i) + 1, nil
		}
		end = start
	}
	return fi, 0, nil
}

// Project folds the log from its checkpoint. Write commands can refresh the
// disposable cache; readers never create files or acquire the write lock.
func (l *Ledger) Project(refresh bool) (*state.State, error) {
	f, err := os.Open(l.EventsPath())
	if errors.Is(err, os.ErrNotExist) {
		return state.New(), nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// A writer may still roll back bytes visible to lock-free readers. Only
	// publish a fold of the prefix that was committed under the writer lock.
	// The append-only prefix stays valid after unlocking; folding and cache
	// serialization never need to hold this lock.
	var fi os.FileInfo
	var end int64
	if refresh {
		fi, end, err = l.committedPrefix(f)
	} else {
		fi, err = f.Stat()
		if err == nil {
			end = fi.Size()
		}
	}
	if err != nil {
		return nil, err
	}
	s, base, err := catchUp(f, l.readSnapshot(), fi, end)
	if err != nil {
		return nil, err
	}
	if refresh && (base == 0 || s.Offset-base >= checkpointInterval) {
		_ = s.save(l) // the log is authoritative
	}
	return s.State, nil
}

func rootAt(r io.Reader, id string) (model.Event, error) {
	var ev model.Event
	line, err := bufio.NewReader(r).ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(line, &ev)
	}
	if err == nil && ev.ID != id {
		err = fmt.Errorf("ledger: expected event %s, found %s", id, ev.ID)
	}
	return ev, err
}
