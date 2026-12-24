package rules

import (
	"path/filepath"
	"testing"

	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

func withRules(t *testing.T, rs ...Rule) {
	t.Helper()
	saved := registry
	registry = map[string]Rule{}
	for _, r := range rs {
		Register(r)
	}
	t.Cleanup(func() { registry = saved })
}

func staleOnStart(ev model.Event, st *state.State, pol *policy.Policy) []model.Event {
	if ev.Type != model.TypeTrainStarted || st.Train(ev.Subject.Name) == nil {
		return nil
	}
	return []model.Event{model.MustNew(ev.Subject, model.TrainStale{Reason: "test"})}
}

func TestSetSelectsByVersion(t *testing.T) {
	none := func(model.Event, *state.State, *policy.Policy) []model.Event { return nil }
	withRules(t,
		Rule{ID: "b", Since: 1, Derive: none},
		Rule{ID: "a", Since: 1, Until: 2, Derive: none},
		Rule{ID: "c", Since: 2, Derive: none},
	)
	ids := func(rs RuleSet) (out []string) {
		for _, r := range rs.Rules {
			out = append(out, r.ID)
		}
		return
	}
	if got := ids(Set(1)); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("v1: %v", got)
	}
	if got := ids(Set(2)); len(got) != 2 || got[0] != "b" || got[1] != "c" {
		t.Fatalf("v2: %v", got)
	}
}

func TestCommitDerivesAndStamps(t *testing.T) {
	withRules(t, Rule{ID: "stale-on-start", Since: 1, Derive: staleOnStart})
	l, _ := ledger.Open(filepath.Join(t.TempDir(), "train"))
	ev := model.MustNew(model.TrainSubject("train/t1"), model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"})
	ev.Actor = "agent:codex-abcd1234"
	c, err := Commit(l, ev, policy.Default())
	if err != nil {
		t.Fatal(err)
	}
	root := c.Events[0]
	if root.Rules != Current || len(root.Derived) != 1 {
		t.Fatalf("root: %+v", root)
	}
	d := root.Derived[0]
	if d.ID != root.ID+"/stale-on-start/1" || d.Rules != Current || d.Cause != root.ID || d.Actor != model.ActorSystem {
		t.Fatalf("derived: %+v", d)
	}
	if c.State.Train("t1").StaleReason != "test" {
		t.Fatal("derived event not folded")
	}

	imp := model.MustNew(model.TrainSubject("train/t2"), model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"})
	imp.Actor = model.ActorImport
	c, err = Commit(l, imp, policy.Default())
	if err != nil || c.Events[0].Rules != 0 || len(c.Events[0].Derived) != 0 {
		t.Fatalf("imported history must not derive: %v %+v", err, c.Events[0])
	}
}

func TestRecordOverride(t *testing.T) {
	withRules(t)
	l, _ := ledger.Open(filepath.Join(t.TempDir(), "train"))
	unit := model.MustNew(model.UnitSubject("u1"), model.UnitCreated{Branch: "u1"})
	unit.Actor = "tester"
	if _, err := Commit(l, unit, policy.Default()); err != nil {
		t.Fatal(err)
	}
	v := judge.Verdict{Gate: judge.GateBoard, Subject: model.UnitSubject("u1"), Content: "abcdef1", Result: model.FAIL}
	if _, err := RecordOverride(l, policy.Default(), model.Identity{}, v, "why"); err == nil {
		t.Fatal("unidentified override accepted")
	}
	id, _ := model.ParseIdentity("tester")
	if _, err := RecordOverride(l, policy.Default(), id, v, ""); err == nil {
		t.Fatal("override without reason accepted")
	}
	c, err := RecordOverride(l, policy.Default(), id, v, "hotfix")
	if err != nil {
		t.Fatal(err)
	}
	o := c.State.OverridesFor(model.UnitSubject("u1"))
	if len(o) != 1 || o[0].Result != model.FAIL || o[0].Content != "abcdef1" || o[0].Actor != "tester" {
		t.Fatalf("override: %+v", o)
	}
}
