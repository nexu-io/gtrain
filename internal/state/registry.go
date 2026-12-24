package state

import (
	"fmt"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
)

// ApplyFunc folds one event into the projection. It must be deterministic
// and read time only from the event. An error means the event cannot apply
// (the ledger then refuses to write it).
type ApplyFunc func(s *State, ev model.Event) error

var folds = map[string]ApplyFunc{}

// Register installs the fold of an event type. Each fold_<domain>.go
// registers its types in init(). Registering an unknown type or the same
// type twice panics.
func Register(typ string, fn ApplyFunc) {
	if !model.Known(typ) {
		panic("state: fold for unknown event type " + typ)
	}
	if _, dup := folds[typ]; dup {
		panic("state: duplicate fold for " + typ)
	}
	folds[typ] = fn
}

// Registered reports whether typ has a fold.
func Registered(typ string) bool {
	_, ok := folds[typ]
	return ok
}

// Apply folds one event (not its Derived). Imported history (actor
// import:python) only advances Seq unless it is an import.* event: the
// projection of a legacy-managed object is its latest import.record. Event
// types this binary does not know are skipped, so an older binary can read
// a newer log.
func (s *State) Apply(ev model.Event) error {
	if ev.Seq > s.Seq {
		s.Seq = ev.Seq
	}
	if ev.Imported() && !strings.HasPrefix(ev.Type, "import.") {
		return nil
	}
	fn, ok := folds[ev.Type]
	if !ok {
		return nil
	}
	if err := fn(s, ev); err != nil {
		return fmt.Errorf("fold %s %s: %w", ev.Type, ev.ID, err)
	}
	return nil
}

// ApplyLine folds a root event and then its derived events in order.
func (s *State) ApplyLine(ev model.Event) error {
	if err := s.Apply(ev); err != nil {
		return err
	}
	for _, d := range ev.Derived {
		if err := s.Apply(d); err != nil {
			return err
		}
	}
	return nil
}

// Fold rebuilds the projection from root events (each with its Derived).
func Fold(events []model.Event) (*State, error) {
	s := New()
	for _, ev := range events {
		if err := s.ApplyLine(ev); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// --- helpers shared by the fold files ---------------------------------

func (s *State) trainOf(ev model.Event) (*Train, error) {
	switch ev.Subject.Kind {
	case model.KindTrain, model.KindContract:
	default:
		return nil, fmt.Errorf("subject %s is not a train", ev.Subject)
	}
	return s.mustTrain(ev.Subject.Name)
}

func (s *State) mustTrain(name string) (*Train, error) {
	t := s.Train(name)
	if t == nil {
		return nil, fmt.Errorf("no train %q", name)
	}
	return t, nil
}

func (s *State) unitOf(ev model.Event) (*Unit, error) {
	if ev.Subject.Kind != model.KindUnit {
		return nil, fmt.Errorf("subject %s is not a unit", ev.Subject)
	}
	u := s.Units[ev.Subject.Name]
	if u == nil {
		return nil, fmt.Errorf("no unit %q", ev.Subject.Name)
	}
	return u, nil
}

// goTrain / goUnit mark a record as changed by Go: owner go, no raw record.
func goTrain(t *Train) { t.Owner, t.Raw = OwnerGo, nil }
func goUnit(u *Unit)   { u.Owner, u.Raw = OwnerGo, nil }

// pyAt is the event time in the legacy timestamp format.
func pyAt(ev model.Event) string { return model.PyTime(ev.At) }

// person is the actor as legacy state records a caller: "" when unidentified.
func person(actor string) string {
	switch actor {
	case model.ActorUnidentified, model.ActorSystem, model.ActorImport:
		return ""
	}
	return actor
}

// maxContacts is how many contacts a unit keeps.
const maxContacts = 5

// touch: contacts[actor] = {last_cmd, at, reach},
// reach falling back to the previous one, keeping the most recent five; it
// also updates the actor's session. Unidentified and system actors are not
// recorded.
func (s *State) touch(u *Unit, actor, cmd, at, reach string) {
	if person(actor) == "" {
		return
	}
	if u.Contacts == nil {
		u.Contacts = map[string]Contact{}
	}
	if reach == "" {
		reach = u.Contacts[actor].Reach
	}
	u.Contacts[actor] = Contact{LastCmd: cmd, At: at, Reach: reach}
	if len(u.Contacts) > maxContacts {
		labels := make([]string, 0, len(u.Contacts))
		for l := range u.Contacts {
			labels = append(labels, l)
		}
		sort.SliceStable(labels, func(i, j int) bool {
			a, b := u.Contacts[labels[i]], u.Contacts[labels[j]]
			if a.At != b.At {
				return a.At > b.At
			}
			return labels[i] < labels[j]
		})
		for _, l := range labels[maxContacts:] {
			delete(u.Contacts, l)
		}
	}
	sess := s.Sessions[actor]
	if sess == nil {
		sess = &Session{Actor: actor}
		s.Sessions[actor] = sess
	}
	sess.LastCmd, sess.At = cmd, at
	if reach != "" {
		sess.Reach = reach
	}
	for _, n := range sess.Units {
		if n == u.Name {
			return
		}
	}
	sess.Units = append(sess.Units, u.Name)
}

func addUnique(list []string, items ...string) []string {
	for _, it := range items {
		found := false
		for _, have := range list {
			if have == it {
				found = true
				break
			}
		}
		if !found {
			list = append(list, it)
		}
	}
	return list
}

// sortedUnion returns the sorted set union of a and b.
func sortedUnion(a, b []string) []string {
	out := addUnique(append([]string(nil), a...), b...)
	out = addUnique(nil, out...)
	sort.Strings(out)
	return out
}
