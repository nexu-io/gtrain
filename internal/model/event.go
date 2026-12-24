// Package model is the shared vocabulary of train: events and their typed
// payloads, subjects, identities, results, exit codes, receipts, and the
// legacy records that events carry. It imports nothing from train.
//
// stable contract. Change only additively.
package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"
)

// Event is one entry of events.jsonl. A line of the file holds one root event;
// the events the rules derived from it are nested in Derived on the same line,
// so a crash never leaves half a transition. Every event, root or derived, has
// its own consecutive Seq.
type Event struct {
	// ID is globally unique: a UUIDv7 for root events, "<cause>/<rule id>/<n>"
	// for derived ones. Appending a root event whose ID exists is a no-op.
	ID string `json:"id"`
	// Seq is the per-repository total order, assigned under the ledger lock.
	Seq int64 `json:"seq"`
	// At is RFC3339Nano UTC. Rules read time only from here.
	At string `json:"at"`
	// Actor is the identity that caused the event (see Identity), "system"
	// for derived events, or "import:python" for imported history.
	Actor   string  `json:"actor"`
	Type    string  `json:"type"`
	Subject Subject `json:"subject"`
	// Content is the git tree hash the fact binds to, when it binds to one.
	Content string `json:"content,omitempty"`
	// Rules is the rule-set version in effect when the event was written
	// (0 for imported history, which no rule ever saw).
	Rules int `json:"rules"`
	// Cause is the ID of the event this one was derived from (derived only).
	Cause string `json:"cause,omitempty"`
	// Data is the typed payload; see the Payload types in ev_*.go.
	Data    json.RawMessage `json:"data,omitempty"`
	Derived []Event         `json:"derived,omitempty"`
}

// Reserved actors.
const (
	ActorSystem       = "system"        // derived events
	ActorImport       = "import:python" // history imported from state.json / reviews
	ActorUnidentified = "unidentified"  // no --as / TRAIN_AS / GTRAIN_NOTIFY_AS
)

// Payload is implemented by every typed event payload. EventType names the
// event type the payload belongs to; it is defined on the value receiver.
type Payload interface {
	EventType() string
}

// Meta is embedded in every payload. Imported history sets Imported, so the
// payload says on its own that no rule ever evaluated it.
type Meta struct {
	Imported bool `json:"imported,omitempty"`
}

var catalog = map[string]reflect.Type{}

// register adds a payload type to the catalog. Called from init() in ev_*.go.
func register(p Payload) {
	t := p.EventType()
	if t == "" {
		panic("model: empty event type")
	}
	if _, dup := catalog[t]; dup {
		panic("model: duplicate event type " + t)
	}
	rt := reflect.TypeOf(p)
	if rt.Kind() != reflect.Struct {
		panic("model: payload for " + t + " must be registered as a struct value")
	}
	catalog[t] = rt
}

// Types returns every registered event type, sorted.
func Types() []string {
	out := make([]string, 0, len(catalog))
	for t := range catalog {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Known reports whether t is a registered event type.
func Known(t string) bool {
	_, ok := catalog[t]
	return ok
}

// NewPayload returns a pointer to a fresh zero payload for type t.
func NewPayload(t string) (Payload, bool) {
	rt, ok := catalog[t]
	if !ok {
		return nil, false
	}
	return reflect.New(rt).Interface().(Payload), true
}

// New builds an event of the payload's type for subject. ID, Seq, At, Actor
// and Rules are filled in by the caller, the rules layer or the ledger.
func New(subject Subject, p Payload) (Event, error) {
	if !Known(p.EventType()) {
		return Event{}, fmt.Errorf("model: unregistered event type %q", p.EventType())
	}
	data, err := json.Marshal(p)
	if err != nil {
		return Event{}, fmt.Errorf("model: encode %s: %w", p.EventType(), err)
	}
	return Event{Type: p.EventType(), Subject: subject, Data: data}, nil
}

// MustNew is New for payloads that cannot fail to encode (tests, constants).
func MustNew(subject Subject, p Payload) Event {
	ev, err := New(subject, p)
	if err != nil {
		panic(err)
	}
	return ev
}

// SetData replaces the event's payload; the type must match.
func (e *Event) SetData(p Payload) error {
	if e.Type != p.EventType() {
		return fmt.Errorf("model: payload %s does not match event type %s", p.EventType(), e.Type)
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	e.Data = data
	return nil
}

// Decode decodes the payload of ev into T, checking that the types match.
func Decode[T Payload](ev Event) (T, error) {
	var v T
	if ev.Type != v.EventType() {
		return v, fmt.Errorf("model: event %s has type %s, not %s", ev.ID, ev.Type, v.EventType())
	}
	if len(ev.Data) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(ev.Data, &v); err != nil {
		return v, fmt.Errorf("model: decode %s %s: %w", ev.Type, ev.ID, err)
	}
	return v, nil
}

// DecodeAny decodes the payload of ev into a pointer to its registered type.
func DecodeAny(ev Event) (Payload, error) {
	p, ok := NewPayload(ev.Type)
	if !ok {
		return nil, fmt.Errorf("model: unknown event type %q", ev.Type)
	}
	if len(ev.Data) > 0 {
		if err := json.Unmarshal(ev.Data, p); err != nil {
			return nil, fmt.Errorf("model: decode %s %s: %w", ev.Type, ev.ID, err)
		}
	}
	return p, nil
}

// Imported reports whether ev is imported legacy history.
func (e Event) Imported() bool { return e.Actor == ActorImport }

// Validate checks the envelope of an event about to be written.
func (e Event) Validate() error {
	var errs []error
	if e.ID == "" {
		errs = append(errs, errors.New("missing id"))
	}
	if !Known(e.Type) {
		errs = append(errs, fmt.Errorf("unknown type %q", e.Type))
	}
	if e.Actor == "" {
		errs = append(errs, errors.New("missing actor"))
	}
	if e.Seq <= 0 {
		errs = append(errs, errors.New("missing seq"))
	}
	if _, err := time.Parse(time.RFC3339Nano, e.At); err != nil {
		errs = append(errs, fmt.Errorf("bad at %q", e.At))
	}
	if err := e.Subject.Validate(); err != nil {
		errs = append(errs, err)
	}
	if e.Content != "" && !IsHash(e.Content) {
		errs = append(errs, fmt.Errorf("content %q is not a git hash", e.Content))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("event %s (%s): %w", e.ID, e.Type, err)
	}
	return nil
}

// FormatTime renders t the way events store it: RFC3339Nano in UTC.
func FormatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// PyTime renders an event time the way the legacy writer stores timestamps
// in state.json ("2006-01-02T15:04:05Z", second precision). Folds use it for
// every legacy *_at field. Unparseable input is returned unchanged.
func PyTime(at string) string {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return at
	}
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

// IsHash reports whether s looks like a git object name (7–64 lowercase hex).
func IsHash(s string) bool {
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
