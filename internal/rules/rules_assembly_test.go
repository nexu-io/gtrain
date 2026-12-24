package rules

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
)

// stackLog is a ledger with train/t1, train/t2 stacked on it, a
// legacy-managed train/t3 also on it, and units u1..u3 targeting t1.
type stackLog struct {
	t *testing.T
	l *ledger.Ledger
}

func newStackLog(t *testing.T) *stackLog {
	s := &stackLog{t: t}
	s.l, _ = ledger.Open(filepath.Join(t.TempDir(), "train"))
	s.put(model.TrainSubject("train/t1"), model.TrainStarted{Base: "origin/main", BaseSHA: "a000000", Activate: true})
	s.put(model.TrainSubject("train/t2"), model.TrainStarted{Base: "origin/main", BaseSHA: "a000000", ParentTrain: "train/t1"})
	rec, _ := json.Marshal(map[string]any{"branch": "train/t3", "base": "origin/main", "base_sha": "a000000", "parent_train": "train/t1", "status": "assembling", "units": []any{}})
	imp := model.MustNew(model.RepoSubject(), model.ImportRecord{Kind: model.ImportTrain, Name: "train/t3", Record: rec})
	imp.Actor = model.ActorImport
	if _, err := Commit(s.l, imp, policy.Default()); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"u1", "u2", "u3"} {
		s.put(model.UnitSubject(u), model.UnitCreated{Branch: "unit/" + u, TargetTrain: "train/t1", DependsOn: []string{}})
	}
	return s
}

func (s *stackLog) put(subj model.Subject, p model.Payload) model.Event {
	s.t.Helper()
	ev := model.MustNew(subj, p)
	ev.Actor = "agent:claude-aaaa0001"
	c, err := Commit(s.l, ev, policy.Default())
	if err != nil {
		s.t.Fatal(err)
	}
	return c.Events[0]
}

func (s *stackLog) board(unit string, shas ...string) model.Event {
	return s.put(model.UnitSubject(unit), model.UnitBoarded{Train: "train/t1", Entry: model.TrainUnit{Name: unit, TrainSHAs: shas}})
}

func (s *stackLog) stale(train string) string {
	s.t.Helper()
	st, err := s.l.State()
	if err != nil {
		s.t.Fatal(err)
	}
	return st.Train(train).StaleReason
}

func TestStaleStackedMarksTheTrainsOnAMovedParent(t *testing.T) {
	withRules(t, Rule{ID: RuleStaleStacked, Since: 1, Derive: deriveStale})
	s := newStackLog(t)

	root := s.board("u1", "b000001", "b000002")
	if len(root.Derived) != 1 {
		t.Fatalf("derived: %+v", root.Derived)
	}
	d := root.Derived[0]
	if d.ID != root.ID+"/stale-stacked/1" || d.Type != model.TypeTrainStale || d.Subject != model.TrainSubject("train/t2") {
		t.Fatalf("derived: %+v", d)
	}
	if got := s.stale("train/t2"); got != "2 commit(s) behind train/t1" {
		t.Fatalf("stale = %q", got)
	}
	if got := s.stale("train/t3"); got != "" {
		t.Fatalf("legacy-managed train marked: %q", got)
	}

	s.board("u2", "b000003")
	if got := s.stale("train/t2"); got != "3 commit(s) behind train/t1" {
		t.Fatalf("stale = %q", got)
	}

	s.put(model.TrainSubject("train/t1"), model.TrainRestacked{Op: "restack", BaseSHA: "a000001", Final: "c000001", Units: []model.TrainUnit{}})
	if got := s.stale("train/t2"); got != "train/t1 was rewritten" {
		t.Fatalf("stale = %q", got)
	}
	// A rewrite outranks a count; an unchanged reason derives nothing.
	if root := s.board("u3", "b000004"); len(root.Derived) != 0 {
		t.Fatalf("derived again: %+v", root.Derived)
	}

	s.put(model.TrainSubject("train/t1"), model.TrainLanded{Units: []string{"u3"}})
	if got := s.stale("train/t2"); got != "train/t1 landed" {
		t.Fatalf("stale = %q", got)
	}
}

func TestStaleStackedIgnoresEmptyBoardsAndUnstackedTrains(t *testing.T) {
	withRules(t, Rule{ID: RuleStaleStacked, Since: 1, Derive: deriveStale})
	s := newStackLog(t)
	if root := s.board("u1"); len(root.Derived) != 0 {
		t.Fatalf("a board with no commits marked: %+v", root.Derived)
	}
	if root := s.put(model.TrainSubject("train/t2"), model.TrainRestacked{Op: "restack", BaseSHA: "a000002", Final: "c000002", Units: []model.TrainUnit{}}); len(root.Derived) != 0 {
		t.Fatalf("restacking a leaf marked: %+v", root.Derived)
	}
}
