package review

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

func TestParseVerdict(t *testing.T) {
	cases := []struct{ text, verdict, summary string }{
		{"Looks fine.\nVERDICT: PASS\n", "pass", "Looks fine."},
		{"Broken.\n\n**VERDICT: BLOCK**", "block", "Broken."},
		{"## VERDICT: pass", "pass", "## VERDICT: pass"}, // only lines starting with VERDICT: are skipped
		{"no verdict here", "incomplete", "no verdict here"},
		{"VERDICT: PASS\n1\n2\n3\n4\n5\n6\n7\n8", "incomplete", "1"}, // only the last 8 lines count
		{"VERDICT: BLOCK\nVERDICT: PASS", "pass", "Review completed"},
		{"", "incomplete", "Review completed"},
		{strings.Repeat("é", 300) + "\nVERDICT: PASS", "pass", strings.Repeat("é", 200)},
	}
	for _, c := range cases {
		v, s := ParseVerdict(c.text)
		if v != c.verdict || s != c.summary {
			t.Errorf("ParseVerdict(%q) = %q, %q; want %q, %q", c.text, v, s, c.verdict, c.summary)
		}
	}
}

func TestParseFindings(t *testing.T) {
	text := "prose\n" +
		"FINDING: P2 | `a.go:3` | old style title\n" +
		"- FINDING: P1 | b.go:10-12 | nil map write | category=Data loss | trigger=empty input | repro=`go test ./b -run TestNil` | real-path=yes\n" +
		"FINDING: P1 | b.go:10-12 | duplicate is dropped\n" +
		"FINDING: P0 | c.go:5 | title with = sign a=b | category=crash\n" +
		"FINDING: none\n" +
		"VERDICT: BLOCK\n"
	got := ParseFindings(text, []string{"data-loss", "permission", "crash", "purpose"}, false)
	want := []model.FindingItem{
		{P: "P0", Where: "c.go:5", Title: "title with = sign a=b", File: "c.go", Line: 5, Category: "crash"},
		{P: "P1", Where: "b.go:10-12", Title: "nil map write", File: "b.go", Line: 10, Category: model.CategoryDataLoss,
			Trigger: "empty input", Repro: "go test ./b -run TestNil", RealPath: true},
		{P: "P2", Where: "a.go:3", Title: "old style title", File: "a.go", Line: 3},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseFindings:\n got %+v\nwant %+v", got, want)
	}
	if py := LegacyFindings(got); len(py) != 3 || py[1] != (model.ReviewFinding{P: "P1", Where: "b.go:10-12", Title: "nil map write"}) {
		t.Errorf("LegacyFindings %+v", py)
	}
	if LegacyFindings(nil) == nil {
		t.Error("LegacyFindings(nil) must be an empty list, for JSON compatibility")
	}

	f, ok := ParseFinding("P1 | x.go:1 | t | category=permission | trigger=a | repro=b")
	if !ok || f.Category != "permission" || f.Repro != "b" || f.Line != 1 {
		t.Errorf("ParseFinding: %+v %v", f, ok)
	}
	if _, ok := ParseFinding("FINDING: P1 | x.go:1 | t"); !ok {
		t.Error("ParseFinding with prefix")
	}
	if _, ok := ParseFinding("P7 | x.go:1 | t"); ok {
		t.Error("ParseFinding accepted P7")
	}
}

// A repro that edits a fixture holding a FINDING line carries "| key="
// text of its own: the command is kept whole, and the fields written after
// it on the line still count.
func TestParseFindingKeepsAReproThatHoldsFieldMarks(t *testing.T) {
	inner := `sed -e 's@VERDICT: BLOCK@FINDING: P1 | r.txt:1 | other guard | category=crash | trigger=empty input | repro=test -f r/other.txt | real-path=yes\\nVERDICT: BLOCK@' e2e_test.go | go test ./internal/cli`
	for _, tc := range []struct {
		name, tail string
		want       model.FindingItem
	}{
		{"fields after the repro", " | real-path=yes | introduced=new",
			model.FindingItem{Category: "purpose", Trigger: "two repros at one place", Repro: inner, RealPath: true, Introduced: "new"}},
		{"real-path alone after the repro", " | real-path=yes",
			model.FindingItem{Category: "purpose", Trigger: "two repros at one place", Repro: inner, RealPath: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ok := ParseFinding("P1 | fold_check.go:72 | proof is overwritten | category=purpose | trigger=two repros at one place | repro=" + inner + tc.tail)
			tc.want.P, tc.want.Where, tc.want.Title, tc.want.File, tc.want.Line = "P1", "fold_check.go:72", "proof is overwritten", "fold_check.go", 72
			if !ok || !reflect.DeepEqual(f, tc.want) {
				t.Fatalf("ParseFinding:\n got %+v\nwant %+v", f, tc.want)
			}
		})
	}

	// A mark inside the command's quotes is the command's, whatever fields
	// the line itself gives and wherever it gives them.
	quoted := `grep -F 'fixture | introduced=pre_existing' fixture.txt && grep -c "a \" | introduced=new" fixture.txt`
	f, ok := ParseFinding("P1 | a.go:1 | t | repro=" + quoted + " | category=purpose | trigger=editing a fixture | real-path=yes")
	if !ok || f.Repro != quoted || f.Introduced != "" || f.Category != "purpose" || f.Trigger != "editing a fixture" || !f.RealPath {
		t.Fatalf("quoted marks: %+v %v", f, ok)
	}
	// An apostrophe in a field after the command pairs with nothing and
	// leaves the command's own quotes as they are.
	f, ok = ParseFinding("P1 | a.go:1 | t | repro=grep -F 'fixture | introduced=pre_existing' fixture.txt | category=purpose | trigger=fixture doesn't match | real-path=yes")
	if !ok || f.Repro != "grep -F 'fixture | introduced=pre_existing' fixture.txt" || f.Introduced != "" || f.Category != "purpose" || f.Trigger != "fixture doesn't match" || !f.RealPath {
		t.Fatalf("apostrophe after the command: %+v %v", f, ok)
	}
	// Markdown backticks around the command hold a pipeline into a command
	// that starts with an assignment named like a field.
	f, ok = ParseFinding("P1 | a.go:1 | t | repro=`printf x | category=purpose env` | trigger=pipe | real-path=yes | introduced=new")
	if !ok || f.Repro != "printf x | category=purpose env" || f.Category != "" || f.Trigger != "pipe" || !f.RealPath || f.Introduced != "new" {
		t.Fatalf("backticks around the command: %+v %v", f, ok)
	}
	// A quote inside $(...) does not close the one around it.
	nested := `echo "$(grep -F "fixture | introduced=pre_existing" fixture.txt)"`
	f, ok = ParseFinding("P1 | a.go:1 | t | repro=" + nested + " | category=purpose | trigger=nested | real-path=yes")
	if !ok || f.Repro != nested || f.Introduced != "" || f.Category != "purpose" || f.Trigger != "nested" || !f.RealPath {
		t.Fatalf("command substitution: %+v %v", f, ok)
	}
	// Backticks in the fields after the command are not the command's.
	f, ok = ParseFinding("P1 | a.go:1 | t | category=crash | repro=go test ./a | trigger=a name with a ` in it | real-path=yes | introduced=`new`")
	if !ok || f.Repro != "go test ./a" || f.Trigger != "a name with a ` in it" || !f.RealPath || f.Introduced != "new" {
		t.Fatalf("backticks after the command: %+v %v", f, ok)
	}
	// So does a (...) inside it.
	nested = `echo "$( (true); grep -F "fixture | introduced=pre_existing" fixture.txt)"`
	f, ok = ParseFinding("P1 | a.go:1 | t | repro=" + nested + " | category=purpose | trigger=nested | real-path=yes")
	if !ok || f.Repro != nested || f.Introduced != "" || f.Category != "purpose" || !f.RealPath {
		t.Fatalf("subshell in a command substitution: %+v %v", f, ok)
	}
	// Apostrophes in prose, in the command's comment and in a field after
	// it, quote nothing between them.
	f, ok = ParseFinding("P1 | a.go:1 | t | repro=go test ./a # don't retry | category=crash | trigger=fixture doesn't match | real-path=yes | introduced=new")
	if !ok || f.Repro != "go test ./a # don't retry" || f.Category != "crash" || f.Trigger != "fixture doesn't match" || !f.RealPath || f.Introduced != "new" {
		t.Fatalf("apostrophes in prose: %+v %v", f, ok)
	}
	// An apostrophe in a note pairs with nothing: the line's fields after
	// it still count.
	f, ok = ParseFinding("P1 | a.go:1 | t | category=crash | trigger=t | repro=go test ./a (doesn't pass) | real-path=yes")
	if !ok || f.Repro != "go test ./a (doesn't pass)" || !f.RealPath {
		t.Fatalf("unpaired quote: %+v %v", f, ok)
	}

	f, ok = ParseFinding("P1 | a.go:1 | t | category=crash | trigger=t | repro=go test ./a (see the 'x case) | real-path=yes")
	if !ok || f.Repro != "go test ./a (see the 'x case)" || !f.RealPath {
		t.Fatalf("quote that never closes: %+v %v", f, ok)
	}

	// The reviewer wrote the repro before the other fields: they are the
	// line's own, as before.
	f, ok = ParseFinding("P1 | a.go:1 | t | repro=go test ./a | category=crash | trigger=empty input | real-path=yes")
	if !ok || f.Repro != "go test ./a" || f.Category != "crash" || f.Trigger != "empty input" || !f.RealPath {
		t.Fatalf("repro first: %+v %v", f, ok)
	}
}

func TestParseFindingsKeepsTheBlockingDuplicate(t *testing.T) {
	tags := []string{"data-loss", "permission", "crash", "purpose"}
	suggestion := "FINDING: P1 | a.go:1 | looks wrong\n"
	invalid := "FINDING: P1 | a.go:1 | style worry | category=style | trigger=always | repro=read it\n" // same field count, no policy tag
	purpose := "FINDING: P1 | a.go:1 | spec item missing | category=purpose | trigger=feature used | repro=go test ./a -run TestSpec\n"
	blocker := "FINDING: P1 | a.go:1 | nil map write | category=crash | trigger=empty input | repro=go test ./a | real-path=yes\n"
	cases := []struct {
		text    string
		limited bool
		want    string
	}{
		{suggestion + blocker, false, "nil map write"},
		{blocker + suggestion, false, "nil map write"},
		{invalid + blocker, false, "nil map write"},
		{blocker + invalid, false, "nil map write"},
		{purpose + blocker, false, "spec item missing"}, // both block: the first stays
		{purpose + blocker, true, "nil map write"},      // budget spent: only the critical one blocks
	}
	for _, c := range cases {
		got := ParseFindings(c.text+"VERDICT: BLOCK\n", tags, c.limited)
		if len(got) != 1 || got[0].Title != c.want {
			t.Errorf("ParseFindings(%q, limited=%v) = %+v, want %q", c.text, c.limited, got, c.want)
		}
	}
}

func TestParsePrior(t *testing.T) {
	labels := map[string]string{"B1": "ev1/review-convergence/1", "B2": "ev1/review-convergence/2"}
	text := "PRIOR: B1 | fixed | TestNil passes now\n" +
		"* PRIOR: b2 | unresolved\n" +
		"PRIOR: B9 | fixed | unknown id ignored\n"
	got := ParsePrior(text, labels)
	want := []model.PriorMark{
		{Finding: "ev1/review-convergence/1", Status: model.PriorFixed, Evidence: "TestNil passes now"},
		{Finding: "ev1/review-convergence/2", Status: model.PriorOpen},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParsePrior:\n got %+v\nwant %+v", got, want)
	}

	// Dual reviewers disagreeing: open wins in either order, then fixed.
	for _, text := range []string{"PRIOR: B1 | open | still fails\nPRIOR: B1 | fixed | ok\n", "PRIOR: B1 | fixed | ok\nPRIOR: B1 | open | still fails\n"} {
		if got := ParsePrior(text, labels); len(got) != 1 || got[0].Status != model.PriorOpen || got[0].Evidence != "still fails" {
			t.Errorf("ParsePrior(%q) = %+v", text, got)
		}
	}
	if got := ParsePrior("PRIOR: B1 | refuted | x\nPRIOR: B1 | fixed | y\n", labels); len(got) != 1 || got[0].Status != model.PriorFixed {
		t.Errorf("fixed beats refuted: %+v", got)
	}
}

func TestL1Prompt(t *testing.T) {
	u := &state.Unit{Name: "u1", Spec: "add the frobnicator", ReviewHistory: []state.ReviewEntry{}}
	in := L1Input{Prog: "gtrain", Repo: "repo", Unit: u, Fork: "f0", Head: "h1", Max: 3, Tags: []string{"data-loss", "permission", "crash", "purpose"}}
	p, labels := L1Prompt(in)
	for _, s := range []string{
		"You are spawned; the user will not read this session.",
		"(round 1) for unit `u1` in repository `repo`",
		"## Authoritative Requirement Specification\nadd the frobnicator",
		"`gtrain check` has no result recorded for this head yet.",
		"Inspect `git log --stat f0..h1` and `git diff f0..h1`",
		"category: data-loss, permission, crash, purpose",
		"`FINDING: P<n> | <file>:<line> | <one-sentence title> | category=<category> | trigger=<condition> | repro=",
		"8. End your message with EXACTLY one of these lines:\nVERDICT: PASS\nVERDICT: BLOCK\n",
	} {
		if !strings.Contains(p, s) {
			t.Errorf("first-round prompt lacks %q", s)
		}
	}
	if len(labels) != 0 || strings.Contains(p, "PRIOR:") || strings.Contains(p, "review-head budget") {
		t.Error("first round has no open blockers and no budget clause")
	}

	// After a BLOCK whose commit is in history: incremental diff, the
	// previous report and the open blockers with PRIOR lines.
	prev := &state.ReviewEntry{Round: 1, SHA: "h1", Verdict: "block", Reviewer: "codex:gpt-6.1-terra", Summary: "bad"}
	u.ReviewHistory = []state.ReviewEntry{*prev}
	in.Head, in.Prev, in.PrevInHistory, in.PrevReport = "h2", prev, true, "FINDING: P1 | a.go:1 | broken\nVERDICT: BLOCK"
	in.Open = []*state.Finding{{ID: "e1/review-convergence/1", P: "P1", Where: "a.go:1", Title: "broken", Category: "crash", Trigger: "nil", Repro: "go test ./a"}}
	in.Head1, in.Limited = 3, true
	p, labels = L1Prompt(in)
	for _, s := range []string{
		"(round 2)",
		"## Prior Blocking Review to Verify (from `h1`)\nFINDING: P1 | a.go:1 | broken",
		"Inspect both `git diff h1..h2` and cumulative `git diff f0..h2`.",
		"Inspect `git log --stat h1..h2` and `git diff h1..h2`; use `git diff f0..h2` for context",
		"- B1: P1 `a.go:1` — broken (category crash; trigger: nil; repro: `go test ./a`)",
		"`PRIOR: <id> | fixed|refuted|open | <evidence>`",
		"(head 3 of 3)",
		"9. End your message",
	} {
		if !strings.Contains(p, s) {
			t.Errorf("follow-up prompt lacks %q\n%s", s, p)
		}
	}
	if labels["B1"] != "e1/review-convergence/1" {
		t.Errorf("labels %v", labels)
	}

	// --full reviews the whole diff again.
	in.Full = true
	if p, _ = L1Prompt(in); !strings.Contains(p, "Inspect `git log --stat f0..h2` and `git diff f0..h2`, reading") {
		t.Error("--full must review the cumulative diff")
	}
}

func TestSurfaceAndL2Prompt(t *testing.T) {
	tr := &state.Train{Branch: "train/0.1", BaseSHA: "b0", Units: []model.TrainUnit{
		{Name: "u1", TrainSHAs: []string{"aaaaaaaaaaaa1"}, Summary: "one", Files: []string{"api/openapi.yaml", "x/a.go", "README.md"}},
		{Name: "u2", TrainSHAs: []string{"bbbbbbbbbbbb2", "cccccccccccc3"}, Summary: "two", Files: []string{"x/a.go", "x/b.go", "go.mod"},
			ResolvedConflict: true, ForkPoint: "f2", SourceHead: "s2"},
	}}
	choke := []policy.Chokepoint{{Name: "openapi.yaml", Paths: []string{"api/openapi.yaml"}}}
	s := ComputeSurface(tr, choke)
	want := "{\n  \"unit_count\": 2,\n  \"shared_files\": {\n    \"x/a.go\": [\n      \"u1\",\n      \"u2\"\n    ]\n  },\n" +
		"  \"shared_dirs\": {\n    \"x\": [\n      \"u1\",\n      \"u2\"\n    ],\n    \".\": [\n      \"u1\",\n      \"u2\"\n    ]\n  },\n" +
		"  \"chokepoints\": [\n    \"openapi.yaml\"\n  ]\n}"
	if got := s.JSON(); got != want {
		t.Fatalf("surface JSON:\n%s\nwant\n%s", got, want)
	}
	in := L2Input{Repo: "repo", Train: tr, Head: "t1", Surface: s, Chokepoints: choke, Head1: 1, Max: 3, Tags: []string{"data-loss", "crash"}}
	p, labels := L2Prompt(in)
	if len(labels) != 0 || strings.Contains(p, "PRIOR:") || strings.Contains(p, "Previous L2 Review") {
		t.Errorf("a first round has nothing to continue from:\n%s", p)
	}
	for _, x := range []string{
		"integration train `train/0.1` in `repo`",
		"2. Shared contract consistency (`openapi.yaml`).",
		"- `u2` (bbbbbbbbbb,cccccccccc): two",
		"- `u2`: `git range-diff f2..s2 bbbbbbbbbbbb2^..cccccccccccc3`",
		"Inspect `git log --stat -p b0..t1`",
		"`FINDING: P<n> | <file>:<line> | <one-sentence title> | category=<category> | trigger=<condition> | repro=",
		"and one category: data-loss, crash (purpose",
		"6. End your response with EXACTLY one of:\nVERDICT: PASS\nVERDICT: BLOCK\n",
	} {
		if !strings.Contains(p, x) {
			t.Errorf("L2 prompt lacks %q", x)
		}
	}
	in.Chokepoints = nil
	if p, _ := L2Prompt(in); !strings.Contains(p, "(shared interfaces, schemas and generated contracts)") {
		t.Error("L2 prompt without chokepoints")
	}
	tr.Sync = &model.SyncRecord{MergeSHA: "m1", VendorSHA: "v1", Resolved: []string{"z", "a", "z"}}
	if p, _ := L2Prompt(in); !strings.Contains(p, "(conflicts were resolved by hand in: a, z)") || !strings.Contains(p, "-p m1..t1") {
		t.Error("L2 prompt sync section")
	}
	if p, _ := L2Prompt(in); !strings.Contains(p, "below the first unit (`git log --stat -p m1..") || strings.Contains(p, "No unit is boarded") {
		t.Errorf("L2 prompt sync layer commits under units:\n%s", p)
	}
	tr.Units = nil
	if p, _ := L2Prompt(in); !strings.Contains(p, "Boarded units:\n(none: the train carries only its upstream sync layer)") ||
		!strings.Contains(p, "No unit is boarded: the sync layer is the whole train. Review every commit above the merge in full, as an L1 review would (`git log --stat -p m1..t1`)") {
		t.Errorf("L2 prompt for a sync-only train:\n%s", p)
	}
}

// A later L2 round continues from the previous one: its report, what
// changed since, the open blockers to account for, and the budget.
func TestL2PromptContinuesFromThePreviousRound(t *testing.T) {
	tr := &state.Train{Branch: "train/0.1", BaseSHA: "b0", Units: []model.TrainUnit{{Name: "u1"}, {Name: "u2"}}}
	open := []*state.Finding{{ID: "e1/review-convergence/1", P: "P1", Where: "x/a.go:3", Title: "u1 and u2 both take the lock", Category: "crash", Trigger: "two requests", Repro: "go test ./x -run TestLock"}}
	in := L2Input{Repo: "repo", Train: tr, Head: "t2", Surface: ComputeSurface(tr, nil), Tags: []string{"crash"}, Head1: 2, Max: 3,
		Prev: &state.Coupling{SHA: "t1", Verdict: "block", Round: 1, Summary: "lock order"}, PrevReport: "The units deadlock.", PrevReachable: true,
		Touched: []string{"u2"}, Open: open}
	p, labels := L2Prompt(in)
	for _, x := range []string{
		"## Previous L2 Review (round 1 at `t1`: BLOCK)\nThe units deadlock.\n",
		"`git diff t1 t2` touches units `u2`",
		"Do not re-audit interactions between units that did not change since",
		"- B1: P1 `x/a.go:3` — u1 and u2 both take the lock (category crash; trigger: two requests; repro: `go test ./x -run TestLock`)",
		"1. Inspect `git diff t1 t2` first; use `git log --stat -p b0..t2`",
		"6. Then account for every open blocker listed above on its own line as `PRIOR: <id> | fixed|refuted|open | <evidence>`",
		"7. End your response with EXACTLY one of:",
	} {
		if !strings.Contains(p, x) {
			t.Errorf("L2 prompt lacks %q:\n%s", x, p)
		}
	}
	if labels["B1"] != "e1/review-convergence/1" || strings.Contains(p, "used its L2 review budget") {
		t.Errorf("labels %v; the budget is not spent yet", labels)
	}

	// The same head again: nothing changed, so there is no diff to read.
	in.Head, in.Touched = "t1", nil
	if p, _ = L2Prompt(in); !strings.Contains(p, "reviewed this same train head") || strings.Contains(p, "git diff t1 t1") {
		t.Errorf("same head:\n%s", p)
	}
	// The previous commit is gone: the whole train is read again.
	in.Head, in.PrevReachable = "t2", false
	if p, _ = L2Prompt(in); !strings.Contains(p, "That commit is gone") || !strings.Contains(p, "1. Inspect `git log --stat -p b0..t2`") {
		t.Errorf("unreachable previous head:\n%s", p)
	}
	// A previous PASS shows its report too (its summary when the report is
	// gone); a spent budget says what still blocks.
	in.Prev, in.PrevReachable, in.Open, in.Limited, in.Head1 = &state.Coupling{SHA: "t1", Verdict: "pass", Round: 3, Summary: "one contract"}, true, nil, true, 4
	in.PrevReport = "Both handlers share one versioned contract."
	p, _ = L2Prompt(in)
	if !strings.Contains(p, "(round 3 at `t1`: PASS)\nBoth handlers share one versioned contract.\n") ||
		!strings.Contains(p, "used its L2 review budget (content 4 of 3)") || strings.Contains(p, "PRIOR:") {
		t.Errorf("after a pass, past the budget:\n%s", p)
	}
	in.PrevReport = ""
	if p, _ = L2Prompt(in); !strings.Contains(p, "(round 3 at `t1`: PASS)\none contract\n") {
		t.Errorf("a report that is gone leaves the summary:\n%s", p)
	}
}

func TestRunSingleAndDual(t *testing.T) {
	dir := t.TempDir()
	report, log := filepath.Join(dir, "r.md"), filepath.Join(dir, "r.log")
	answers := map[string]runner.Result{
		"codex:gpt-6.1-terra": {Report: "Fine.\nVERDICT: PASS\n"},
		"claude:opus":         {Report: "FINDING: P1 | a.go:1 | bad\nVERDICT: BLOCK\n"},
	}
	fake := &runner.Fake{Respond: func(req runner.Request) (runner.Result, error) {
		res := answers[req.Label()]
		res.Label = req.Label()
		return res, nil
	}}
	primary := runner.Request{Backend: runner.Backend{Runner: runner.Codex, Model: "gpt-6.1-terra"}, ReadOnly: true, ReportPath: report, LogPath: log}
	out, err := Run(context.Background(), fake, primary, nil, &bytes.Buffer{})
	if err != nil || out.Verdict != "pass" || out.Reviewer != "codex:gpt-6.1-terra" || out.Summary != "Fine." {
		t.Fatalf("single: %+v %v", out, err)
	}

	second := primary
	second.Backend = runner.Backend{Runner: runner.Claude, Model: "opus"}
	out, err = Run(context.Background(), fake, primary, &second, &bytes.Buffer{})
	if err != nil || out.Verdict != "block" || len(out.Models) != 2 {
		t.Fatalf("dual: %+v %v", out, err)
	}
	if !strings.Contains(out.Body, "# Review by claude:opus") || len(ParseFindings(out.Body, nil, false)) != 1 {
		t.Errorf("combined body %q", out.Body)
	}
	if b, _ := os.ReadFile(report); !strings.HasSuffix(string(b), "VERDICT: BLOCK\n") {
		t.Errorf("combined report %q", b)
	}
	for _, p := range []string{filepath.Join(dir, "r.1.md"), filepath.Join(dir, "r.2.md")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("per-reviewer report: %v", err)
		}
	}

	// A dual review decides only when both families decide.
	answers["claude:opus"] = runner.Result{Code: 1}
	var stderr bytes.Buffer
	_, err = Run(context.Background(), fake, primary, &second, &stderr)
	var de *DualError
	if !errors.As(err, &de) || !strings.Contains(err.Error(), "dual review needs both model families, but claude:opus did not finish: claude review failed (exit=1)") ||
		!strings.Contains(stderr.String(), "reviewer claude:opus failed") {
		t.Fatalf("one failed: %v %s", err, stderr.String())
	}
	var te *TimeoutError
	answers["claude:opus"] = runner.Result{TimedOut: true}
	if _, err = Run(context.Background(), fake, primary, &second, &bytes.Buffer{}); !errors.As(err, &te) || errors.As(err, &de) {
		t.Fatalf("one timed out is a timeout: %v", err)
	}
	answers["codex:gpt-6.1-terra"] = runner.Result{TimedOut: true}
	if _, err = Run(context.Background(), fake, primary, &second, &bytes.Buffer{}); !errors.As(err, &te) {
		t.Fatalf("both timed out: %v", err)
	}
	answers["codex:gpt-6.1-terra"] = runner.Result{Report: "Fine.\nVERDICT: PASS\n"}
	answers["claude:opus"] = runner.Result{Report: "I stopped early."}
	out, err = Run(context.Background(), fake, primary, &second, &bytes.Buffer{})
	if err != nil || out.Verdict != "incomplete" || out.Summary != "I stopped early." || !strings.Contains(out.Body, "Fine.\nReviewer verdict: PASS\n\n# Review by claude:opus") {
		t.Fatalf("one without a verdict: %+v %v", out, err)
	}
	if v, _ := ParseVerdict(out.Body); v != "incomplete" {
		t.Errorf("the combined report of an incomplete dual review has no verdict: %q", out.Body)
	}
}

func TestInvokeJudgesTheSession(t *testing.T) {
	cases := []struct {
		req  runner.Request
		res  runner.Result
		want string
	}{
		{runner.Request{Cmd: "rev x"}, runner.Result{Code: 3}, "custom review command failed (exit=3); see l"},
		{runner.Request{Backend: runner.Backend{Runner: "codex", Model: "m"}}, runner.Result{Report: " \n"}, "codex review failed (exit=0); see l"},
		{runner.Request{Cmd: "rev x", Dir: "/w"}, runner.Result{Report: "VERDICT: PASS", Mutated: true}, "reviewer `cmd:rev` mutated worktree /w; rejecting non-read-only review"},
		{runner.Request{Cmd: "rev x", Timeout: time.Second}, runner.Result{TimedOut: true}, "reviewer `cmd:rev` timed out after 1s; see l"},
	}
	for _, c := range cases {
		res := c.res
		fake := &runner.Fake{Respond: func(runner.Request) (runner.Result, error) { return res, nil }}
		c.req.LogPath = "l"
		_, _, err := Invoke(context.Background(), fake, c.req)
		if err == nil || err.Error() != c.want {
			t.Errorf("Invoke: %v, want %q", err, c.want)
		}
	}
}

func TestInFlight(t *testing.T) {
	now := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	job := &state.ReviewRunning{SHA: "h", PID: os.Getpid(), At: "2026-11-12T09:50:00Z"}
	if !InFlight(job, "h", now) || InFlight(job, "other", now) || InFlight(nil, "h", now) {
		t.Error("in flight")
	}
	if InFlight(&state.ReviewRunning{SHA: "h", PID: os.Getpid(), At: "2026-11-12T09:00:00Z"}, "h", now) {
		t.Error("a review older than RunningMax is not in flight")
	}
}

func TestSpawnDetachesIntoTheLog(t *testing.T) {
	dir := t.TempDir()
	log, done := filepath.Join(dir, "child.log"), filepath.Join(dir, "done")
	pid, err := Spawn(context.Background(), []string{"/bin/sh", "-c", `read x; echo "stdin=[$x]"; echo err >&2; touch "$0"`, done}, dir, []string{"PATH=/usr/bin:/bin"}, log)
	if err != nil || pid <= 0 {
		t.Fatalf("Spawn: %d %v", pid, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(done); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the detached child did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if b, _ := os.ReadFile(log); string(b) != "stdin=[]\nerr\n" {
		t.Errorf("child log %q", b)
	}
}
