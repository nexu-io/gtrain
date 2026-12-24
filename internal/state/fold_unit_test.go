package state

import (
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
)

func TestRespawnKeepsTheHistory(t *testing.T) {
	s := New()
	old := &Unit{Name: "u1", Branch: "unit/u1", Status: UnitLanded, Owner: OwnerGo,
		ReviewHistory: []ReviewEntry{{}}, ReviewHeads: []string{"t1"}, Attempts: 2,
		Contacts: map[string]Contact{"bob": {LastCmd: "join"}}, Notes: []Note{{ID: 1, Text: "hi"}},
		Exhausted: map[string]string{model.BudgetAttempts: "e1"}, Check: &UnitCheck{}}
	s.Units["u1"] = old
	ev := model.MustNew(model.UnitSubject("u1"), model.UnitCreated{Branch: "unit/u1", ForkPoint: "f1", TargetTrain: "train/a"})
	ev.Actor, ev.Seq = "alice", 1
	if err := s.Apply(ev); err != nil {
		t.Fatal(err)
	}
	u := s.Units["u1"]
	if u.Status != UnitOpen || len(u.ReviewHistory) != 1 || len(u.Notes) != 1 || u.Contacts["bob"].LastCmd != "join" || u.Contacts["alice"].LastCmd != "spawn" {
		t.Fatalf("history not kept: %+v", u)
	}
	if u.Check != nil || u.Attempts != 0 || len(u.ReviewHeads) != 0 || len(u.Exhausted) != 0 {
		t.Fatalf("gates and budgets carried over: %+v", u)
	}
}
