// Package rules holds the versioned flow rules and the only write path for
// commands: Commit, CommitAll and Update append an event together with the
// events the current rule set derives from it, on one ledger line.
//
// A rule is a pure function from an event and the projection (with that
// event applied) to derived events. Rules are versioned: a rule applies to
// events written under rule-set versions in [Since, Until). Derived events
// already in the log are facts and are never rewritten; a new rule set is
// compared on history with Replay before it becomes Current.
package rules

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Current is the rule-set version stamped on new events.
const Current = 1

// Rule derives events from one event.
type Rule struct {
	ID    string // stable, used in derived ids: <cause>/<rule id>/<n>
	Since int    // first rule-set version that has this rule
	Until int    // first version without it; 0 = still active
	// Derive must be deterministic and read time only from ev. The
	// projection already has ev applied; it must not be modified.
	Derive func(ev model.Event, st *state.State, pol *policy.Policy) []model.Event
}

var registry = map[string]Rule{}

// Register adds a rule; it panics on a duplicate or malformed rule.
func Register(r Rule) {
	switch {
	case r.ID == "" || r.Derive == nil || r.Since < 1:
		panic(fmt.Sprintf("rules: malformed rule %q", r.ID))
	case r.Until != 0 && r.Until <= r.Since:
		panic(fmt.Sprintf("rules: rule %q has an empty version range", r.ID))
	}
	if _, dup := registry[r.ID]; dup {
		panic(fmt.Sprintf("rules: duplicate rule %q", r.ID))
	}
	registry[r.ID] = r
}

// RuleSet is the rules active at one version, in a fixed order.
type RuleSet struct {
	Version int
	Rules   []Rule
}

// Set returns the rules active at version, ordered by (Since, ID).
func Set(version int) RuleSet {
	rs := RuleSet{Version: version}
	for _, r := range registry {
		if r.Since <= version && (r.Until == 0 || version < r.Until) {
			rs.Rules = append(rs.Rules, r)
		}
	}
	sort.Slice(rs.Rules, func(i, j int) bool {
		a, b := rs.Rules[i], rs.Rules[j]
		if a.Since != b.Since {
			return a.Since < b.Since
		}
		return a.ID < b.ID
	})
	return rs
}

// Derive returns the ledger derivation for this rule set. Imported history
// derives nothing. Each rule's events get ids <cause>/<rule>/<n> (n from 1)
// unless the rule set one, and the rule-set version.
func (rs RuleSet) Derive(pol *policy.Policy) ledger.Derive {
	return func(cause model.Event, st *state.State) ([]model.Event, error) {
		if cause.Imported() {
			return nil, nil
		}
		var out []model.Event
		for _, r := range rs.Rules {
			for n, d := range r.Derive(cause, st, pol) {
				if d.ID == "" {
					d.ID = model.DerivedID(cause.ID, r.ID, n+1)
				}
				d.Cause = cause.ID
				d.Rules = rs.Version
				out = append(out, d)
			}
		}
		return out, nil
	}
}

func stamp(ev *model.Event) {
	if ev.Imported() {
		ev.Rules = 0
	} else {
		ev.Rules = Current
	}
}

// Commit appends ev and its derived events. ev.Actor must be set (the
// caller's identity, model.ActorUnidentified, or system).
func Commit(l *ledger.Ledger, ev model.Event, pol *policy.Policy) (*ledger.Commit, error) {
	stamp(&ev)
	return l.Append(ev, Set(Current).Derive(pol))
}

// CommitAll appends several root events atomically (bulk import).
func CommitAll(l *ledger.Ledger, evs []model.Event, pol *policy.Policy) (*ledger.Commit, error) {
	out := make([]model.Event, len(evs))
	for i, ev := range evs {
		stamp(&ev)
		out[i] = ev
	}
	return l.AppendAll(out, Set(Current).Derive(pol))
}

// Update is a read-modify-write: fn sees the projection under the writer
// lock and returns the event to commit, or nil for none.
func Update(l *ledger.Ledger, pol *policy.Policy, fn func(*state.State) (*model.Event, error)) (*ledger.Commit, error) {
	return l.Update(func(st *state.State) (*model.Event, error) {
		ev, err := fn(st)
		if ev != nil {
			stamp(ev)
		}
		return ev, err
	}, Set(Current).Derive(pol))
}

// RecordOverride records that actor proceeds past a gate despite verdict v.
// The verdict itself is unchanged; the override is a separate event that
// shows up in status and the PR body. An identity and a reason are required.
func RecordOverride(l *ledger.Ledger, pol *policy.Policy, actor model.Identity, v judge.Verdict, reason string) (*ledger.Commit, error) {
	if !actor.Known() {
		return nil, fmt.Errorf("an override needs an identity: %s", model.IdentifyHint)
	}
	if reason == "" {
		return nil, fmt.Errorf("an override needs --reason")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	ev, err := model.New(v.Subject, model.OverrideRecorded{Gate: string(v.Gate), Result: v.Result, Reason: reason, Verdict: raw})
	if err != nil {
		return nil, err
	}
	ev.Actor, ev.Content = actor.Actor(), v.Content
	return Commit(l, ev, pol)
}
