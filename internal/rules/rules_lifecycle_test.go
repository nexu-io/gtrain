package rules

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

func trains(ts ...*state.Train) *state.State {
	st := state.New()
	for _, t := range ts {
		st.Trains[t.Branch] = t
	}
	return st
}

func train(branch, parent string, sealed, landed bool) *state.Train {
	t := &state.Train{Branch: branch, ParentTrain: parent, Status: state.TrainAssembling}
	if sealed {
		t.SealedAt = "2026-11-12T10:00:00"
	}
	if landed {
		t.Status = state.TrainLanded
	}
	return t
}

func TestStartLimits(t *testing.T) {
	open := train("train/a", "", false, false)
	sealed := train("train/a", "", true, false)
	landed := train("train/a", "", true, true)
	sealedChild := train("train/b", "train/a", true, false)
	cappedPol := policy.Default()
	cappedPol.Schedule.MaxStackDepth = 2
	for _, tc := range []struct {
		name   string
		st     *state.State
		pol    *policy.Policy
		parent *state.Train
		want   []string
	}{
		{"nothing open", trains(landed), nil, nil, []string{}},
		{"another collects", trains(open), nil, nil, []string{LimitOneCollecting}},
		{"stack on sealed", trains(sealed), nil, sealed, []string{}},
		{"stack on collecting", trains(open), nil, open, []string{LimitStackOnSealed, LimitOneCollecting}},
		{"third in stack allowed by default", trains(sealed, sealedChild), nil, sealedChild, []string{}},
		{"third in stack capped by policy", trains(sealed, sealedChild), cappedPol, sealedChild, []string{LimitStackDepth}},
		{"parent of parent landed", trains(landed, sealedChild), cappedPol, sealedChild, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := LimitIDs(StartLimits(Current, StartInput{State: tc.st, Policy: tc.pol, Branch: "train/new", Parent: tc.parent, Prog: "gtrain"}))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("limits %v, want %v", got, tc.want)
			}
		})
	}
	reasons := StartLimits(Current, StartInput{State: trains(open), Branch: "train/new", Prog: "gtrain"})
	if want := "train/a is still collecting units; one shared rolling train collects at a time. Board onto it (`gtrain board <unit> --train a`), or seal it (`gtrain seal a`) and start train/new with `--stack` on it. Do not open a separate feature train for normal work; for an emergency parallel train, pass --force --reason \"<why>\"."; reasons[0].Reason != want {
		t.Fatalf("reason %q", reasons[0].Reason)
	}
	if got := StartLimits(0, StartInput{State: trains(open), Branch: "train/new"}); len(got) != 0 {
		t.Fatalf("version 0 has no limits: %v", got)
	}
}

func TestUnsealLimits(t *testing.T) {
	me := train("train/a", "", true, false)
	other := train("train/b", "train/a", false, false)
	if got := UnsealLimits(Current, UnsealInput{State: trains(me), Train: me, Prog: "gtrain"}); len(got) != 0 {
		t.Fatalf("alone: %v", got)
	}
	got := UnsealLimits(Current, UnsealInput{State: trains(me, other), Train: me, Prog: "gtrain"})
	if len(got) != 1 || got[0].Rule != LimitOneCollecting || !strings.Contains(got[0].Reason, "`gtrain board <unit> --fix`") {
		t.Fatalf("limits %v", got)
	}
}

func TestBoardLimits(t *testing.T) {
	pol := policy.Default()
	pol.Budgets.TrainCapacity.Max = 4
	pol.Sensitive.Paths = []string{"auth/**"}
	pol.Sensitive.RideAlone = true
	units := func(files ...[]string) []model.TrainUnit {
		var out []model.TrainUnit
		for i, f := range files {
			out = append(out, model.TrainUnit{Name: string(rune('a' + i)), Files: f})
		}
		return out
	}
	plain := []string{"pkg/x.go"}
	checks := func(ok ...bool) []state.TrainCheck {
		var out []state.TrainCheck
		for i, o := range ok {
			out = append(out, state.TrainCheck{OK: o, Seq: int64(i + 1)})
		}
		return out
	}
	for _, tc := range []struct {
		name   string
		sealed bool
		fix    bool
		aboard []model.TrainUnit
		files  []string
		checks []state.TrainCheck
		want   []string
	}{
		{"room", false, false, units(plain), plain, nil, []string{}},
		{"sealed takes fixes only", true, false, nil, plain, nil, []string{LimitFixOnly}},
		{"fix on sealed", true, true, nil, plain, nil, []string{}},
		{"full", false, false, units(plain, plain, plain, plain), plain, nil, []string{LimitCapacity}},
		{"fix on a full sealed train", true, true, units(plain, plain, plain, plain), plain, nil, []string{}},
		{"halved after two failed checks", false, false, units(plain, plain), plain, checks(false, true, false), []string{LimitCapacity}},
		{"one failure keeps the capacity", false, false, units(plain, plain), plain, checks(false, true, true), []string{}},
		{"sensitive unit rides alone", false, false, units(plain), []string{"auth/login.go"}, nil, []string{LimitRideAlone}},
		{"sensitive unit on an empty train", false, false, nil, []string{"auth/login.go"}, nil, []string{}},
		{"nothing joins a sensitive unit", false, false, units([]string{"auth/a.go"}), plain, nil, []string{LimitRideAlone}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := train("train/a", "", tc.sealed, false)
			tr.Units = tc.aboard
			st := trains(tr)
			st.TrainChecks = tc.checks
			got := LimitIDs(BoardLimits(Current, BoardInput{State: st, Policy: pol, Train: tr, Unit: "u", Files: tc.files, Fix: tc.fix, Prog: "gtrain"}))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("limits %v, want %v", got, tc.want)
			}
		})
	}

	// Units validated earlier in the same board count against capacity.
	tr := train("train/a", "", false, false)
	got := BoardLimits(Current, BoardInput{State: trains(tr), Policy: pol, Train: tr, Unit: "u", Files: plain,
		Aboard: units(plain, plain, plain, plain), Prog: "gtrain"})
	if len(got) != 1 || got[0].Reason != "train/a is full: it carries 4 unit(s) and takes at most 4 (budgets.train_capacity). "+
		"Seal it (`gtrain seal a`) and board onto the next train (`gtrain start <name> --stack a`)." {
		t.Fatalf("limits %v", got)
	}

	// Window-closed blocks ordinary boards once Now >= SealAt, while --fix passes.
	trWin := train("train/main-1119-08", "", false, false)
	cutoff := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	trWin.SealAt = cutoff.Format(time.RFC3339)
	if lims := LimitIDs(BoardLimits(Current, BoardInput{State: trains(trWin), Policy: pol, Train: trWin, Unit: "u", Files: plain, Now: cutoff.Add(-time.Minute), Prog: "gtrain"})); len(lims) != 0 {
		t.Fatalf("before cutoff: %v", lims)
	}
	if lims := LimitIDs(BoardLimits(Current, BoardInput{State: trains(trWin), Policy: pol, Train: trWin, Unit: "u", Files: plain, Now: cutoff, Prog: "gtrain"})); !reflect.DeepEqual(lims, []string{LimitWindowClosed}) {
		t.Fatalf("at cutoff: %v, want [%s]", lims, LimitWindowClosed)
	}
	if lims := LimitIDs(BoardLimits(Current, BoardInput{State: trains(trWin), Policy: pol, Train: trWin, Unit: "u", Files: plain, Fix: true, Now: cutoff.Add(time.Minute), Prog: "gtrain"})); len(lims) != 0 {
		t.Fatalf("--fix past cutoff: %v", lims)
	}
}

func TestAttemptsBudget(t *testing.T) {
	l, err := ledger.Open(filepath.Join(t.TempDir(), "train"))
	if err != nil {
		t.Fatal(err)
	}
	pol := policy.Default()
	commit := func(p model.Payload) []model.Event {
		t.Helper()
		ev := model.MustNew(model.UnitSubject("u1"), p)
		ev.Actor = "agent:codex-abcd1234"
		c, err := Commit(l, ev, pol)
		if err != nil {
			t.Fatal(err)
		}
		return c.Events[0].Derived
	}
	commit(model.UnitCreated{Branch: "unit/u1", ForkPoint: "f0", TargetTrain: "train/a"})
	if d := commit(model.UnitRunStarted{Attempt: 1}); len(d) != 0 {
		t.Fatalf("first start derived %+v", d)
	}
	// Whatever the runs deliver, the last allowed start exhausts the budget.
	if d := commit(model.UnitRunFinished{Head: "h1", Commits: 1}); len(d) != 0 {
		t.Fatalf("a finish derived %+v", d)
	}
	d := commit(model.UnitRunStarted{Attempt: 2})
	if len(d) != 1 || d[0].Type != model.TypeBudgetExhausted || d[0].ID == "" {
		t.Fatalf("last start derived %+v", d)
	}
	b, err := model.Decode[model.BudgetExhausted](d[0])
	if err != nil || b.Kind != model.BudgetAttempts || b.Limit != 2 || b.Used != 2 || b.Owner != "agent:codex-abcd1234" {
		t.Fatalf("budget %+v", b)
	}
	commit(model.UnitRunFinished{Head: "h2", Commits: 1})
	if d := commit(model.UnitRunStarted{Attempt: 3}); len(d) != 0 {
		t.Fatal("the budget is exhausted once")
	}
	st, err := l.State()
	if err != nil {
		t.Fatal(err)
	}
	if u := st.Units["u1"]; u.Exhausted[model.BudgetAttempts] == "" || u.Attempts != 3 {
		t.Fatalf("unit %+v", u)
	}
}
