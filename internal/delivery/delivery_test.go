package delivery

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/state"
)

const (
	tip  = "1111111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	base = "2222222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func sampleTrain() *state.Train {
	return &state.Train{
		Branch: "train/0.2.0", Base: "origin/main", BaseSHA: base, CheckedSHA: tip,
		Coupling: state.Coupling{Verdict: "pass", Summary: "no cross-unit risk"},
		Units: []model.TrainUnit{
			{Name: "api-retry", TrainSHAs: []string{"aaaaaaaaaaaa1", "bbbbbbbbbbbb2"}, Files: []string{"orchard/retry.go", "docs/retry.md"},
				Summary: "fix(orchard): retry once", ReviewSHA: "cccccccccccc", ReviewRounds: 2, Reviewer: "codex:gpt-example"},
			{Name: "web-copy", TrainSHAs: []string{"dddddddddddd3"}, Files: []string{"ui/seed/a.ts", "orchard/retry.go"},
				Summary: "feat(web): copy", Override: "ev-1"},
		},
	}
}

func TestTitle(t *testing.T) {
	sc := &policy.Default().Scopes
	tr := sampleTrain()
	if got := Title(tr, sc); got != "chore(orchard,ui): integrate 0.2.0 (2 units)" {
		t.Fatalf("multi-unit title %q", got)
	}
	tr.Units = tr.Units[:1]
	if got := Title(tr, sc); got != "fix(orchard): retry once" {
		t.Fatalf("single-unit title %q", got)
	}
	tr.Units = []model.TrainUnit{{Files: []string{"docs/a.md"}}, {Files: []string{"tools/b"}}}
	if got := Title(tr, sc); got != "chore(train): integrate 0.2.0 (2 units)" {
		t.Fatalf("docs-only title %q", got)
	}
	if !HasCJK("修复") || HasCJK("fix: ascii — dash") {
		t.Fatal("HasCJK")
	}
}

func TestBodyRender(t *testing.T) {
	tr := sampleTrain()
	tr.Sync = &model.SyncRecord{MergeSHA: "eeeeeeeeeeee", VendorSHA: "ffffffffffff", Resolved: []string{"a", "b", "a"}}
	st := state.New()
	st.Trains[tr.Branch] = tr
	st.Findings = map[string]*state.Finding{
		"f2": {ID: "f2", Unit: "web-copy", P: "P3", Where: "ui/seed/a.ts:4", Title: "rename\nlater", Class: model.FindingFollowup, RaisedAt: "2"},
		"f1": {ID: "f1", Unit: "api-retry", P: "P2", Where: "orchard/retry.go:9", Title: "log the attempt", Class: model.FindingFollowup, RaisedAt: "3"},
		"f0": {ID: "f0", Unit: "api-retry", P: "P1", Where: "x", Title: "blocker", Class: model.FindingBlocker},
		"f3": {ID: "f3", Unit: "other", P: "P2", Where: "y", Title: "elsewhere", Class: model.FindingFollowup},
	}
	st.Overrides = []state.Override{
		{Subject: model.UnitSubject("web-copy"), Gate: "board", Result: model.UNKNOWN, Actor: "tester", At: "2026-11-12T01:00:00Z", Reason: "reviewer down"},
		{Subject: model.UnitSubject("not-aboard"), Gate: "board", Result: model.FAIL, Reason: "x"},
		{Subject: model.TrainSubject("train/0.2.0"), Gate: "dispatch", Result: model.FAIL, Actor: "tester", At: "2026-11-12T02:00:00Z", Reason: "hotfix"},
	}
	body := Body{Train: tr, Tip: tip, Prog: "gtrain",
		Surface:   review.ComputeSurface(tr, []policy.Chokepoint{{Name: "retry-contract", Paths: []string{"orchard/retry.go"}}}),
		Followups: Followups(st, tr), Overrides: Overrides(st, tr)}.Render()
	want := `## Summary

Release train ` + "`train/0.2.0`" + ` integrating **2** independently reviewed unit(s) onto ` + "`main`" + `.

It sits on upstream sync merge ` + "`eeeeeeeeee`" + ` (upstream snapshot ` + "`ffffffffff`" + `, 2 conflict(s) resolved by hand; see ` + "`git show --remerge-diff eeeeeeeeee`" + `).

## Boarded Units & L1 Review Provenance

| Unit | Commit(s) | Summary | L1 Review |
| --- | --- | --- | --- |
| ` + "`api-retry` | `aaaaaaaaaa`, `bbbbbbbbbb` | fix(orchard): retry once | PASS (r2 `cccccccccc` via codex:gpt-example) |" + `
| ` + "`web-copy` | `dddddddddd` | feat(web): copy | OVERRIDDEN (r1 `-` via L1) |" + `

## Verification & Coupling

- **Train head**: ` + "`" + tip + "` (base `" + base + "`)" + `
- **Local train gate (` + "`gtrain check --train`" + `)**: PASSED on ` + "`1111111111`" + `
- **L2 cross-unit coupling review**: PASS — no cross-unit risk
- **Shared touchpoints**: files=1, dirs=1, contracts=retry-contract
- **Review scope**: L1 covers individual changes. L2 covers interactions between units.

## Follow-up Findings

- ` + "`api-retry` P2 `orchard/retry.go:9`: log the attempt" + `
- ` + "`web-copy` P3 `ui/seed/a.ts:4`: rename later" + `

## Gate Overrides

- **board** gate on ` + "`unit:web-copy`" + ` passed despite UNKNOWN by tester at 2026-11-12T01:00:00Z: reviewer down
- **dispatch** gate on ` + "`train:train/0.2.0`" + ` passed despite FAIL by tester at 2026-11-12T02:00:00Z: hotfix

## Merge Strategy

Merge with a **merge commit** only. Rebase or squash would drop the upstream parent of the sync merge, which the next upstream sync needs as its merge base.
`
	if body != want {
		t.Fatalf("body mismatch\n--- got\n%s\n--- want\n%s", body, want)
	}

	tr.Sync, tr.CheckedSHA = nil, base
	b2 := Body{Train: tr, Tip: tip, Prog: "train"}.Render()
	for _, s := range []string{
		"**Local train gate (`train check --train`)**: NOT PASSED on `1111111111` (last pass `2222222222`)",
		"Use **rebase merge** or **merge commit** (do not squash multi-unit trains)",
	} {
		if !strings.Contains(b2, s) {
			t.Fatalf("missing %q in\n%s", s, b2)
		}
	}
	if strings.Contains(b2, "Follow-up") || strings.Contains(b2, "Gate Overrides") || strings.Contains(b2, "upstream sync merge") {
		t.Fatalf("empty sections rendered:\n%s", b2)
	}
	tr.CheckedSHA, tr.Coupling = "", state.Coupling{}
	if b3 := (Body{Train: tr, Tip: tip, Prog: "train"}).Render(); !strings.Contains(b3, "NOT RUN on `1111111111`") || !strings.Contains(b3, "PENDING — -") {
		t.Fatalf("unchecked train:\n%s", b3)
	}
}

func TestAttribute(t *testing.T) {
	sc := &policy.Default().Scopes
	tr := &state.Train{Units: []model.TrainUnit{
		{Name: "orchardCheck", Files: []string{"orchard/a.go", "docs/x.md"}},
		{Name: "web", Files: []string{"web/b.ts"}},
		{Name: "both", Files: []string{"orchard/c.go", "web/d.ts"}},
	}}
	snap := forge.Snapshot{
		Checks: []forge.Check{
			{Name: "web / e2e", Bucket: forge.BucketFail},
			{Name: "Docs Lint", Bucket: forge.BucketFail},
			{Name: "orchard-test", Bucket: forge.BucketPass},
			{Name: "ci", Bucket: forge.BucketPending},
		},
		Comments: []forge.Comment{{Author: "bob", Path: "web/b.ts", Line: 3}, {Author: "bob", Path: "nowhere"}},
	}
	sus, un := Attribute(tr, snap, sc)
	wantSus := []Suspect{{Unit: "web", Reasons: []string{"review comment on `web/b.ts:3` by @bob"}}}
	wantUn := []Unattributed{{Check: "web / e2e", Candidates: []string{"web", "both"}}, {Check: "Docs Lint", Candidates: []string{}}}
	if !reflect.DeepEqual(sus, wantSus) || !reflect.DeepEqual(un, wantUn) {
		t.Fatalf("got %+v / %+v", sus, un)
	}
	tr.Units = tr.Units[:2]
	sus, un = Attribute(tr, forge.Snapshot{Checks: snap.Checks[:1]}, sc)
	if len(un) != 0 || len(sus) != 1 || sus[0].Reasons[0] != "failed check 'web / e2e' maps only to this unit's scope" {
		t.Fatalf("single owner: %+v %+v", sus, un)
	}
	if s, u := Attribute(nil, snap, sc); len(s) != 0 || len(u) != 0 || s == nil {
		t.Fatal("no train: empty, non-nil lists (JSON [] in the legacy format)")
	}
}

func TestBlockersAndResult(t *testing.T) {
	head := "abcdef0123456789"
	green := forge.Snapshot{State: "OPEN", HeadSHA: head, Mergeable: "true", Checks: []forge.Check{{Name: "ci", Bucket: forge.BucketPass}}}
	for _, tc := range []struct {
		name     string
		mod      func(*forge.Snapshot)
		local    string
		blockers []string
		result   model.Result
	}{
		{"green", func(*forge.Snapshot) {}, head, nil, model.PASS},
		{"merged", func(s *forge.Snapshot) { s.State = "MERGED" }, "", []string{"PR state is MERGED (not OPEN)"}, model.PASS},
		{"closed", func(s *forge.Snapshot) { s.State = "CLOSED" }, "", []string{"PR state is CLOSED (not OPEN)"}, model.FAIL},
		{"behind local", func(*forge.Snapshot) {}, "9999999999ff", []string{"remote PR head abcdef0123 != local train 9999999999 (run `gtrain dispatch`)"}, model.PASS},
		{"conflicts", func(s *forge.Snapshot) { s.Mergeable = "CONFLICTING" }, "", []string{"PR has merge conflicts with target base (run `gtrain restack` + `gtrain dispatch`)"}, model.FAIL},
		{"failing and pending", func(s *forge.Snapshot) {
			s.Checks = []forge.Check{{Name: "a", Bucket: forge.BucketFail}, {Name: "b", Bucket: forge.BucketPending}}
		}, "", []string{"1 failing CI check(s): a", "1 pending CI check(s): b"}, model.FAIL},
		{"pending only", func(s *forge.Snapshot) { s.Checks = []forge.Check{{Name: "b", Bucket: forge.BucketPending}} }, "", []string{"1 pending CI check(s): b"}, model.UNKNOWN},
		{"no checks", func(s *forge.Snapshot) { s.Checks = nil }, "", []string{"no CI checks reported on abcdef0123"}, model.UNKNOWN},
		{"changes requested then approved", func(s *forge.Snapshot) {
			s.Reviews = []forge.Review{{Author: "a", State: "CHANGES_REQUESTED"}, {Author: "b", State: "CHANGES_REQUESTED"}, {Author: "a", State: "COMMENTED"}, {Author: "b", State: "APPROVED"}}
		}, "", []string{"changes requested by: a"}, model.FAIL},
		{"review decision", func(s *forge.Snapshot) { s.ReviewDecision = "CHANGES_REQUESTED" }, "", []string{"changes requested by: reviewer"}, model.FAIL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := green
			s.Checks = append([]forge.Check(nil), green.Checks...)
			tc.mod(&s)
			if got := Blockers(s, tc.local, "gtrain"); !reflect.DeepEqual(got, tc.blockers) {
				t.Fatalf("blockers %q, want %q", got, tc.blockers)
			}
			if got, problems := Result(s); got != tc.result || (got == model.PASS) != (len(problems) == 0) {
				t.Fatalf("result %s %q, want %s", got, problems, tc.result)
			}
		})
	}
}

func TestObservationApprovalsAndConfirmed(t *testing.T) {
	head := "abc"
	snap := forge.Snapshot{Number: 4, State: "OPEN", HeadSHA: head, Checks: []forge.Check{{Name: "ci", Bucket: forge.BucketPass, State: "success"}},
		Reviews: []forge.Review{
			{Author: "alice", State: "APPROVED", Commit: head},
			{Author: "bob", State: "APPROVED", Commit: "old"},
			{Author: "ci[bot]", State: "APPROVED", Bot: true},
			{Author: "carol", State: "APPROVED"},
			{Author: "carol", State: "DISMISSED"},
			{Author: "dave", State: "APPROVED"},
			{Author: "dave", State: "COMMENTED"},
		}}
	var got []string
	for _, r := range Approvals(snap, head) {
		got = append(got, r.Author)
	}
	if !reflect.DeepEqual(got, []string{"alice"}) {
		t.Fatalf("approvals %v (bot, stale-head, unbound and dismissed approvals do not count)", got)
	}
	if Approvals(snap, "") != nil {
		t.Fatal("no head, no approvals")
	}
	o := Observation(snap)
	if o.Result != model.PASS || len(o.Checks) != 1 || len(o.Reviews) != 7 || !o.Reviews[2].Bot {
		t.Fatalf("observation %+v", o)
	}
	if SameObservation(nil, o) {
		t.Fatal("nothing recorded yet")
	}
	prev := &state.CIState{CIObserved: o}
	prev.CIObserved.Meta = model.Meta{}
	prev.CIObserved.Receipt = "r1"
	if !SameObservation(prev, o) {
		t.Fatal("same observation with a receipt id")
	}
	snap.Checks[0].Bucket = forge.BucketFail
	if SameObservation(prev, Observation(snap)) {
		t.Fatal("a changed check is new")
	}
	tr := &state.Train{HumanConfirmed: []state.HumanConfirmation{{HumanConfirmed: model.HumanConfirmed{Source: "pr-approval", Login: "alice", Head: head}}}}
	if !Confirmed(tr, "pr-approval", "alice", head) || Confirmed(tr, "pr-approval", "alice", "other") || Confirmed(tr, "tty", "alice", head) {
		t.Fatal("Confirmed")
	}
	if FindPR([]forge.PR{{Number: 3, Head: "x"}, {Number: 5, Head: "train/1"}}, "train/1") != 5 || FindPR(nil, "x") != 0 {
		t.Fatal("FindPR")
	}
}

func TestPromote(t *testing.T) {
	mk := func(active string, trains ...*state.Train) *state.State {
		st := state.New()
		st.ActiveTrain = active
		for _, tr := range trains {
			st.Trains[tr.Branch] = tr
		}
		return st
	}
	parent := &state.Train{Branch: "train/1", Base: "origin/main"}
	child := &state.Train{Branch: "train/2", Base: "origin/main", ParentTrain: "train/1"}
	other := &state.Train{Branch: "train/0", Base: "origin/main"}
	landed := &state.Train{Branch: "train/00", Status: state.TrainLanded}

	if p := Promote(mk("train/1", parent, child, other), "train/1", "origin/main"); p != (Promotion{Child: "train/2", ChildBase: "origin/main", Activate: true, Active: "train/2"}) {
		t.Fatalf("active parent: %+v", p)
	}
	if p := Promote(mk("train/0", parent, child, other), "train/1", "origin/main"); p != (Promotion{Child: "train/2", ChildBase: "origin/main"}) {
		t.Fatalf("unrelated active train is kept: %+v", p)
	}
	if p := Promote(mk("", parent, other, landed), "train/1", "origin/release"); p != (Promotion{ChildBase: "origin/release", Activate: true, Active: "train/0"}) {
		t.Fatalf("fallback to first unlanded: %+v", p)
	}
	if p := Promote(mk("train/1", parent, landed), "train/1", "origin/main"); p != (Promotion{ChildBase: "origin/main", Activate: true}) {
		t.Fatalf("nothing left clears it: %+v", p)
	}
}

func TestPruneLogs(t *testing.T) {
	dir := t.TempDir()
	day := func(n int) time.Time { return time.Date(2026, 11, n, 12, 0, 0, 0, time.UTC) }
	st := state.New()
	for i, b := range []string{"train/0.7.1", "train/0.7.2", "train/0.7.3", "train/0.7.4"} {
		st.Trains[b] = &state.Train{Branch: b, Status: state.TrainLanded, CreatedAt: day(i + 2).Format(time.RFC3339)}
	}
	st.Trains["train/0.7.4"].Status = state.TrainAssembling // landing now
	st.Units = map[string]*state.Unit{"slow-unit": {Name: "slow-unit", Status: state.UnitOpen}, "gone": {Name: "gone", Status: state.UnitLanded}}

	write := func(rel string, mod time.Time) string {
		p := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("log\n"), 0o644)
		os.Chtimes(p, mod, mod)
		return p
	}
	oldUnit := write("unit-gone-20261101.log", day(1))
	oldTrain := write("checks/train-0.7.1-20261101.log", day(1))
	keptName := write("train-0.7.3-20261101.log", day(1))         // names a kept train
	openUnit := write("review-slow-unit-r2-20261101.log", day(1)) // names an unlanded unit
	recent := write("unit-gone-20261110.log", day(10))
	prefix := write("unit-gone2-20261101.log", day(1)) // "gone2" is not "gone": still old, removed

	p, err := PruneLogs(dir, st, "train/0.7.4", 2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.KeptTrains, []string{"train/0.7.3", "train/0.7.4"}) || p.Files != 3 || p.Bytes != 12 {
		t.Fatalf("pruned %+v", p)
	}
	for path, gone := range map[string]bool{oldUnit: true, oldTrain: true, prefix: true, keptName: false, openUnit: false, recent: false} {
		if _, err := os.Stat(path); os.IsNotExist(err) != gone {
			t.Errorf("%s: removed=%v, want %v", path, os.IsNotExist(err), gone)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "checks")); !os.IsNotExist(err) {
		t.Error("empty directory kept")
	}

	write("unit-gone-20261101.log", day(1))
	st.Trains["train/0.2.0"] = &state.Train{Branch: "train/0.2.0", Status: state.TrainAssembling} // kept, start unknown
	if p, err := PruneLogs(dir, st, "train/0.7.4", 2); err != nil || p.Files != 0 {
		t.Fatalf("a kept train with an unknown start time must keep everything: %+v %v", p, err)
	}
	if p, err := PruneLogs(filepath.Join(dir, "missing"), st, "train/0.7.4", 5); err != nil || p.Files != 0 {
		t.Fatalf("missing dir: %+v %v", p, err)
	}
}
