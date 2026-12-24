package state

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
)

const agent = "agent:claude-abcd1234"

type log struct {
	t   *testing.T
	s   *State
	seq int64
}

func newLog(t *testing.T) *log { return &log{t: t, s: New()} }

func (l *log) ev(actor string, subj model.Subject, content string, p model.Payload) model.Event {
	l.t.Helper()
	l.seq++
	ev := model.MustNew(subj, p)
	ev.ID, ev.Seq, ev.Actor, ev.Content, ev.Rules = model.NewID(), l.seq, actor, content, 1
	ev.At = "2026-11-12T08:00:00.123456789Z"
	if err := ev.Validate(); err != nil {
		l.t.Fatal(err)
	}
	return ev
}

func (l *log) apply(actor string, subj model.Subject, content string, p model.Payload) model.Event {
	l.t.Helper()
	ev := l.ev(actor, subj, content, p)
	if err := l.s.ApplyLine(ev); err != nil {
		l.t.Fatal(err)
	}
	return ev
}

func TestEveryEventTypeHasAFold(t *testing.T) {
	for _, typ := range model.Types() {
		if !Registered(typ) {
			t.Errorf("event type %s has no fold", typ)
		}
	}
}

func TestLifecycleFold(t *testing.T) {
	l := newLog(t)
	train, unit := model.TrainSubject("train/0.7.16"), model.UnitSubject("rows")
	l.apply(agent, train, "", model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa", Activate: true})
	l.apply(agent, unit, "", model.UnitCreated{Branch: "rows", Worktree: "/w/rows", ForkPoint: "aaaaaaa", TargetTrain: "train/0.7.16", Spec: "rows render"})
	l.apply(agent, unit, "bbbbbbb", model.CheckFinished{Level: model.LevelUnit, SHA: "ccccccc", OK: true, AddScopes: []string{"web", "api"},
		Steps: []model.CheckStep{{Name: "go-test", Cmd: "go test ./...", Status: model.StepOK, Elapsed: 1.234}}})
	l.apply(agent, unit, "bbbbbbb", model.ReviewFinished{Level: model.ReviewL1, SHA: "ccccccc", Verdict: model.VerdictPass, Reviewer: "codex"})

	s := l.s
	if s.ActiveTrain != "train/0.7.16" || s.Train("0.7.16") == nil {
		t.Fatalf("active train %q", s.ActiveTrain)
	}
	u := s.Units["rows"]
	if u.Status != UnitOpen || u.Check == nil || !u.Check.OK || u.Check.Content != "bbbbbbb" {
		t.Fatalf("unit check: %+v", u.Check)
	}
	if strings.Join(u.Scopes, ",") != "api,web" {
		t.Errorf("scopes %v", u.Scopes)
	}
	if u.CheckSteps["go-test"].Elapsed != 1.2 { // Legacy state rounds to 0.1s
		t.Errorf("step elapsed %v", u.CheckSteps["go-test"])
	}
	if u.Review == nil || u.Review.Round != 1 || len(u.ReviewHistory) != 1 || len(u.ReviewHeads) != 1 {
		t.Fatalf("review: %+v %v", u.Review, u.ReviewHeads)
	}
	if _, ok := u.Contacts[agent]; !ok {
		t.Errorf("contacts %v", u.Contacts)
	}

	l.apply(agent, unit, "bbbbbbb", model.UnitBoarded{Train: "train/0.7.16", Entry: model.TrainUnit{SourceBranch: "rows", SourceHead: "ccccccc"}, WorktreeRemoved: true})
	tr := s.Train("train/0.7.16")
	if u.Status != UnitBoarded || u.BoardedTrain != tr.Branch || len(tr.Units) != 1 || tr.Units[0].Name != "rows" {
		t.Fatalf("board: %+v %+v", u, tr.Units)
	}
	l.apply(agent, train, "ddddddd", model.CheckFinished{Level: model.LevelTrain, SHA: "eeeeeee", OK: true})
	if tr.CheckedSHA != "eeeeeee" || tr.CheckedContent != "ddddddd" {
		t.Fatalf("train check %q %q", tr.CheckedSHA, tr.CheckedContent)
	}
	l.apply(agent, train, "ddddddd", model.TrainDispatched{PR: model.PR{Host: "forgejo", Number: 7, Draft: true}})
	if tr.Status != TrainDispatched || !tr.Sealed() || tr.SealedBy != agent {
		t.Fatalf("dispatch: %+v", tr)
	}
	l.apply(ActorHumanForTest, train, "ddddddd", model.CIObserved{Number: 7, State: "success", HeadSHA: "eeeeeee"})
	if tr.CI == nil || tr.CI.HeadSHA != "eeeeeee" {
		t.Fatalf("ci %+v", tr.CI)
	}
	l.apply(agent, train, "", model.TrainLanded{Units: []string{"rows"}})
	if tr.Status != TrainLanded || u.Status != UnitLanded || tr.LandedAt == "" {
		t.Fatalf("land: %s %s", tr.Status, u.Status)
	}
	if s.Seq != l.seq {
		t.Errorf("seq %d want %d", s.Seq, l.seq)
	}
}

// ActorHumanForTest is a free-text human identity.
const ActorHumanForTest = "tester"

func TestDerivedEventsFoldAfterRoot(t *testing.T) {
	l := newLog(t)
	train := model.TrainSubject("train/t1")
	root := l.ev(agent, train, "", model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"})
	stale := l.ev(model.ActorSystem, train, "", model.TrainStale{Reason: "base moved"})
	stale.Cause, stale.ID = root.ID, model.DerivedID(root.ID, "stale-mark", 1)
	root.Derived = []model.Event{stale}
	s, err := Fold([]model.Event{root})
	if err != nil {
		t.Fatal(err)
	}
	if s.Train("t1").StaleReason != "base moved" {
		t.Fatalf("derived not folded: %+v", s.Train("t1"))
	}
}

func TestOverrideNeedsIdentityAndNeverTouchesVerdicts(t *testing.T) {
	l := newLog(t)
	unit := model.UnitSubject("u1")
	l.apply(agent, unit, "", model.UnitCreated{Branch: "u1"})
	ev := l.ev(model.ActorUnidentified, unit, "", model.OverrideRecorded{Gate: "board", Result: model.UNKNOWN, Reason: "ship it"})
	if err := l.s.ApplyLine(ev); err == nil {
		t.Fatal("unidentified override accepted")
	}
	l.apply(ActorHumanForTest, unit, "", model.OverrideRecorded{Gate: "board", Result: model.UNKNOWN, Reason: "ship it"})
	u := l.s.Units["u1"]
	if len(u.Overrides) != 1 || len(l.s.OverridesFor(unit)) != 1 {
		t.Fatalf("override not recorded: %v", u.Overrides)
	}
	if u.Check != nil || u.Review != nil {
		t.Fatal("override changed evidence")
	}
}

func TestBudgetExhausted(t *testing.T) {
	l := newLog(t)
	unit := model.UnitSubject("u1")
	l.apply(agent, unit, "", model.UnitCreated{Branch: "u1"})
	ev := l.apply(model.ActorSystem, unit, "", model.BudgetExhausted{Kind: model.BudgetAttempts, Limit: 2, Used: 2, Owner: "tester"})
	if l.s.Units["u1"].Exhausted[model.BudgetAttempts] != ev.ID {
		t.Fatalf("budget: %v", l.s.Units["u1"].Exhausted)
	}
}

const pyTrain = `{"base":"origin/main","base_sha":"1111111","branch":"train/0.2.1","check_steps":{"go":{"cmd":"go test","sha":"2222222","elapsed":3.5,"at":"2026-11-10T01:02:03Z"}},
 "checked_sha":"2222222","contract_sha":"","coupling":{"sha":"","verdict":"","summary":"","report_path":""},"created_at":"2026-11-10T01:00:00Z",
 "last_check_log":"/l","parent_train":"","pr":{"host":"forgejo","number":12,"url":"https://f/pr/12","draft":true},"sealed_at":"","sealed_by":"",
 "status":"assembling","sync":null,"units":[{"name":"rows","source_branch":"rows","source_head":"3333333","fork_point":"1111111","depends_on":[],
 "deps_named":[],"deps_position":[],"fix":false,"resolved_conflict":false,"train_shas":["4444444"],"files":["a.go"],"summary":"rows","review_sha":"3333333",
 "review_rounds":1,"reviewer":"codex","boarded_at":"2026-11-10T01:05:00Z","future_field":1}]}`

const pyUnit = `{"boarded_train":"","branch":"cells","check":{"sha":"5555555","ok":true,"commands":["go test"],"reused":[],"log_path":"/c","at":"2026-11-10T02:00:00Z"},
 "check_steps":{},"contacts":{"agent:codex-11112222":{"last_cmd":"check","at":"2026-11-10T02:00:00Z"}},"created_at":"2026-11-10T01:50:00Z","dep_heads":{},
 "depends_on":[],"deps_named":[],"deps_position":null,"fork_point":"1111111","name":"cells","notes":[{"id":1,"text":"fix","by":"tester","at":"2026-11-10T02:01:00Z",
 "reply":false,"seen":null,"closed":null}],"review":null,"review_history":[],"review_running":null,"scopes":["web"],"spec":"cells","status":"open",
 "target_train":"train/0.2.1","worktree":"/w/cells"}`

func TestImportRecordsAreLegacyManaged(t *testing.T) {
	l := newLog(t)
	l.apply(model.ActorImport, model.RepoSubject(), "", model.ImportRecord{Kind: model.ImportRepo, Record: json.RawMessage(`{"active_train":"train/0.2.1","pending_board":null,"pending_replay":null}`)})
	l.apply(model.ActorImport, model.TrainSubject("train/0.2.1"), "", model.ImportRecord{Kind: model.ImportTrain, Name: "train/0.2.1", Record: json.RawMessage(pyTrain)})
	l.apply(model.ActorImport, model.UnitSubject("cells"), "", model.ImportRecord{Kind: model.ImportUnit, Name: "cells", Record: json.RawMessage(pyUnit)})
	// Imported history never projects; the record above is the projection.
	l.apply(model.ActorImport, model.UnitSubject("ghost"), "", model.UnitCreated{Branch: "ghost"})

	s := l.s
	tr, u := s.Train("0.2.1"), s.Units["cells"]
	if s.ActiveTrain != "train/0.2.1" || tr == nil || u == nil || s.Units["ghost"] != nil {
		t.Fatalf("import projection: active=%q train=%v unit=%v", s.ActiveTrain, tr != nil, u != nil)
	}
	if tr.Owner != OwnerPython || u.Owner != OwnerPython || len(tr.Raw) == 0 || len(u.Raw) == 0 {
		t.Fatal("imported records must be legacy-managed with their raw record")
	}
	if tr.PR.Number != 12 || tr.Units[0].ReviewRounds != 1 || tr.CheckSteps["go"].Elapsed != 3.5 {
		t.Fatalf("train fields: %+v", tr)
	}
	if u.Check == nil || !u.Check.OK || len(u.OpenNotes()) != 1 || u.DepsPosition != nil {
		t.Fatalf("unit fields: %+v", u)
	}
	// The first Go write takes ownership.
	l.apply(agent, model.TrainSubject("train/0.2.1"), "", model.TrainSealed{})
	if tr.Owner != OwnerGo || tr.Raw != nil || tr.SealedBy != agent {
		t.Fatalf("go write: owner=%s", tr.Owner)
	}
	if s.Seq != l.seq {
		t.Errorf("imported history must still advance seq: %d", s.Seq)
	}
}

func TestUnknownEventTypeIsSkipped(t *testing.T) {
	s := New()
	ev := model.Event{ID: model.NewID(), Seq: 9, Type: "future.thing", Actor: agent, Subject: model.RepoSubject(), At: "2026-11-12T00:00:00Z"}
	if err := s.Apply(ev); err != nil || s.Seq != 9 {
		t.Fatalf("unknown type: %v seq=%d", err, s.Seq)
	}
}

func TestProjectionRoundTripsJSON(t *testing.T) {
	l := newLog(t)
	l.apply(agent, model.TrainSubject("train/t1"), "", model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"})
	data, err := json.Marshal(l.s)
	if err != nil {
		t.Fatal(err)
	}
	back := New()
	if err := json.Unmarshal(data, back); err != nil || back.Train("t1") == nil {
		t.Fatalf("round trip: %v", err)
	}
}
