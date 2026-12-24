package rules

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

var tags = []string{"data-loss", "permission", "crash", "purpose"}

func blocker(p, where, cat string, real bool) model.FindingItem {
	return model.FindingItem{P: p, Where: where, Title: "t " + where, Trigger: "when x", Repro: "go test ./x -run T", Category: cat, RealPath: real}
}

func TestClassify(t *testing.T) {
	legacy := model.FindingItem{P: "P1", Where: "a.go:3", Title: "parser too broad"}
	noRepro := blocker("P1", "a.go:3", "crash", true)
	noRepro.Repro = ""
	cases := []struct {
		name    string
		f       model.FindingItem
		limited bool
		want    string
	}{
		{"legacy line", legacy, false, model.FindingSuggestion},
		{"full blocker", blocker("P1", "a.go:3", "purpose", false), false, model.FindingBlocker},
		{"P0 with column", blocker("P0", "`a/b.go:3:7`", "data-loss", false), false, model.FindingBlocker},
		{"P2 is advice", blocker("P2", "a.go:3", "crash", true), false, model.FindingSuggestion},
		{"no repro", noRepro, false, model.FindingSuggestion},
		{"no line", blocker("P1", "a.go", "crash", true), false, model.FindingSuggestion},
		{"unknown category", blocker("P1", "a.go:3", "style", true), false, model.FindingSuggestion},
		{"after budget: purpose", blocker("P1", "a.go:3", "purpose", true), true, model.FindingFollowup},
		{"after budget: crash off the real path", blocker("P1", "a.go:3", "crash", false), true, model.FindingFollowup},
		{"after budget: real-path crash", blocker("P1", "a.go:3", "crash", true), true, model.FindingBlocker},
		{"after budget: advice stays advice", legacy, true, model.FindingSuggestion},
	}
	for _, c := range cases {
		if got := Classify(c.f, tags, c.limited); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestConvergePriorBlockers(t *testing.T) {
	prior := []state.Finding{
		{ID: "f1", P: "P1", Where: "a.go:1", Repro: "go test ./a", Category: "crash", RealPath: true},
		{ID: "f2", P: "P1", Where: "b.go:2", Repro: "go test ./b", Category: "purpose"},
		{ID: "f3", P: "P0", Where: "c.go:3", Category: "permission", RealPath: true},
	}
	marks := []model.PriorMark{{Finding: "f1", Status: model.PriorFixed}, {Finding: "f2", Status: model.PriorRefuted}}
	cases := []struct {
		name     string
		verdict  string
		marks    []model.PriorMark
		items    []model.FindingItem
		head     int
		want     model.Result
		resolved string // finding:resolution:regression,...
		open     int
		raised   string // classes
	}{
		{"blocking round keeps unmarked", model.VerdictBlock, marks, nil, 2, model.FAIL, "f1:fixed:go test ./a,f2:refuted:", 1, ""},
		{"passing round closes unmarked", model.VerdictPass, marks, nil, 2, model.PASS, "f1:fixed:go test ./a,f2:refuted:,f3:passed:", 0, ""},
		{"explicit open keeps it under a pass", model.VerdictPass, []model.PriorMark{{Finding: "f3", Status: model.PriorOpen}}, nil, 2, model.FAIL, "f1:passed:go test ./a,f2:passed:go test ./b", 1, ""},
		{"repeat of an open blocker is not raised twice", model.VerdictBlock, marks, []model.FindingItem{blocker("P0", "c.go:3", "permission", true), {P: "P3", Where: "d.go:4", Title: "nit"}}, 2, model.FAIL, "f1:fixed:go test ./a,f2:refuted:", 1, "suggestion"},
		{"incomplete derives nothing", model.VerdictIncomplete, marks, nil, 2, model.UNKNOWN, "", 0, ""},
	}
	for _, c := range cases {
		out := Converge(ConvergeInput{Verdict: c.verdict, Items: c.items, Prior: c.marks, Open: prior, Head: c.head, MaxHeads: 3, Tags: tags})
		var res, raised []string
		for _, r := range out.Resolved {
			res = append(res, r.Finding+":"+r.Resolution+":"+r.Regression)
		}
		for _, r := range out.Raised {
			raised = append(raised, r.Class)
		}
		if out.Result != c.want || strings.Join(res, ",") != c.resolved || len(out.Open) != c.open || strings.Join(raised, ",") != c.raised {
			t.Errorf("%s: result %s resolved %v open %d raised %v", c.name, out.Result, res, len(out.Open), raised)
		}
	}
}

// reviewRound is one review in a simulated history.
type reviewRound struct {
	verdict string
	items   []model.FindingItem
	prior   map[string]string // where of an open blocker -> PRIOR status
}

type roundOutcome struct {
	open, followups, suggestions int
	exhausted                    bool
	l1                           model.Result
	autoNext                     bool // would `check` start an automatic L1 for a new head?
	regressions                  int
}

// simulate commits the rounds as review.finished events of distinct heads
// through the version-1 rules and reports the state after each round.
func simulate(t *testing.T, rounds []reviewRound) []roundOutcome {
	t.Helper()
	withRules(t, Rule{ID: RuleReviewConvergence, Since: 1, Derive: deriveReviewConvergence})
	pol := policy.Default()
	l, err := ledger.Open(filepath.Join(t.TempDir(), "train"))
	if err != nil {
		t.Fatal(err)
	}
	subj := model.UnitSubject("seedRule")
	created := model.MustNew(subj, model.UnitCreated{Branch: "unit/seedRule", Worktree: "/w/seedRule", ForkPoint: "aaaaaaa"})
	created.Actor = "agent:claude-0000aaaa"
	if _, err := Commit(l, created, pol); err != nil {
		t.Fatal(err)
	}
	var out []roundOutcome
	exhaustions := 0
	for i, r := range rounds {
		st, err := l.State()
		if err != nil {
			t.Fatal(err)
		}
		var marks []model.PriorMark
		for _, f := range st.OpenBlockers("seedRule") {
			if s, ok := r.prior[f.Where]; ok {
				marks = append(marks, model.PriorMark{Finding: f.ID, Status: s})
			}
		}
		sha := fmt.Sprintf("%040x", i+1)
		content := fmt.Sprintf("%040x", 0xc0de0+i)
		ev := model.MustNew(subj, model.ReviewFinished{Level: model.ReviewL1, Round: i + 1, SHA: sha, Verdict: r.verdict,
			Reviewer: "codex:gpt-example", Items: r.items, Prior: marks, ReportPath: "/r/" + sha})
		ev.Actor, ev.Content = "agent:codex-1111bbbb", content
		c, err := Commit(l, ev, pol)
		if err != nil {
			t.Fatalf("round %d: %v", i+1, err)
		}
		for _, d := range c.Events[0].Derived {
			if d.Type == model.TypeBudgetExhausted {
				exhaustions++
			}
		}
		s := c.State
		u := s.Units["seedRule"]
		next := fmt.Sprintf("%040x", 0xf000+i)
		out = append(out, roundOutcome{
			open:        len(s.OpenBlockers("seedRule")),
			followups:   len(s.FindingsOf("seedRule", model.FindingFollowup, "")),
			suggestions: len(s.FindingsOf("seedRule", model.FindingSuggestion, "")),
			exhausted:   u.Exhausted[model.BudgetReviewHeads] != "",
			l1:          s.L1Status("seedRule", content, nil),
			autoNext:    !HeadBudgetSpent(u, next, pol),
			regressions: len(s.RegressionChecks("seedRule")),
		})
	}
	if exhaustions > 1 {
		t.Fatalf("budget.exhausted emitted %d times", exhaustions)
	}
	return out
}

// A recurring issue tests how the review budget affects later rounds.
const seedRule = "garden/plant.go:7"

func p1s(round, n int, withSeedRule bool, structured bool) []model.FindingItem {
	var out []model.FindingItem
	add := func(where, cat string, real bool) {
		f := model.FindingItem{P: "P1", Where: where, Title: "finding at " + where}
		if structured {
			f = blocker("P1", where, cat, real)
		}
		out = append(out, f)
	}
	if withSeedRule {
		add(seedRule, "purpose", true)
		n--
	}
	for i := 1; i <= n; i++ {
		add(fmt.Sprintf("r%d/f%d.go:%d", round, i, i), "purpose", false)
	}
	return out
}

func TestRecurringFindingAcrossBudgetBoundary(t *testing.T) {
	// Legacy format: FINDING lines without trigger, repro or
	// category. Under version 1 none of them blocks, so the first review
	// already leaves the unit free to board with four suggestions.
	var legacy []reviewRound
	for i, n := range []int{4, 3, 4, 2, 1, 2, 0} {
		v := model.VerdictBlock
		if n == 0 {
			v = model.VerdictPass
		}
		recurs := i == 0 || i == 1 || i == 2 || i == 4
		legacy = append(legacy, reviewRound{verdict: v, items: p1s(i+1, n, recurs, false)})
	}
	got := simulate(t, legacy)
	if g := got[0]; g.open != 0 || g.l1 != model.PASS || g.suggestions != 4 || g.exhausted {
		t.Fatalf("legacy round 1: %+v", g)
	}

	// With the evidence the new prompt asks for. Round 1 also has a crash on
	// a real path (c1) that survives until round 4; every round fixes the
	// rest of the prior blockers except the seedRule finding, which the
	// reviewer keeps open and repeats.
	crash := blocker("P1", "garden/basket.go:11", "crash", true)
	keep := map[string]string{seedRule: model.PriorOpen, crash.Where: model.PriorOpen}
	r1 := append(p1s(1, 3, true, true), crash)
	r2 := append(p1s(2, 2, true, true), crash)
	r3 := append(p1s(3, 3, true, true), crash)
	rounds := []reviewRound{
		{model.VerdictBlock, r1, nil},
		{model.VerdictBlock, r2, withFixed(keep, r1)},
		{model.VerdictBlock, r3, withFixed(keep, r2)},
		{model.VerdictBlock, p1s(4, 2, false, true), map[string]string{crash.Where: model.PriorFixed}},
		{model.VerdictBlock, p1s(5, 1, true, true), nil},
		{model.VerdictBlock, p1s(6, 2, false, true), nil},
		{model.VerdictPass, nil, nil},
	}
	got = simulate(t, rounds)
	want := []roundOutcome{
		{open: 4, l1: model.FAIL, autoNext: true},
		// Round 2 fixes two of round 1's blockers; their repros become
		// regression checks.
		{open: 3, l1: model.FAIL, autoNext: true, regressions: 2},
		// Third head: the budget is spent. SeedRule, x1 and x2 (purpose)
		// become follow-ups; only the real-path crash still blocks, and no
		// automatic L1 starts for a fourth head. Version 1 stops here.
		{open: 1, followups: 3, exhausted: true, l1: model.FAIL, regressions: 3},
		// A manual fourth review: the crash is fixed and its repro becomes a
		// regression check; new purpose findings are follow-ups at once.
		{open: 0, followups: 5, exhausted: true, l1: model.PASS, regressions: 4},
		{open: 0, followups: 6, exhausted: true, l1: model.PASS, regressions: 4},
		{open: 0, followups: 8, exhausted: true, l1: model.PASS, regressions: 4},
		{open: 0, followups: 8, exhausted: true, l1: model.PASS, regressions: 4},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("round %d: %+v, want %+v", i+1, got[i], want[i])
		}
	}
}

// withFixed marks every blocker of the previous round fixed except keep's.
func withFixed(keep map[string]string, prev []model.FindingItem) map[string]string {
	m := map[string]string{}
	for _, f := range prev {
		m[f.Where] = model.PriorFixed
	}
	for w, s := range keep {
		m[w] = s
	}
	return m
}

func TestReviewNotesAndOwner(t *testing.T) {
	withRules(t, Rule{ID: RuleReviewConvergence, Since: 1, Derive: deriveReviewConvergence})
	pol := policy.Default()
	l, _ := ledger.Open(filepath.Join(t.TempDir(), "train"))
	subj := model.UnitSubject("u1")
	created := model.MustNew(subj, model.UnitCreated{Branch: "unit/u1", ForkPoint: "aaaaaaa"})
	created.Actor = "agent:claude-0000aaaa"
	commit := func(verdict string, content string, items ...model.FindingItem) *ledger.Commit {
		t.Helper()
		ev := model.MustNew(subj, model.ReviewFinished{Level: model.ReviewL1, SHA: "bbbbbbbbbbbb", Verdict: verdict, Reviewer: "codex:gpt-example", Items: items, ReportPath: "/r.md"})
		ev.Actor, ev.Content = "agent:codex-1111bbbb", content
		c, err := Commit(l, ev, pol)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if _, err := Commit(l, created, pol); err != nil {
		t.Fatal(err)
	}
	if UnitOwner(mustUnit(t, l, "u1")) != "agent:claude-0000aaaa" {
		t.Fatal("owner from the spawn contact")
	}
	c := commit(model.VerdictBlock, "1111111", blocker("P1", "a.go:1", "crash", true), model.FindingItem{P: "P2", Where: "b.go:2", Title: "nit"})
	u := c.State.Units["u1"]
	if len(u.Notes) != 1 || u.Notes[0].By != "review:codex:gpt-example" ||
		u.Notes[0].Text != "L1 review of bbbbbbbbbb: BLOCK\n  P1 a.go:1 — t a.go:1\n  full report: /r.md" {
		t.Fatalf("note: %+v", u.Notes)
	}
	// The next BLOCK leaves a.go:1 unmarked, so it stays open; its own
	// finding has no evidence and is only a suggestion. The new note
	// supersedes the old one.
	c = commit(model.VerdictBlock, "2222222", model.FindingItem{P: "P1", Where: "c.go:3", Title: "no evidence"})
	u = c.State.Units["u1"]
	if len(u.Notes) != 2 || u.Notes[0].Closed == nil || u.Notes[0].Closed.Reason != model.NoteSuperseded || u.Notes[1].Closed != nil {
		t.Fatalf("superseded: %+v", u.Notes)
	}
	if c.State.L1Status("u1", "2222222", nil) != model.FAIL {
		t.Fatal("unmarked blocker under a BLOCK must stay open")
	}
	// A passing round closes it and posts nothing.
	c = commit(model.VerdictPass, "3333333")
	u = c.State.Units["u1"]
	if len(u.Notes) != 2 || u.Notes[1].Closed == nil || c.State.L1Status("u1", "3333333", nil) != model.PASS || c.State.L1Status("u1", "4444444", nil) != model.UNKNOWN {
		t.Fatalf("pass closes it; other content is unknown: %+v", u.Notes)
	}
	// A BLOCK whose findings are all suggestions does not block.
	c = commit(model.VerdictBlock, "5555555", model.FindingItem{P: "P0", Where: "d.go:1", Title: "no evidence"})
	if c.State.L1Status("u1", "5555555", nil) != model.PASS || len(c.State.Units["u1"].Notes) != 2 {
		t.Fatal("suggestions must not block")
	}
}

// The L2 review of a train converges under the same rules as L1: findings
// belong to the train, a later round accounts for the open ones, and at
// the last budgeted content the non-critical ones become follow-ups.
// l2Blocker is a finding with everything an L2 blocker needs.
func l2Blocker(p, where, cat string) model.FindingItem {
	f := blocker(p, where, cat, true)
	f.Introduced = "new"
	return f
}

// l2Ledger is a ledger with train/1 started by a person and a function that
// commits an L2 review of it under the convergence rule.
func l2Ledger(t *testing.T) (*ledger.Ledger, func(p model.ReviewFinished, content string) *ledger.Commit) {
	t.Helper()
	withRules(t, Rule{ID: RuleReviewConvergence, Since: 1, Derive: deriveReviewConvergence})
	pol := policy.Default()
	l, _ := ledger.Open(filepath.Join(t.TempDir(), "train"))
	subj := model.TrainSubject("train/1")
	started := model.MustNew(subj, model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"})
	started.Actor = "agent:claude-0000aaaa"
	if _, err := Commit(l, started, pol); err != nil {
		t.Fatal(err)
	}
	return l, func(p model.ReviewFinished, content string) *ledger.Commit {
		t.Helper()
		p.Level, p.SHA, p.Converges = model.ReviewL2, "bbbbbbbbbbbb", true
		ev := model.MustNew(subj, p)
		ev.Actor, ev.Content = "agent:codex-1111bbbb", content
		c, err := Commit(l, ev, pol)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
}

// What an L2 blocker needs beyond L1's evidence: a real path, introduced by
// the train, and a review that does not end in PASS.
func TestL2BlockerEvidence(t *testing.T) {
	offPath, noOrigin, existing := l2Blocker("P1", "a.go:1", "crash"), l2Blocker("P1", "b.go:2", "crash"), l2Blocker("P1", "c.go:3", "crash")
	offPath.RealPath, noOrigin.Introduced, existing.Introduced = false, "", "pre_existing"
	for _, tc := range []struct {
		name    string
		verdict string
		item    model.FindingItem
		want    string
	}{
		{"full evidence", model.VerdictBlock, l2Blocker("P1", "d.go:4", "purpose"), model.FindingBlocker},
		{"not on a real path", model.VerdictBlock, offPath, model.FindingSuggestion},
		{"origin not stated", model.VerdictBlock, noOrigin, model.FindingSuggestion},
		{"pre-existing", model.VerdictBlock, existing, model.FindingSuggestion},
		{"in a review that passes", model.VerdictPass, l2Blocker("P1", "d.go:4", "purpose"), model.FindingSuggestion},
	} {
		c := Converge(ConvergeInput{Verdict: tc.verdict, Items: []model.FindingItem{tc.item}, Head: 1, MaxHeads: 3, Tags: tags, L2: true})
		if len(c.Raised) != 1 || c.Raised[0].Class != tc.want {
			t.Errorf("%s: %+v, want %s", tc.name, c.Raised, tc.want)
		}
	}
	// L1 keeps its own rule: the same findings block there.
	for _, it := range []model.FindingItem{offPath, noOrigin} {
		if c := Converge(ConvergeInput{Verdict: model.VerdictPass, Items: []model.FindingItem{it}, Head: 1, MaxHeads: 3, Tags: tags}); c.Raised[0].Class != model.FindingBlocker {
			t.Errorf("L1 classification changed: %+v", c.Raised)
		}
	}
}

// An L2 review recorded before the rule covered L2 keeps its verdict and
// derives nothing, also when it carries Items: the fold and a replay under
// the same rule set leave such a ledger as it was.
func TestL2ReviewBeforeTheRuleStandsAsRecorded(t *testing.T) {
	withRules(t, Rule{ID: RuleReviewConvergence, Since: 1, Derive: deriveReviewConvergence})
	subj := model.TrainSubject("train/1")
	start := model.MustNew(subj, model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"})
	old := model.MustNew(subj, model.ReviewFinished{Level: model.ReviewL2, SHA: "bbbbbbbbbbbb", Verdict: model.VerdictBlock,
		Items: []model.FindingItem{{P: "P1", Where: "x/a.go:1", Title: "legacy finding"}}})
	for i, ev := range []*model.Event{&start, &old} {
		ev.ID, ev.Seq, ev.Actor, ev.Rules = model.NewID(), int64(i+1), "agent:claude-0000aaaa", 1
	}
	old.Content = "1111111"
	events := []model.Event{start, old}
	st, err := state.Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	tr := st.Train("train/1")
	if st.L2Status(tr) != model.FAIL || tr.Coupling.Accounted || len(tr.CouplingHeads) != 0 {
		t.Fatalf("legacy BLOCK: %s %+v", st.L2Status(tr), tr.Coupling)
	}
	// It is still the review the next round continues from, as no round.
	if prev := tr.CouplingPrev; prev == nil || prev.Event != old.ID || prev.Round != 0 {
		t.Fatalf("legacy BLOCK as the previous review: %+v", prev)
	}
	d, err := Replay(events, 1, policy.Default())
	if err != nil || !d.Empty() {
		t.Fatalf("a replay under the same rule set changed the history: %+v, %v", d, err)
	}
}

// At the last budgeted content a real-path crash is not lost behind an
// open purpose blocker at the same place.
func TestL2KeepsACrashAtThePlaceOfAnotherBlocker(t *testing.T) {
	_, commit := l2Ledger(t)
	commit(model.ReviewFinished{Verdict: model.VerdictBlock, Items: []model.FindingItem{l2Blocker("P1", "x/a.go:1", "purpose")}}, "1111111")
	commit(model.ReviewFinished{Verdict: model.VerdictBlock}, "2222222")
	crash := l2Blocker("P1", "x/a.go:1", "crash")
	crash.Trigger = "both callbacks enter before initialization"
	c := commit(model.ReviewFinished{Verdict: model.VerdictBlock, Items: []model.FindingItem{crash, l2Blocker("P1", "x/a.go:1", "purpose")}}, "3333333")
	open := c.State.OpenTrainBlockers("train/1")
	follow := c.State.TrainFindings("train/1", model.FindingFollowup, "open")
	if len(open) != 1 || open[0].Category != "crash" || len(follow) != 1 || follow[0].Category != "purpose" {
		t.Fatalf("open %+v, follow-ups %+v", open, follow)
	}
}

// A train that returns to an earlier content does not get its budget back,
// and before the train is sealed the budget goes to whoever asked.
func TestL2BudgetCountsContentsAndNamesAnOwner(t *testing.T) {
	_, commit := l2Ledger(t)
	for _, tree := range []string{"1111111", "2222222", "3333333"} {
		if c := commit(model.ReviewFinished{Verdict: model.VerdictPass}, tree); len(c.State.Train("train/1").Exhausted) != 0 {
			t.Fatalf("a passing review spends a head, not the budget: %+v", c.State.Train("train/1").Exhausted)
		}
	}
	c := commit(model.ReviewFinished{Verdict: model.VerdictBlock, Items: []model.FindingItem{l2Blocker("P1", "x/a.go:1", "purpose")}}, "1111111")
	tr := c.State.Train("train/1")
	if c.State.L2Status(tr) != model.PASS || len(c.State.TrainFindings("train/1", model.FindingFollowup, "open")) != 1 {
		t.Fatalf("the earlier content reactivated the spent budget: %s", c.State.L2Status(tr))
	}
	b := c.State.Budgets[tr.Exhausted[model.BudgetCouplingHeads]]
	if b == nil || b.Owner != "agent:codex-1111bbbb" || b.Used != 3 || b.Limit != 3 {
		t.Fatalf("budget of an unsealed train: %+v", b)
	}
}

func TestL2ReviewConverges(t *testing.T) {
	withRules(t, Rule{ID: RuleReviewConvergence, Since: 1, Derive: deriveReviewConvergence})
	pol := policy.Default()
	if pol.Review.L2.MaxHeads != 3 {
		t.Fatalf("review.l2.max_heads default: %d", pol.Review.L2.MaxHeads)
	}
	l, _ := ledger.Open(filepath.Join(t.TempDir(), "train"))
	subj := model.TrainSubject("train/1")
	for _, ev := range []model.Event{
		model.MustNew(subj, model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"}),
		model.MustNew(subj, model.TrainSealed{}),
	} {
		ev.Actor = "agent:claude-0000aaaa"
		if _, err := Commit(l, ev, pol); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(p model.ReviewFinished, content string) *ledger.Commit {
		t.Helper()
		p.Level, p.SHA, p.Reviewer, p.ReportPath, p.Converges = model.ReviewL2, "bbbbbbbbbbbb", "codex:gpt-6.2-sol", "/r.md", true
		ev := model.MustNew(subj, p)
		ev.Actor, ev.Content = "agent:codex-1111bbbb", content
		c, err := Commit(l, ev, pol)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	derived := func(c *ledger.Commit, typ string) (out []model.Event) {
		for _, d := range c.Events[0].Derived {
			if d.Type == typ {
				out = append(out, d)
			}
		}
		return out
	}
	train := func(c *ledger.Commit) *state.Train { return c.State.Train("train/1") }

	// Round 1: a blocker and a remark without evidence.
	c := commit(model.ReviewFinished{Verdict: model.VerdictBlock, Items: []model.FindingItem{
		l2Blocker("P1", "a.go:1", "purpose"), {P: "P1", Where: "b.go:2", Title: "no evidence"}}}, "1111111")
	open := c.State.OpenTrainBlockers("train/1")
	if len(open) != 1 || open[0].Where != "a.go:1" || open[0].Unit != "" || open[0].Round != 1 || c.State.L2Status(train(c)) != model.FAIL {
		t.Fatalf("round 1: %+v", open)
	}
	if tr := train(c); len(tr.CouplingHeads) != 1 || tr.Coupling.Round != 1 || tr.CouplingPrev == nil || tr.CouplingPrev.Content != "1111111" {
		t.Fatalf("round 1 heads: %+v", tr)
	}
	first := open[0].ID

	// Round 2, new content: a.go:1 is fixed (an L2 repro becomes no check),
	// another blocker appears; an incomplete review in between costs nothing.
	commit(model.ReviewFinished{Verdict: model.VerdictIncomplete}, "2222222")
	c = commit(model.ReviewFinished{Verdict: model.VerdictBlock, Prior: []model.PriorMark{{Finding: first, Status: model.PriorFixed}},
		Items: []model.FindingItem{l2Blocker("P1", "c.go:3", "purpose")}}, "2222222")
	res := derived(c, model.TypeFindingResolved)
	if len(res) != 1 {
		t.Fatalf("round 2 resolved: %+v", res)
	}
	if r, _ := model.Decode[model.FindingResolved](res[0]); r.Finding != first || r.Resolution != model.ResolutionFixed || r.Regression != "" {
		t.Fatalf("round 2 resolution: %+v", r)
	}
	open = c.State.OpenTrainBlockers("train/1")
	if len(open) != 1 || open[0].Where != "c.go:3" || open[0].Round != 2 || len(train(c).CouplingHeads) != 2 || len(derived(c, model.TypeBudgetExhausted)) != 0 {
		t.Fatalf("round 2: %+v heads %v", open, train(c).CouplingHeads)
	}

	// Round 3 is the last budgeted content. The reviewer keeps c.go:3 open
	// and adds a real-path crash: the first becomes a follow-up, the crash
	// still blocks, and whoever sealed the train is told once.
	c = commit(model.ReviewFinished{Verdict: model.VerdictBlock, Prior: []model.PriorMark{{Finding: open[0].ID, Status: model.PriorOpen}},
		Items: []model.FindingItem{l2Blocker("P0", "d.go:4", "crash")}}, "3333333")
	ex := derived(c, model.TypeBudgetExhausted)
	if len(ex) != 1 {
		t.Fatalf("round 3 budget: %+v", c.Events[0].Derived)
	}
	if b, _ := model.Decode[model.BudgetExhausted](ex[0]); b.Kind != model.BudgetCouplingHeads || b.Limit != 3 || b.Used != 3 || b.Owner != "agent:claude-0000aaaa" {
		t.Fatalf("round 3 budget: %+v", b)
	}
	open = c.State.OpenTrainBlockers("train/1")
	follow := c.State.TrainFindings("train/1", model.FindingFollowup, "open")
	if len(open) != 1 || open[0].Where != "d.go:4" || len(follow) != 1 || follow[0].Where != "c.go:3" || train(c).Exhausted[model.BudgetCouplingHeads] == "" {
		t.Fatalf("round 3: open %+v follow-ups %+v", open, follow)
	}

	// Past the budget only critical findings block: a purpose finding on a
	// fourth content is a follow-up at once, and the BLOCK that carried it
	// passes once the crash is fixed. The budget is not announced again.
	c = commit(model.ReviewFinished{Verdict: model.VerdictBlock, Prior: []model.PriorMark{{Finding: open[0].ID, Status: model.PriorFixed}},
		Items: []model.FindingItem{l2Blocker("P1", "e.go:5", "purpose")}}, "4444444")
	if c.State.L2Status(train(c)) != model.PASS || len(c.State.OpenTrainBlockers("train/1")) != 0 || len(derived(c, model.TypeBudgetExhausted)) != 0 ||
		len(c.State.TrainFindings("train/1", model.FindingFollowup, "open")) != 2 {
		t.Fatalf("round 4: %+v", c.Events[0].Derived)
	}
}

// The automatic pass of a single-unit train is no review: it spends no
// head, but it closes what an earlier round left open (nothing couples).
func TestL2AutoPassSpendsNoHead(t *testing.T) {
	withRules(t, Rule{ID: RuleReviewConvergence, Since: 1, Derive: deriveReviewConvergence})
	pol := policy.Default()
	l, _ := ledger.Open(filepath.Join(t.TempDir(), "train"))
	subj := model.TrainSubject("train/1")
	started := model.MustNew(subj, model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"})
	started.Actor = "agent:claude-0000aaaa"
	if _, err := Commit(l, started, pol); err != nil {
		t.Fatal(err)
	}
	commit := func(p model.ReviewFinished, content string) *ledger.Commit {
		t.Helper()
		p.Level, p.SHA, p.Converges = model.ReviewL2, "bbbbbbbbbbbb", true
		ev := model.MustNew(subj, p)
		ev.Actor, ev.Content = "agent:codex-1111bbbb", content
		c, err := Commit(l, ev, pol)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	commit(model.ReviewFinished{Verdict: model.VerdictBlock, Items: []model.FindingItem{l2Blocker("P1", "a.go:1", "crash")}}, "1111111")
	c := commit(model.ReviewFinished{Verdict: model.VerdictPass, Auto: true}, "2222222")
	tr := c.State.Train("train/1")
	if len(tr.CouplingHeads) != 1 || tr.CouplingPrev.Content != "1111111" || tr.Coupling.Round != 0 || c.State.L2Status(tr) != model.PASS || len(c.State.OpenTrainBlockers("train/1")) != 0 {
		t.Fatalf("auto pass: %+v", tr)
	}
}

func mustUnit(t *testing.T, l *ledger.Ledger, name string) *state.Unit {
	t.Helper()
	st, err := l.State()
	if err != nil || st.Units[name] == nil {
		t.Fatalf("unit %s: %v", name, err)
	}
	return st.Units[name]
}
