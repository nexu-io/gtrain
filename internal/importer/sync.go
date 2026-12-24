package importer

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

// Sync brings what changed in state.json and reviews/ since the last
// import.synced into the log, then refreshes the projection cache. Write
// commands call it before they run. Importers serialise on
// projections/import.lock, so two of them never append the same pass. It
// returns warnings about records it had to skip.
func Sync(l *ledger.Ledger) ([]string, error) {
	src, err := Scan(l.Dir)
	if err != nil {
		return nil, err
	}
	st, err := l.Project(true)
	if err != nil {
		return nil, err
	}
	var warnings []string
	if !src.Fresh(st.Import) {
		if warnings, err = syncLocked(l); err != nil {
			return warnings, err
		}
		_ = Refresh(l) // include the import on a new ledger
	}
	return warnings, nil
}

func syncLocked(l *ledger.Ledger) ([]string, error) {
	unlock, err := lockImport(l)
	if err != nil {
		return nil, err
	}
	defer unlock()
	src, err := Scan(l.Dir) // again: another importer may have run meanwhile
	if err != nil {
		return nil, err
	}
	st, err := Load(l)
	if err != nil {
		return nil, err
	}
	if src.Fresh(st.Import) {
		return nil, nil
	}
	idx := NewIndex()
	if err := l.Scan(func(ev model.Event) error { idx.Add(ev); return nil }); err != nil {
		return nil, err
	}
	pass, err := Compute(src, st, idx)
	if err != nil {
		return nil, err
	}
	if _, err := rules.CommitAll(l, pass.Events(), nil); err != nil {
		return pass.Warnings, fmt.Errorf("import of legacy state: %w", err)
	}
	return pass.Warnings, nil
}

// lockImport takes projections/import.lock (blocking).
func lockImport(l *ledger.Ledger) (func(), error) {
	if err := os.MkdirAll(l.ProjectionsDir(), 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(l.ProjectionsDir(), "import.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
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
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// Current returns the projection a read-only command sees: the log (through
// the cache) with legacy records that changed since the last import
// folded in memory. It writes nothing and takes no lock.
func Current(l *ledger.Ledger, now time.Time) (*state.State, []string, error) {
	st, err := Load(l)
	if err != nil {
		return nil, nil, err
	}
	src, err := Scan(l.Dir)
	if err != nil {
		return nil, nil, err
	}
	if src.Fresh(st.Import) {
		return st, nil, nil
	}
	pass, err := Compute(src, st, nil)
	if err != nil {
		return nil, nil, err
	}
	for _, ev := range pending(st.Seq, pass.Records, now) {
		if err := st.ApplyLine(ev); err != nil {
			return nil, pass.Warnings, err
		}
	}
	return st, pass.Warnings, nil
}

// Events returns every root event of the log followed by the import that
// is still pending (history the log does not hold yet, changed records and
// the cursor), numbered after the log as Sync would append them. It writes
// nothing and takes no lock.
func Events(l *ledger.Ledger, now time.Time) ([]model.Event, []string, error) {
	events, err := l.Read()
	if err != nil {
		return nil, nil, err
	}
	src, err := Scan(l.Dir)
	if err != nil {
		return nil, nil, err
	}
	st, err := state.Fold(events)
	if err != nil {
		return nil, nil, err
	}
	if src.Fresh(st.Import) {
		return events, nil, nil
	}
	pass, err := Compute(src, st, IndexOf(events))
	if err != nil {
		return nil, nil, err
	}
	return append(events, pending(st.Seq, pass.Events(), now)...), pass.Warnings, nil
}

// pending numbers events that are not in the log yet the way the ledger
// would: seq after last, the current time when they have none, an id.
func pending(last int64, evs []model.Event, now time.Time) []model.Event {
	out := make([]model.Event, len(evs))
	for i, ev := range evs {
		last++
		ev.Seq = last
		if ev.At == "" {
			ev.At = model.FormatTime(now)
		}
		if ev.ID == "" {
			ev.ID = model.NewID()
		}
		out[i] = ev
	}
	return out
}

// Flatten lists root events and their derived events in seq order, each
// without its Derived.
func Flatten(events []model.Event) []model.Event {
	var out []model.Event
	for _, ev := range events {
		ds := ev.Derived
		ev.Derived = nil
		out = append(out, ev)
		out = append(out, ds...)
	}
	return out
}
