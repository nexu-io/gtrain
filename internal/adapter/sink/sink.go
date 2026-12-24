// Package sink forwards committed events outside the ledger: a local file
// and gtrain-notify (notify-only). Sinks are best-effort and never block or
// fail a command.
//
// Interface, Multi, Nop and Fake: stable contract.

package sink

import (
	"errors"
	"sync"

	"github.com/nexu-io/gtrain/internal/model"
)

// Sink receives root events (with Derived) after they are committed.
type Sink interface {
	Emit(evs []model.Event) error
}

// Multi emits to every sink and joins their errors.
type Multi []Sink

func (m Multi) Emit(evs []model.Event) error {
	var errs []error
	for _, s := range m {
		if err := s.Emit(evs); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Nop discards events.
type Nop struct{}

func (Nop) Emit([]model.Event) error { return nil }

// Fake records events.
type Fake struct {
	mu     sync.Mutex
	Events []model.Event
	Err    error
}

func (f *Fake) Emit(evs []model.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Events = append(f.Events, evs...)
	return f.Err
}
