package rules

import (
	"encoding/json"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// exhaustOnCreate is a stand-in v2 rule: every created unit starts with
// its L1 budget spent.
func exhaustOnCreate(ev model.Event, st *state.State, _ *policy.Policy) []model.Event {
	if ev.Type != model.TypeUnitCreated {
		return nil
	}
	return []model.Event{model.MustNew(ev.Subject, model.BudgetExhausted{Kind: "l1", Limit: 0, Used: 0})}
}

func history(t *testing.T) []model.Event {
	t.Helper()
	s := newStackLog(t)
	s.board("u1", "b000001")
	s.board("u2", "b000002")
	evs, err := s.l.Read()
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestReplayUnderTheSameRulesIsEmpty(t *testing.T) {
	withRules(t, Rule{ID: RuleStaleStacked, Since: 1, Derive: deriveStale})
	evs := history(t)
	d, err := Replay(evs, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Empty() || d.From != 1 || d.To != 1 || d.Derived != [2]int{2, 2} || d.Roots != 7 {
		t.Fatalf("diff = %+v", d)
	}
}

func TestReplayReportsEventsAndUnitsThatMove(t *testing.T) {
	withRules(t,
		Rule{ID: RuleStaleStacked, Since: 1, Until: 2, Derive: deriveStale},
		Rule{ID: "exhaust-on-create", Since: 2, Derive: exhaustOnCreate},
	)
	evs := history(t)
	raw, _ := json.Marshal(evs)

	d, err := Replay(evs, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := json.Marshal(evs); string(again) != string(raw) {
		t.Fatal("Replay changed its input")
	}
	if d.From != 1 || d.To != 2 || d.Derived != [2]int{2, 3} {
		t.Fatalf("diff = %+v", d)
	}
	var removed, added int
	for _, e := range d.Events {
		switch {
		case e.Change == ChangeRemoved && e.Type == model.TypeTrainStale && e.Subj == model.TrainSubject("train/t2") && e.After == nil:
			removed++
		case e.Change == ChangeAdded && e.Type == model.TypeBudgetExhausted && e.Unit != "" && e.Before == nil:
			added++
		default:
			t.Fatalf("unexpected event diff %+v", e)
		}
	}
	if removed != 2 || added != 3 {
		t.Fatalf("removed %d added %d", removed, added)
	}
	if len(d.Units) != 3 {
		t.Fatalf("units = %+v", d.Units)
	}
	u := d.Units[0]
	if u.Unit != "u1" || len(u.Before.Budgets) != 0 || len(u.After.Budgets) != 1 || u.After.Budgets[0] != "l1" ||
		u.After.Derived[model.TypeBudgetExhausted] != 1 || u.Before.Status != u.After.Status {
		t.Fatalf("u1 = %+v", u)
	}
}

func TestReplayReportsAChangedDerivedEvent(t *testing.T) {
	withRules(t, Rule{ID: RuleStaleStacked, Since: 1, Derive: deriveStale})
	evs := history(t)
	var edited string
	for i := range evs {
		for j := range evs[i].Derived {
			if edited == "" {
				evs[i].Derived[j].Data = json.RawMessage(`{"reason":"edited by hand"}`)
				edited = evs[i].Derived[j].ID
			}
		}
	}
	d, err := Replay(evs, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Events) != 1 || d.Events[0].Change != ChangeChanged || d.Events[0].ID != edited || d.Events[0].Before == nil || d.Events[0].After == nil {
		t.Fatalf("events = %+v", d.Events)
	}
}

func TestReplayDerivesNothingFromImportedHistory(t *testing.T) {
	withRules(t, Rule{ID: "exhaust-on-create", Since: 1, Derive: exhaustOnCreate})
	ev := model.MustNew(model.UnitSubject("old"), model.UnitCreated{Branch: "unit/old", DependsOn: []string{}})
	ev.Actor, ev.Seq, ev.At = model.ActorImport, 1, "2026-11-01T00:00:00Z"
	d, err := Replay([]model.Event{ev}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Empty() || d.Roots != 0 || d.From != 0 {
		t.Fatalf("diff = %+v", d)
	}
}
