// Package ledger is the append-only event log and the receipt store.
//
// Layout of the state directory (<git common dir>/train, or TRAIN_STATE_DIR):
//
//	events.jsonl   one root event per line, derived events nested in "derived"
//	events.lock    flock target serialising writers
//	receipts/      write-once evidence, see receipts.go
//	projections/   rebuildable caches
//	logs/go/       subprocess output written by the Go version
//
// Legacy state.json, reviews/ and logs/ live in the same
// directory; this package never writes them.
package ledger

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// EnvStateDir overrides the state directory.
const EnvStateDir = "TRAIN_STATE_DIR"

// maxDerived bounds one transition's derivation cascade; a rule set that
// keeps deriving is a bug, not a log entry.
const maxDerived = 1000

// Derive returns the events a rule set derives from cause, given the
// projection with cause already applied. The ledger assigns their seq and
// time, defaults Cause to cause.ID and Actor to "system", applies them, and
// derives again from each (breadth first). Derived IDs are the rule layer's
// job (model.DerivedID). nil means no derivation.
type Derive func(cause model.Event, st *state.State) ([]model.Event, error)

// Ledger is one repository's state directory.
type Ledger struct {
	Dir string
	// Now is the clock for event times; nil means time.Now.
	Now func() time.Time

	write func(f *os.File, b []byte) (int, error) // test seam for failed writes
}

// Open returns the ledger in dir without creating anything: read-only
// commands must write nothing. Writers create the directory lazily.
func Open(dir string) (*Ledger, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &Ledger{Dir: abs}, nil
}

// StateDir resolves the state directory of the repository containing repo:
// $TRAIN_STATE_DIR when set (relative to the working directory), otherwise
// <git common dir>/train.
func StateDir(repo string, env []string) (string, error) {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := cut(env[i]); ok && k == EnvStateDir && v != "" {
			return filepath.Abs(v)
		}
	}
	common, err := gitx.New(repo, env).CommonDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(common, "train"), nil
}

func cut(kv string) (string, string, bool) {
	for i := 0; i < len(kv); i++ {
		if kv[i] == '=' {
			return kv[:i], kv[i+1:], true
		}
	}
	return "", "", false
}

func (l *Ledger) EventsPath() string     { return filepath.Join(l.Dir, "events.jsonl") }
func (l *Ledger) LockPath() string       { return filepath.Join(l.Dir, "events.lock") }
func (l *Ledger) ProjectionsDir() string { return filepath.Join(l.Dir, "projections") }

// LogsDir is where Go writes subprocess output (logs/go). The caller
// creates it when it writes a log.
func (l *Ledger) LogsDir() string { return filepath.Join(l.Dir, "logs", "go") }

// Receipts returns the receipt store of this state directory.
func (l *Ledger) Receipts() *Receipts { return &Receipts{Dir: filepath.Join(l.Dir, "receipts")} }

func (l *Ledger) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// --- reading (lock-free) ---------------------------------------------------

// Scan calls fn for each complete root event line in log order. A trailing
// line without a newline is a write in progress (or a crashed one) and is
// ignored. It takes no lock and writes nothing.
func (l *Ledger) Scan(fn func(model.Event) error) error {
	f, err := os.Open(l.EventsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = scan(f, 0, func(_ int64, ev model.Event) error { return fn(ev) })
	return err
}

// scan reads complete lines and returns the byte length they cover.
func scan(r io.Reader, base int64, fn func(int64, model.Event) error) (int64, error) {
	br := bufio.NewReaderSize(r, 1<<16)
	var off int64
	for {
		line, err := br.ReadBytes('\n')
		if err == io.EOF {
			return off, nil // drop a partial tail
		}
		if err != nil {
			return off, err
		}
		off += int64(len(line))
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var ev model.Event
		if err := json.Unmarshal(line, &ev); err != nil {
			return off, fmt.Errorf("events.jsonl at byte %d: %w", base+off-int64(len(line)), err)
		}
		if err := fn(base+off-int64(len(line)), ev); err != nil {
			return off, err
		}
	}
}

// Read returns every complete root event.
func (l *Ledger) Read() ([]model.Event, error) {
	var out []model.Event
	err := l.Scan(func(ev model.Event) error { out = append(out, ev); return nil })
	return out, err
}

// State folds the log into a fresh projection.
func (l *Ledger) State() (*state.State, error) {
	st := state.New()
	err := l.Scan(st.ApplyLine)
	return st, err
}

// --- writing ----------------------------------------------------------------

// Commit is the result of a write.
type Commit struct {
	// Events are the root events of the call in order, with Derived filled.
	// A duplicate root (its id is already in the log) is returned as logged.
	Events []model.Event
	// Written reports whether any line was appended.
	Written bool
	// State is the projection after the write.
	State *state.State
}

// Append writes one root event and its derived events as one line.
func (l *Ledger) Append(ev model.Event, derive Derive) (*Commit, error) {
	return l.write1(func(*state.State) ([]model.Event, error) { return []model.Event{ev}, nil }, derive)
}

// AppendAll writes several root events, one line each, atomically: either
// every line is written or none is. Used for bulk import.
func (l *Ledger) AppendAll(evs []model.Event, derive Derive) (*Commit, error) {
	return l.write1(func(*state.State) ([]model.Event, error) { return evs, nil }, derive)
}

// Update is a read-modify-write under the lock: fn sees the current
// projection (and must not modify it) and returns the event to append, or
// nil to write nothing. Keep fn quick; it runs while writers wait.
func (l *Ledger) Update(fn func(*state.State) (*model.Event, error), derive Derive) (*Commit, error) {
	return l.write1(func(st *state.State) ([]model.Event, error) {
		ev, err := fn(st)
		if err != nil || ev == nil {
			return nil, err
		}
		return []model.Event{*ev}, nil
	}, derive)
}

func (l *Ledger) write1(fn func(*state.State) ([]model.Event, error), derive Derive) (*Commit, error) {
	if err := os.MkdirAll(l.Dir, 0o755); err != nil {
		return nil, err
	}
	// Decode the large, immutable checkpoint outside the writer lock. Publish
	// its replacement only after releasing the lock and committing the log.
	snap := l.readSnapshot()
	var publish *snapshot
	defer func() {
		if publish != nil {
			_ = publish.save(l)
		}
	}()
	unlock, err := l.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	f, err := os.OpenFile(l.EventsPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	snap, base, err := catchUp(f, snap, info, info.Size())
	if err != nil {
		return nil, err
	}
	st, size := snap.State, snap.Offset
	// A partial tail is a crashed write: we hold the lock, so drop it.
	if info.Size() != size {
		if err := f.Truncate(size); err != nil {
			return nil, err
		}
	}

	roots, err := fn(st)
	if err != nil {
		return nil, err
	}
	c := &Commit{State: st}
	var buf bytes.Buffer
	seq, at := st.Seq, model.FormatTime(l.now())
	for _, ev := range roots {
		if offset, ok := snap.IDs[ev.ID]; ev.ID != "" && ok {
			if offset < 0 {
				return nil, fmt.Errorf("ledger: id %s is already a derived event", ev.ID)
			}
			var src io.Reader = io.NewSectionReader(f, offset, size-offset)
			if offset >= size {
				src = bytes.NewReader(buf.Bytes()[offset-size:])
			}
			old, err := rootAt(src, ev.ID)
			if err != nil {
				return nil, err
			}
			c.Events = append(c.Events, old)
			continue
		}
		if len(ev.Derived) > 0 {
			return nil, fmt.Errorf("ledger: %s: callers do not set derived events", ev.Type)
		}
		if ev.ID == "" {
			ev.ID = model.NewID()
		}
		seq++
		ev.Seq = seq
		if ev.At == "" {
			ev.At = at
		}
		if err := ev.Validate(); err != nil {
			return nil, err
		}
		if err := st.Apply(ev); err != nil {
			return nil, err
		}
		snap.LastOff, snap.LastID = size+int64(buf.Len()), ev.ID
		snap.IDs[ev.ID] = snap.LastOff
		if derive != nil {
			ev.Derived, seq, err = cascade(ev, st, derive, seq, snap.IDs)
			if err != nil {
				return nil, err
			}
		}
		line, err := json.Marshal(ev)
		if err != nil {
			return nil, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
		c.Events = append(c.Events, ev)
	}
	if buf.Len() == 0 {
		return c, nil
	}
	if err := l.appendBytes(f, size, buf.Bytes()); err != nil {
		return nil, err
	}
	c.Written = true
	snap.Offset = size + int64(buf.Len())
	if snap.Offset-base >= checkpointInterval {
		publish = snap
	}
	return c, nil
}

func cascade(root model.Event, st *state.State, derive Derive, seq int64, ids map[string]int64) ([]model.Event, int64, error) {
	var out []model.Event
	queue := []model.Event{root}
	for len(queue) > 0 {
		cause := queue[0]
		queue = queue[1:]
		ds, err := derive(cause, st)
		if err != nil {
			return nil, seq, fmt.Errorf("derive from %s %s: %w", cause.Type, cause.ID, err)
		}
		for _, d := range ds {
			if len(out) == maxDerived {
				return nil, seq, fmt.Errorf("derive from %s: more than %d derived events", root.ID, maxDerived)
			}
			if _, exists := ids[d.ID]; d.ID == "" || exists {
				return nil, seq, fmt.Errorf("derived %s: missing or duplicate id %q", d.Type, d.ID)
			}
			if len(d.Derived) > 0 {
				return nil, seq, fmt.Errorf("derived %s: nested derived events", d.ID)
			}
			if d.Cause == "" {
				d.Cause = cause.ID
			}
			if d.Actor == "" {
				d.Actor = model.ActorSystem
			}
			if d.At == "" {
				d.At = root.At
			}
			if d.Rules == 0 {
				d.Rules = root.Rules
			}
			seq++
			d.Seq = seq
			if err := d.Validate(); err != nil {
				return nil, seq, err
			}
			if err := st.Apply(d); err != nil {
				return nil, seq, err
			}
			ids[d.ID] = -1
			out = append(out, d)
			queue = append(queue, d)
		}
	}
	return out, seq, nil
}

// appendBytes writes b at the end of the log and syncs it; on any failure
// the file is truncated back to size so no partial line survives.
func (l *Ledger) appendBytes(f *os.File, size int64, b []byte) error {
	created := size == 0
	if _, err := f.Seek(size, io.SeekStart); err != nil {
		return err
	}
	write := l.write
	if write == nil {
		write = (*os.File).Write
	}
	_, err := write(f, b)
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		if terr := f.Truncate(size); terr != nil {
			return fmt.Errorf("ledger: write failed (%v) and truncate failed: %w", err, terr)
		}
		return fmt.Errorf("ledger: write events.jsonl: %w", err)
	}
	if created {
		syncDir(l.Dir)
	}
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// lock takes the writer lock (blocking).
func (l *Ledger) lock() (func(), error) {
	f, err := os.OpenFile(l.LockPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("ledger: lock %s: %w", l.LockPath(), err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
