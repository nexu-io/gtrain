package rules

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Replay re-derives the history under another rule set and reports what
// would differ, without writing when running `replay --rules`.
//
//
// Two projections are folded side by side from the same root events: the
// log as written (roots with their logged derived events), and the roots
// with the events the chosen rule set derives from them, cascaded breadth
// first exactly as the ledger does. Derived events are matched by their
// deterministic ids (<cause>/<rule>/<n>).

// Change kinds of a replay diff.
const (
	ChangeAdded   = "added"   // derived only under the replayed rule set
	ChangeRemoved = "removed" // derived only in the log
	ChangeChanged = "changed" // same derived id, different type/subject/content/data
)

// EventDiff is one derived event that differs, matched by derived id.
type EventDiff struct {
	Change string        `json:"change"`
	ID     string        `json:"id"`
	Cause  string        `json:"cause"`
	Type   string        `json:"type"`
	Before *model.Event  `json:"before,omitempty"`
	After  *model.Event  `json:"after,omitempty"`
	Unit   string        `json:"unit,omitempty"` // owning unit, for the per-unit view
	Subj   model.Subject `json:"subject"`
}

// UnitSummary is what a rule change can move for one unit.
type UnitSummary struct {
	Status       string         `json:"status"`
	BoardedTrain string         `json:"boarded_train,omitempty"`
	ReviewRounds int            `json:"review_rounds"`      // L1 reviews recorded
	ReviewHeads  int            `json:"review_heads"`       // distinct contents with a completed L1
	Verdict      string         `json:"verdict,omitempty"`  // current L1 verdict
	Findings     map[string]int `json:"findings,omitempty"` // open findings by class
	Budgets      []string       `json:"budgets,omitempty"`  // exhausted budget kinds
	Overrides    int            `json:"overrides"`
	Derived      map[string]int `json:"derived,omitempty"` // derived events on the unit, by type
}

// UnitDiff is a unit whose summary differs between the log and the replay.
type UnitDiff struct {
	Unit   string      `json:"unit"`
	Before UnitSummary `json:"before"`
	After  UnitSummary `json:"after"`
}

// Diff compares the derived events in a log with those a rule set derives
// from the same root events.
type Diff struct {
	From    int         `json:"from"` // rule-set version of the log's roots; 0 if mixed or none
	To      int         `json:"to"`
	Roots   int         `json:"roots"`   // root events replayed
	Derived [2]int      `json:"derived"` // derived events: in the log, under To
	Events  []EventDiff `json:"events"`
	Units   []UnitDiff  `json:"units"`
	// Refused lists roots (or their derivations) that would not have been
	// written under To: the ledger refuses an event whose fold fails.
	Refused []string `json:"refused,omitempty"`
}

// Empty reports whether the replay changed nothing.
func (d Diff) Empty() bool { return len(d.Events) == 0 && len(d.Units) == 0 && len(d.Refused) == 0 }

// Replay re-derives every root event in events under rule-set version and
// reports the differences without writing.
func Replay(events []model.Event, version int, pol *policy.Policy) (Diff, error) {
	if pol == nil {
		pol = policy.Default()
	}
	d := Diff{From: -1, To: version, Events: []EventDiff{}, Units: []UnitDiff{}}
	derive := Set(version).Derive(pol)
	before, after := state.New(), state.New()
	logged, replayed := map[string]model.Event{}, map[string]model.Event{}
	var loggedIDs, replayedIDs []string
	rootIndex := map[string]int{}
	var seq int64

	for i, root := range events {
		if err := before.ApplyLine(root); err != nil {
			return Diff{}, fmt.Errorf("replay: the log does not fold: %w", err)
		}
		for _, dv := range root.Derived {
			logged[dv.ID] = dv
			loggedIDs = append(loggedIDs, dv.ID)
			rootIndex[dv.ID] = i
		}
		if !root.Imported() {
			d.Roots++
			switch {
			case d.From == -1:
				d.From = root.Rules
			case d.From != root.Rules:
				d.From = 0
			}
		}

		r := root
		r.Derived = nil
		if r.Seq > seq {
			seq = r.Seq
		}
		if err := after.Apply(r); err != nil {
			d.Refused = append(d.Refused, fmt.Sprintf("%s %s (%s): %v", r.Type, r.ID, r.Subject, err))
			continue
		}
		var ds []model.Event
		var err error
		ds, seq, err = cascade(r, after, derive, seq)
		if err != nil {
			d.Refused = append(d.Refused, fmt.Sprintf("%s %s (%s): %v", r.Type, r.ID, r.Subject, err))
		}
		for _, dv := range ds {
			replayed[dv.ID] = dv
			replayedIDs = append(replayedIDs, dv.ID)
			if _, ok := rootIndex[dv.ID]; !ok {
				rootIndex[dv.ID] = i
			}
		}
	}
	if d.From == -1 {
		d.From = 0
	}
	d.Derived = [2]int{len(loggedIDs), len(replayedIDs)}

	for _, id := range loggedIDs {
		b := logged[id]
		a, ok := replayed[id]
		switch {
		case !ok:
			d.Events = append(d.Events, eventDiff(ChangeRemoved, &b, nil))
		case !sameEvent(b, a):
			d.Events = append(d.Events, eventDiff(ChangeChanged, &b, &a))
		}
	}
	for _, id := range replayedIDs {
		if _, ok := logged[id]; !ok {
			a := replayed[id]
			d.Events = append(d.Events, eventDiff(ChangeAdded, nil, &a))
		}
	}
	sort.SliceStable(d.Events, func(i, j int) bool { return rootIndex[d.Events[i].ID] < rootIndex[d.Events[j].ID] })

	units := map[string]bool{}
	for n := range before.Units {
		units[n] = true
	}
	for n := range after.Units {
		units[n] = true
	}
	var unitNames []string
	for n := range units {
		unitNames = append(unitNames, n)
	}
	sort.Strings(unitNames)
	loggedByUnit, replayedByUnit := derivedByUnit(logged), derivedByUnit(replayed)
	for _, n := range unitNames {
		b := summarize(before, n, loggedByUnit[n])
		a := summarize(after, n, replayedByUnit[n])
		if !reflect.DeepEqual(a, b) {
			d.Units = append(d.Units, UnitDiff{Unit: n, Before: b, After: a})
		}
	}
	return d, nil
}

// cascade mirrors the ledger's breadth-first derivation without writing.
func cascade(root model.Event, st *state.State, derive func(model.Event, *state.State) ([]model.Event, error), seq int64) ([]model.Event, int64, error) {
	var out []model.Event
	seen := map[string]bool{root.ID: true}
	queue := []model.Event{root}
	for len(queue) > 0 {
		cause := queue[0]
		queue = queue[1:]
		ds, err := derive(cause, st)
		if err != nil {
			return out, seq, err
		}
		for _, dv := range ds {
			if len(out) == maxDerivedReplay {
				return out, seq, fmt.Errorf("more than %d derived events", maxDerivedReplay)
			}
			if dv.ID == "" || seen[dv.ID] {
				return out, seq, fmt.Errorf("derived %s: missing or duplicate id %q", dv.Type, dv.ID)
			}
			if dv.Cause == "" {
				dv.Cause = cause.ID
			}
			if dv.Actor == "" {
				dv.Actor = model.ActorSystem
			}
			if dv.At == "" {
				dv.At = root.At
			}
			seq++
			dv.Seq = seq
			if err := st.Apply(dv); err != nil {
				return out, seq, err
			}
			seen[dv.ID] = true
			out = append(out, dv)
			queue = append(queue, dv)
		}
	}
	return out, seq, nil
}

// maxDerivedReplay matches the ledger's bound on one cascade.
const maxDerivedReplay = 1000

func sameEvent(a, b model.Event) bool {
	return a.Type == b.Type && a.Subject == b.Subject && a.Content == b.Content && a.Cause == b.Cause && sameJSON(a.Data, b.Data)
}

func sameJSON(a, b json.RawMessage) bool {
	var ca, cb bytes.Buffer
	if json.Compact(&ca, a) != nil || json.Compact(&cb, b) != nil {
		return bytes.Equal(a, b)
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}

func eventDiff(change string, before, after *model.Event) EventDiff {
	ev := after
	if ev == nil {
		ev = before
	}
	out := EventDiff{Change: change, ID: ev.ID, Cause: ev.Cause, Type: ev.Type, Before: before, After: after, Subj: ev.Subject}
	if ev.Subject.Kind == model.KindUnit {
		out.Unit = ev.Subject.Name
	}
	return out
}

func derivedByUnit(evs map[string]model.Event) map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, ev := range evs {
		if ev.Subject.Kind != model.KindUnit {
			continue
		}
		m := out[ev.Subject.Name]
		if m == nil {
			m = map[string]int{}
			out[ev.Subject.Name] = m
		}
		m[ev.Type]++
	}
	return out
}

func summarize(st *state.State, name string, derived map[string]int) UnitSummary {
	s := UnitSummary{Derived: derived}
	u := st.Units[name]
	if u == nil {
		s.Status = "absent"
		return s
	}
	s.Status, s.BoardedTrain = u.Status, u.BoardedTrain
	s.ReviewRounds, s.ReviewHeads, s.Overrides = len(u.ReviewHistory), len(u.ReviewHeads), len(u.Overrides)
	if u.Review != nil {
		s.Verdict = u.Review.Verdict
	}
	for _, f := range st.Findings {
		if f.Unit == name && f.Status != "resolved" {
			if s.Findings == nil {
				s.Findings = map[string]int{}
			}
			s.Findings[f.Class]++
		}
	}
	for k := range u.Exhausted {
		s.Budgets = append(s.Budgets, k)
	}
	sort.Strings(s.Budgets)
	return s
}
