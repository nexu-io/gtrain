package cli

import (
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/testutil"
)

func TestReplayTextShowsUnitsAndEvents(t *testing.T) {
	d := rules.Diff{From: 1, To: 2, Roots: 5, Derived: [2]int{1, 1},
		Units: []rules.UnitDiff{{Unit: "u1",
			Before: rules.UnitSummary{Status: "open", ReviewRounds: 2, Verdict: "BLOCK"},
			After:  rules.UnitSummary{Status: "open", ReviewRounds: 2, Verdict: "BLOCK", Budgets: []string{"l1"}, Derived: map[string]int{"budget.exhausted": 1}}}},
		Events: []rules.EventDiff{
			{Change: rules.ChangeRemoved, ID: "r1/stale-stacked/1", Type: "train.stale", Subj: model.TrainSubject("train/t2")},
			{Change: rules.ChangeAdded, ID: "r2/budget/1", Type: "budget.exhausted", Subj: model.UnitSubject("u1"), Unit: "u1"},
		}}
	got := replayText(d)
	for _, want := range []string{
		"Replayed 5 root event(s) under rules 2 (the log was written under 1 rules): 1 derived event(s) in the log, 1 under rules 2.",
		"\nUnits (1):\n  u1\n    budgets        - -> l1\n    derived        - -> budget.exhausted=1\n",
		"\nEvents (2):\n  - train.stale",
		"  + budget.exhausted",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "verdict") || strings.Contains(got, "review_rounds") {
		t.Fatalf("unchanged fields listed:\n%s", got)
	}
}

func TestReplayCommandUsage(t *testing.T) {
	r := testutil.NewRepo(t)
	res := run(t, r, r.Root, nil, "replay", "--rules", "0")
	if res.code != model.ExitUsage || !strings.Contains(res.stderr, "a rule-set version is 1 or more") {
		t.Fatalf("--rules 0: exit %d %s", res.code, res.stderr)
	}
	if res := run(t, r, r.Root, nil, "replay"); res.code != model.ExitUsage {
		t.Fatalf("no --rules: exit %d", res.code)
	}
	res = run(t, r, r.Root, nil, "replay", "--rules", "1")
	if res.code != 0 || !strings.HasSuffix(res.stdout, "No difference.\n") {
		t.Fatalf("exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
	res = run(t, r, r.Root, nil, "replay", "--rules", "1", "--json")
	if res.code != 0 || !strings.Contains(res.stdout, `"to": 1`) {
		t.Fatalf("json: exit %d %s", res.code, res.stdout)
	}
}
