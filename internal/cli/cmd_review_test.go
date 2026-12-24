package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

const (
	rvOwner = "agent:claude-0000test"
	rvProg  = "gtrain"
)

// rvResult is one in-process invocation (clitest imports this package, so
// these tests cannot use it).
type rvResult struct {
	Code           int
	Stdout, Stderr string
}

// rvFix is a repository with unit u1 (worktree wt, forked at fork) and a
// fake runner answering every review with answer(req).
type rvFix struct {
	t      *testing.T
	r      *testutil.Repo
	wt     string
	fork   string
	l      *ledger.Ledger
	bin    string
	fake   *runner.Fake
	mu     sync.Mutex
	answer func(runner.Request) runner.Result
}

func newRVFix(t *testing.T) *rvFix {
	t.Helper()
	r := testutil.NewRepo(t)
	f := &rvFix{t: t, r: r, fork: r.RevParse("HEAD"), wt: r.AddWorktree("u1", "unit/u1", "main"), bin: t.TempDir()}
	var err error
	if f.l, err = ledger.Open(r.StateDir); err != nil {
		t.Fatal(err)
	}
	// Both CLIs exist for model resolution; the fake runner answers, so
	// they never run.
	for _, n := range []string{"codex", "claude"} {
		if err := os.WriteFile(filepath.Join(f.bin, n), []byte("#!/bin/sh\nexit 97\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.answer = func(runner.Request) runner.Result { return runner.Result{Report: "Fine.\nVERDICT: PASS\n"} }
	f.fake = &runner.Fake{Respond: func(req runner.Request) (runner.Result, error) {
		f.mu.Lock()
		answer := f.answer
		f.mu.Unlock()
		res := answer(req)
		res.Label = req.Label()
		return res, nil
	}}
	f.seed(model.UnitSubject("u1"), model.UnitCreated{Branch: "unit/u1", Worktree: f.wt, ForkPoint: f.fork, Spec: "add the frobnicator"})
	return f
}

func (f *rvFix) setAnswer(report string) {
	f.mu.Lock()
	f.answer = func(runner.Request) runner.Result { return runner.Result{Report: report} }
	f.mu.Unlock()
}

func (f *rvFix) seed(subj model.Subject, p model.Payload) {
	f.t.Helper()
	ev := model.MustNew(subj, p)
	ev.Actor = rvOwner
	if _, err := rules.Commit(f.l, ev, policy.Default()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *rvFix) run(dir string, args ...string) rvResult {
	f.t.Helper()
	return f.runEnv(dir, []string{"TRAIN_REVIEW_VERIFY=0"}, args...)
}

func (f *rvFix) runEnv(dir string, extraEnv []string, args ...string) rvResult {
	f.t.Helper()
	var out, errb bytes.Buffer
	env := append([]string{"PATH=" + f.bin + ":/usr/bin:/bin"}, extraEnv...)
	o := Options{Prog: rvProg, Env: f.r.Env(env...), Dir: dir, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb, Runner: f.fake}
	code := Main(o, args)
	return rvResult{Code: code, Stdout: out.String(), Stderr: errb.String()}
}

func (f *rvFix) state() *state.State {
	f.t.Helper()
	st, err := f.l.State()
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *rvFix) tree(sha string) string { return f.r.GitIn(f.r.Root, "rev-parse", sha+"^{tree}") }

func (f *rvFix) receipt(content, check string) *model.Receipt {
	f.t.Helper()
	rc, err := f.l.Receipts().Latest(content, check)
	if err != nil || rc == nil {
		f.t.Fatalf("receipt %s @ %s: %v", check, content, err)
	}
	return rc
}

func (f *rvFix) events(typ string) []model.Event {
	f.t.Helper()
	evs, err := f.l.Read()
	if err != nil {
		f.t.Fatal(err)
	}
	var out []model.Event
	var walk func([]model.Event)
	walk = func(evs []model.Event) {
		for _, ev := range evs {
			if ev.Type == typ {
				out = append(out, ev)
			}
			walk(ev.Derived)
		}
	}
	walk(evs)
	return out
}

// ctx is an invocation context for calling startBackgroundReview directly.
func (f *rvFix) ctx(extraEnv ...string) *Ctx {
	f.t.Helper()
	if len(extraEnv) == 0 {
		extraEnv = []string{"TRAIN_AUTO_REVIEW=1"} // testutil turns it off by default
	}
	c := &Ctx{Prog: rvProg, Env: f.r.Env(append([]string{"PATH=" + f.bin + ":/usr/bin:/bin"}, extraEnv...)...), Dir: f.r.Root, Home: f.r.Home,
		Stdout: &strings.Builder{}, Stderr: &strings.Builder{}, Context: context.Background(), Now: time.Now}
	if err := c.openRepo(""); err != nil {
		f.t.Fatal(err)
	}
	return c
}

func expect(t *testing.T, what string, res rvResult, code int, out, errs []string) {
	t.Helper()
	if res.Code != code {
		t.Fatalf("%s: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", what, res.Code, code, res.Stdout, res.Stderr)
	}
	for _, s := range out {
		if !strings.Contains(res.Stdout, s) {
			t.Errorf("%s: stdout lacks %q\n%s", what, s, res.Stdout)
		}
	}
	for _, s := range errs {
		if !strings.Contains(res.Stderr, s) {
			t.Errorf("%s: stderr lacks %q\n%s", what, s, res.Stderr)
		}
	}
}

const rvBlocker = "FINDING: P1 | a.go:1 | nil map write | category=crash | trigger=empty input | repro=go test ./a -run TestNil | real-path=yes"

func TestReviewBlockThenFixConverges(t *testing.T) {
	f := newRVFix(t)
	h1 := f.r.Commit(f.wt, map[string]string{"a.go": "package a\n"}, "feat: a")
	f.setAnswer("Nil map.\n" + rvBlocker + "\nFINDING: P3 | a.go:2 | naming\nVERDICT: BLOCK\n")
	report1 := filepath.Join(f.r.StateDir, "logs", "go", "reviews", "L1-u1-r1-"+review.Short(h1)+".md")
	res := f.run(f.r.Root, "review", "u1", "--model", "opus")
	expect(t, "round 1", res, 1,
		[]string{"Running L1 review (round 1, tier=S, reviewer=opus) on 'u1' (" + review.Short(f.fork) + ".." + review.Short(h1) + ")...",
			"Findings: 1 blocker(s), 1 suggestion(s), 0 follow-up(s)", "Report saved: " + report1},
		[]string{"P1 a.go:1 — nil map write", "L1 review (round 1) result for 'u1': BLOCK (fix in " + f.wt + " and re-run)"})
	req := f.fake.Requests[0]
	if !req.ReadOnly || req.Dir != f.wt || req.Backend != (runner.Backend{Runner: runner.Claude, Model: "opus"}) ||
		req.Timeout != policy.DefaultReviewTimeout || !strings.Contains(req.Prompt, "add the frobnicator") {
		t.Errorf("request %+v", req)
	}
	st := f.state()
	u := st.Units["u1"]
	if len(st.OpenBlockers("u1")) != 1 || u.Review.Verdict != "block" || len(u.OpenNotes()) != 1 || !strings.Contains(u.OpenNotes()[0].Text, "nil map write") {
		t.Fatalf("after BLOCK: blockers %v review %+v notes %+v", st.OpenBlockers("u1"), u.Review, u.Notes)
	}
	if rc := f.receipt(f.tree(h1), "L1"); rc.Result != model.FAIL || rc.Kind != model.ReceiptReview || rc.Subject != model.UnitSubject("u1") || rc.Log != report1 {
		t.Errorf("L1 receipt %+v", rc)
	}

	h2 := f.r.Commit(f.wt, map[string]string{"a.go": "package a\n// fixed\n", "a_test.go": "package a\n"}, "fix: a")
	f.setAnswer("Fixed.\nFINDING: none\nPRIOR: B1 | fixed | TestNil passes\nVERDICT: PASS\n")
	res = f.run(f.wt, "review", "--model", "opus") // the unit is inferred from the worktree
	expect(t, "round 2", res, 0, []string{"L1 review (round 2) PASSED for 'u1' @ " + review.Short(h2)}, nil)
	p := f.fake.Requests[1].Prompt
	for _, s := range []string{"## Open Blockers to Account For", "- B1: P1 `a.go:1` — nil map write",
		"## Prior Blocking Review to Verify (from `" + review.Short(h1) + "`)", "Inspect `git log --stat " + h1 + ".." + h2 + "`"} {
		if !strings.Contains(p, s) {
			t.Errorf("round 2 prompt lacks %q", s)
		}
	}
	st = f.state()
	u = st.Units["u1"]
	fixed := st.FindingsOf("u1", model.FindingBlocker, "resolved")
	checks := st.RegressionChecks("u1")
	if len(st.OpenBlockers("u1")) != 0 || len(fixed) != 1 || fixed[0].Resolution != model.ResolutionFixed || len(u.OpenNotes()) != 0 ||
		len(checks) != 1 || checks[0].Name != "regression: a.go:1" || checks[0].Run != "go test ./a -run TestNil" {
		t.Fatalf("after the fix: open %v fixed %+v notes %+v checks %+v", st.OpenBlockers("u1"), fixed, u.Notes, checks)
	}
	if st.L1Status("u1", f.tree(h2), nil) != model.PASS || f.receipt(f.tree(h2), "L1").Result != model.PASS {
		t.Error("L1 at the fixed head must pass")
	}
	if steps := review.RegressionSteps(st, "u1"); len(steps) != 1 || steps[0].Name != "regression: a.go:1" || steps[0].Run != "go test ./a -run TestNil" ||
		steps[0].Level != "unit" || steps[0].Origin != review.OriginRegression || steps[0].DefHash == "" {
		t.Errorf("regression steps %+v", steps)
	}
	if len(f.events(model.TypeFindingResolved)) != 1 || len(f.events(model.TypeFindingRaised)) != 2 {
		t.Errorf("finding events: %d raised, %d resolved", len(f.events(model.TypeFindingRaised)), len(f.events(model.TypeFindingResolved)))
	}
}

func TestReviewVerdictNeedsBlockerEvidence(t *testing.T) {
	f := newRVFix(t)
	h1 := f.r.Commit(f.wt, map[string]string{"a.go": "package a\n"}, "feat: a")
	f.setAnswer("Hmm.\nFINDING: P1 | a.go:1 | looks risky\nVERDICT: BLOCK\n") // legacy format: no blocker fields
	res := f.run(f.r.Root, "review", "u1", "--model", "opus")
	expect(t, "legacy block", res, 0, []string{"Findings: 0 blocker(s), 1 suggestion(s), 0 follow-up(s)", "PASSED for 'u1'"},
		[]string{"no finding carries file:line, trigger, repro and a blocking category"})
	if f.state().Units["u1"].Review.Verdict != "block" || f.receipt(f.tree(h1), "L1").Result != model.PASS {
		t.Error("the model's verdict is kept; the evidence decides the result")
	}

	h2 := f.r.Commit(f.wt, map[string]string{"b.go": "package a\n"}, "feat: b")
	f.setAnswer("I ran out of words")
	res = f.run(f.r.Root, "review", "u1", "--model", "opus")
	expect(t, "incomplete", res, 2, nil, []string{"L1 review (round 2) result for 'u1': INCOMPLETE (no VERDICT line in the report; re-run: gtrain review u1)"})
	u := f.state().Units["u1"]
	if len(u.ReviewHistory) != 2 || len(u.ReviewHeads) != 1 {
		t.Errorf("an incomplete review stays in history and costs no head: %+v", u.ReviewHeads)
	}
	if rc, _ := f.l.Receipts().Latest(f.tree(h2), "L1"); rc != nil {
		t.Error("an incomplete review writes no receipt")
	}
}

func TestReviewTimeoutAndFailureAreNotVerdicts(t *testing.T) {
	f := newRVFix(t)
	f.r.Commit(f.wt, map[string]string{"a.go": "package a\n"}, "feat: a")
	f.answer = func(runner.Request) runner.Result { return runner.Result{TimedOut: true} }
	res := f.run(f.r.Root, "review", "u1", "--model", "opus", "--timeout", "90s")
	expect(t, "timeout", res, 2, nil, []string{"result: UNKNOWN (reviewer `claude:opus` timed out after 1m30s", "re-run: gtrain review u1"})
	if f.fake.Requests[0].Timeout != 90*time.Second {
		t.Errorf("timeout %v", f.fake.Requests[0].Timeout)
	}
	failed := f.events(model.TypeReviewFailed)
	p, _ := model.Decode[model.ReviewFailed](failed[0])
	if len(failed) != 1 || !p.TimedOut || len(f.state().Units["u1"].ReviewHistory) != 0 {
		t.Fatalf("timeout recorded as %+v", p)
	}

	f.answer = func(runner.Request) runner.Result { return runner.Result{Code: 3} }
	res = f.run(f.r.Root, "review", "u1", "--model", "opus")
	expect(t, "failure", res, 1, nil, []string{"gtrain error: claude review failed (exit=3); see "})
	if len(f.events(model.TypeReviewFailed)) != 2 || len(f.state().Units["u1"].ReviewHistory) != 0 {
		t.Error("a failed reviewer is recorded as review.failed only")
	}

	res = f.run(f.r.Root, "review", "u1", "--model", "claude-haiku-5")
	expect(t, "haiku", res, 1, nil, []string{"review model 'claude-haiku-5' is a scouting-tier model and cannot sign off a review"})
	if len(f.fake.Requests) != 2 {
		t.Error("a scouting-tier model must not run")
	}
}

func TestReviewRefusalsAndRecord(t *testing.T) {
	f := newRVFix(t)
	cases := []struct {
		dir  string
		args []string
		code int
		msg  string
	}{
		{f.r.Root, []string{"review", "nope"}, 1, "gtrain error: unit 'nope' is not registered (use `gtrain spawn` or `gtrain adopt`)"},
		{f.r.Root, []string{"review"}, 1, "gtrain error: specify <unit> or run inside a registered unit worktree"},
		{f.wt, []string{"review"}, 1, "gtrain error: unit 'u1' has no commits ahead of " + review.Short(f.fork)},
	}
	for _, c := range cases {
		expect(t, strings.Join(c.args, " "), f.run(c.dir, c.args...), c.code, nil, []string{c.msg})
	}
	head := f.r.Commit(f.wt, map[string]string{"a.go": "package a\n"}, "feat: a")
	f.r.WriteFile(f.wt, "scratch.txt", "x")
	expect(t, "dirty", f.run(f.wt, "review"), 1, nil, []string{"worktree " + f.wt + " has uncommitted changes; commit before L1 review"})
	os.Remove(filepath.Join(f.wt, "scratch.txt"))

	rec := []string{"review", "u1", "--record"}
	blocker := "P0 | a.go:1 | loses rows | category=data-loss | trigger=two writers | repro=go test ./a -run TestRace"
	cases = []struct {
		dir  string
		args []string
		code int
		msg  string
	}{
		{f.r.Root, append(rec, "pass"), 1, "`--record` needs `--reviewer <model>` naming who reviewed"},
		{f.r.Root, append(rec, "pass", "--reviewer", "haiku-4"), 1, "reviewer 'haiku-4' is a scouting-tier model (`scouting` in "},
		{f.r.Root, append(rec, "pass", "--reviewer", "opus"), 1, "`--record pass` needs `--reviewed-sha <commit>`: the commit the reviewer inspected (the head printed by `--print-prompt`, currently " + review.Short(head) + ")"},
		{f.r.Root, append(rec, "pass", "--reviewer", "opus", "--reviewed-sha", "nosuch"), 1, "cannot resolve git commit ref: nosuch"},
		{f.r.Root, append(rec, "pass", "--reviewer", "opus", "--reviewed-sha", f.fork), 1, "have different content; the review does not cover this head — re-review it"},
		{f.r.Root, append(rec, "block", "--reviewer", "opus"), 64, "`--record block` needs a blocker"},
		{f.r.Root, append(rec, "block", "--reviewer", "opus", "--finding", "P3 | a.go:1 | style"), 64, "a finding without these fields is a suggestion and does not block"},
		{f.r.Root, append(rec, "block", "--reviewer", "opus", "--finding", "garbage"), 64, "argument --finding: expected"},
	}
	for _, c := range cases {
		expect(t, strings.Join(c.args, " "), f.run(c.dir, c.args...), c.code, nil, []string{c.msg})
	}
	if len(f.fake.Requests) != 0 || len(f.events(model.TypeReviewFinished)) != 0 {
		t.Fatal("refusals must neither run a reviewer nor record a review")
	}

	res := f.run(f.r.Root, append(rec, "block", "--reviewer", "opus", "--finding", blocker)...)
	expect(t, "record block", res, 1, nil, []string{"P0 a.go:1 — loses rows", "BLOCK"})
	u := f.state().Units["u1"]
	if b, _ := os.ReadFile(u.Review.ReportPath); !strings.Contains(string(b), "Reviewer: opus\nReviewed commit: "+head+"\nSummary: Blocking issues recorded\n\nFINDING: "+blocker+"\n\nVERDICT: BLOCK\n") {
		t.Errorf("recorded report %q", b)
	}

	// A recorded pass of the same tree closes the blocker it does not mark.
	res = f.run(f.r.Root, "--json", "review", "u1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", "HEAD", "--summary", "verified")
	if res.Code != 0 {
		t.Fatalf("record pass: %+v", res)
	}
	var ev model.Event
	if err := json.Unmarshal([]byte(res.Stdout), &ev); err != nil || ev.Type != model.TypeReviewFinished {
		t.Fatalf("--json prints the review event: %v\n%s", err, res.Stdout)
	}
	st := f.state()
	if len(st.OpenBlockers("u1")) != 0 || st.Units["u1"].Review.Summary != "verified" || len(st.RegressionChecks("u1")) != 1 {
		t.Errorf("after record pass: %v %+v", st.OpenBlockers("u1"), st.Units["u1"].Review)
	}
}

func TestReviewPrintPromptAndSpec(t *testing.T) {
	f := newRVFix(t)
	head := f.r.Commit(f.wt, map[string]string{"a.go": "package a\n"}, "feat: a")
	n := len(f.events(model.TypeUnitUpdated))
	res := f.run(f.r.Root, "review", "u1", "--print-prompt", "--spec", "  ship the widget  ")
	expect(t, "print prompt", res, 0, []string{"You are spawned; the user will not read this session.", "Unit head commit: " + head, "## Authoritative Requirement Specification\nship the widget\n"}, nil)
	if len(f.events(model.TypeUnitUpdated)) != n+1 || f.state().Units["u1"].Spec != "ship the widget" || len(f.events(model.TypeReviewFinished)) != 0 {
		t.Error("--spec updates the spec; --print-prompt records no review")
	}
	res = f.run(f.r.Root, "--json", "review", "u1", "--print-prompt")
	var out map[string]string
	if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil || out["sha"] != head || !strings.HasPrefix(out["prompt"], "You are spawned") {
		t.Errorf("--json --print-prompt: %v %q", err, res.Stdout)
	}
	expect(t, "missing spec file", f.run(f.r.Root, "review", "u1", "--spec-file", "nope.md"), 1, nil, []string{"spec file not found: nope.md"})
}

func TestReviewDualOnSensitivePaths(t *testing.T) {
	f := newRVFix(t)
	f.r.Commit(f.wt, map[string]string{"auth/login.go": "package auth\n"}, "feat: login")
	f.answer = func(req runner.Request) runner.Result {
		if req.Backend.Runner == runner.Claude {
			return runner.Result{Report: rvBlocker + "\nVERDICT: BLOCK\n"}
		}
		return runner.Result{Report: "Fine.\nVERDICT: PASS\n"}
	}
	res := f.run(f.r.Root, "review", "u1", "--model", "gpt-6.1-terra")
	expect(t, "dual", res, 1, []string{"reviewer=gpt-6.1-terra + a second model family", "# Review by claude:opus"}, []string{"P1 a.go:1 — nil map write"})
	if len(f.fake.Requests) != 2 || f.state().Units["u1"].Review.Reviewer != "codex:gpt-6.1-terra + claude:opus" {
		t.Fatalf("dual reviewers: %d requests, reviewer %q", len(f.fake.Requests), f.state().Units["u1"].Review.Reviewer)
	}

	f.r.Commit(f.wt, map[string]string{"auth/login.go": "package auth\n// v2\n"}, "fix: login")
	f.setAnswer("PRIOR: B1 | fixed | ok\nVERDICT: PASS\n")
	expect(t, "later rounds are single", f.run(f.r.Root, "review", "u1", "--model", "gpt-6.1-terra"), 0, nil, nil)
	expect(t, "--dual forces it", f.run(f.r.Root, "review", "u1", "--model", "gpt-6.1-terra", "--dual"), 0, []string{"+ a second model family"}, nil)
	if len(f.fake.Requests) != 5 {
		t.Errorf("requests: %d", len(f.fake.Requests))
	}

	// Both families must decide: one timing out leaves the review UNKNOWN.
	f.r.Commit(f.wt, map[string]string{"auth/login.go": "package auth\n// v3\n"}, "fix: login again")
	f.answer = func(req runner.Request) runner.Result {
		if req.Backend.Runner == runner.Claude {
			return runner.Result{TimedOut: true}
		}
		return runner.Result{Report: "Fine.\nVERDICT: PASS\n"}
	}
	expect(t, "one family timed out", f.run(f.r.Root, "review", "u1", "--model", "gpt-6.1-terra", "--dual"), 2, nil, []string{"UNKNOWN (reviewer `claude:opus` timed out"})
	if err := os.Remove(filepath.Join(f.bin, "claude")); err != nil {
		t.Fatal(err)
	}
	expect(t, "second family missing", f.run(f.r.Root, "review", "u1", "--model", "gpt-6.1-terra", "--dual"), 1, nil,
		[]string{"dual review needs a second model family: none of the CLIs `agy`, `claude` that `review.dual_second.openai` names found on PATH; install one, or pass --no-dual to review with one family"})
	if len(f.fake.Requests) != 7 {
		t.Errorf("requests: %d", len(f.fake.Requests))
	}
}

// Until a dual-path unit has a decided review, only two families sign it
// off: not --cmd, not a single recorded reviewer, and an incomplete dual
// attempt does not end the requirement.
func TestReviewDualPolicyHolds(t *testing.T) {
	f := newRVFix(t)
	head := f.r.Commit(f.wt, map[string]string{"auth/session.go": "package auth\n"}, "feat: session")
	expect(t, "--cmd", f.run(f.r.Root, "review", "u1", "--cmd", "cat"), 1, nil, []string{"this review needs two model families", "--cmd runs one reviewer"})
	expect(t, "record one family", f.run(f.r.Root, "review", "u1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", head), 1, nil,
		[]string{"--record pass needs --reviewer naming both, e.g. '<model of one family> + <model of another>', or pass --no-dual"})
	expect(t, "record two of one family", f.run(f.r.Root, "review", "u1", "--record", "pass", "--reviewer", "opus + sonnet", "--reviewed-sha", head), 1, nil, []string{"naming both"})

	f.answer = func(req runner.Request) runner.Result {
		if req.Backend.Runner == runner.Claude {
			return runner.Result{Report: "I stopped early."}
		}
		return runner.Result{Report: "Fine.\nVERDICT: PASS\n"}
	}
	expect(t, "incomplete dual", f.run(f.r.Root, "review", "u1", "--model", "gpt-6.1-terra"), 2, []string{"+ a second model family"}, []string{"INCOMPLETE"})
	f.setAnswer("Fine.\nVERDICT: PASS\n")
	expect(t, "dual again", f.run(f.r.Root, "review", "u1", "--model", "gpt-6.1-terra"), 0, []string{"+ a second model family"}, nil)
	if len(f.fake.Requests) != 4 {
		t.Fatalf("requests: %d", len(f.fake.Requests))
	}

	// Recorded by two families, a pass counts.
	g := newRVFix(t)
	head = g.r.Commit(g.wt, map[string]string{"auth/session.go": "package auth\n"}, "feat: session")
	expect(t, "record two families", g.run(g.r.Root, "review", "u1", "--record", "pass", "--reviewer", "opus + gpt-6.1-terra", "--reviewed-sha", head), 0, nil, nil)
	if p, _ := model.Decode[model.ReviewFinished](g.events(model.TypeReviewFinished)[0]); len(p.Models) != 2 {
		t.Errorf("models %v", p.Models)
	}

	// A single-family decision does not end the requirement: neither a
	// recorded block nor a review from before the sensitive files came.
	h := newRVFix(t)
	h.r.Commit(h.wt, map[string]string{"a.go": "package a\n"}, "feat: a")
	expect(t, "plain first review", h.run(h.r.Root, "review", "u1", "--model", "opus"), 0, []string{"reviewer=opus) on"}, nil)
	h.r.Commit(h.wt, map[string]string{"auth/session.go": "package auth\n"}, "feat: session")
	expect(t, "sensitive later", h.run(h.r.Root, "review", "u1", "--model", "opus"), 0, []string{"+ a second model family"}, nil)
	k := newRVFix(t)
	k.r.Commit(k.wt, map[string]string{"auth/session.go": "package auth\n"}, "feat: session")
	expect(t, "recorded single-family block", k.run(k.r.Root, "review", "u1", "--record", "block", "--reviewer", "opus", "--finding", strings.TrimPrefix(rvBlocker, "FINDING: ")), 1, nil, nil)
	k.r.Commit(k.wt, map[string]string{"auth/session.go": "package auth\n// fixed\n"}, "fix: session")
	k.setAnswer("PRIOR: B1 | fixed | ok\nVERDICT: PASS\n")
	expect(t, "after a single-family block", k.run(k.r.Root, "review", "u1", "--model", "opus"), 0, []string{"+ a second model family"}, nil)
	if len(h.fake.Requests) != 3 || len(k.fake.Requests) != 2 {
		t.Errorf("requests %d / %d", len(h.fake.Requests), len(k.fake.Requests))
	}
}

func TestReviewHeadBudget(t *testing.T) {
	f := newRVFix(t)
	purpose := func(n int) string {
		return fmt.Sprintf("FINDING: P1 | spec.go:%d | requirement %d missing | category=purpose | trigger=feature used | repro=go test ./ -run TestSpec%d", n, n, n)
	}
	var heads []string
	for i := 1; i <= 3; i++ {
		heads = append(heads, f.r.Commit(f.wt, map[string]string{fmt.Sprintf("f%d.go", i): "package a\n"}, fmt.Sprintf("feat: %d", i)))
		f.setAnswer(purpose(i) + "\nVERDICT: BLOCK\n")
		res := f.run(f.r.Root, "review", "u1", "--model", "opus")
		if i < 3 {
			expect(t, fmt.Sprintf("head %d", i), res, 1, nil, []string{"BLOCK"})
			continue
		}
		// The 3rd head spends the budget: purpose blockers become follow-ups.
		expect(t, "head 3", res, 0, []string{"Findings: 0 blocker(s), 0 suggestion(s), 1 follow-up(s)",
			"Review-head budget spent (3 of 3 heads)", rvOwner + " decides (`gtrain verdict u1`)", "PASSED"}, nil)
	}
	st := f.state()
	if n := len(st.FindingsOf("u1", model.FindingFollowup, "")); n != 3 {
		t.Errorf("follow-ups: %d", n)
	}
	ex := f.events(model.TypeBudgetExhausted)
	if len(ex) != 1 {
		t.Fatalf("budget.exhausted: %d", len(ex))
	}
	if b, _ := model.Decode[model.BudgetExhausted](ex[0]); b.Owner != rvOwner || b.Limit != 3 || b.Used != 3 {
		t.Errorf("budget.exhausted %+v", b)
	}

	h4 := f.r.Commit(f.wt, map[string]string{"f4.go": "package a\n"}, "feat: 4")
	line, err := startBackgroundReview(f.ctx(), "u1", h4, false)
	if err != nil || line != "L1 review of "+review.Short(h4)+" not started: unit 'u1' has used its 3 review heads; the owner decides (`gtrain verdict u1`)." {
		t.Fatalf("background review past the budget: %q %v", line, err)
	}
	// A manual review still runs; only real-path data-loss, permission
	// and crash findings block.
	f.setAnswer(purpose(4) + "\n" + rvBlocker + "\nVERDICT: BLOCK\n")
	res := f.run(f.r.Root, "review", "u1", "--model", "opus")
	expect(t, "head 4", res, 1, []string{"Findings: 1 blocker(s), 0 suggestion(s), 1 follow-up(s)", "Review-head budget already spent"}, []string{"P1 a.go:1 — nil map write"})
}

func TestBackgroundReview(t *testing.T) {
	f := newRVFix(t)
	var spawned [][]string
	saved := review.Spawn
	review.Spawn = func(_ context.Context, argv []string, dir string, _ []string, log string) (int, error) {
		spawned = append(spawned, argv)
		return os.Getpid(), nil // the in-process child below records with this pid
	}
	defer func() { review.Spawn = saved }()

	h1 := f.r.Commit(f.wt, map[string]string{"a.go": "package a\n"}, "feat: a")
	if line, _ := startBackgroundReview(f.ctx("TRAIN_AUTO_REVIEW=off"), "u1", h1, false); line != "" {
		t.Fatal("TRAIN_AUTO_REVIEW=off starts nothing")
	}
	if line, _ := startBackgroundReview(f.ctx(), "u1", h1, true); line != "" {
		t.Fatal("a dirty tree starts nothing")
	}
	line, err := startBackgroundReview(f.ctx(), "u1", h1, false)
	if err != nil || !strings.HasPrefix(line, "L1 review of "+review.Short(h1)+" started alongside (log: ") || !strings.HasSuffix(line, "); blocking findings arrive as a note on this unit.") {
		t.Fatalf("start: %q %v", line, err)
	}
	exe, _ := os.Executable()
	if len(spawned) != 1 || strings.Join(spawned[0], " ") != strings.Join([]string{exe, "-C", f.r.Root, "review", "u1", "--at", h1}, " ") {
		t.Fatalf("spawned %q", spawned)
	}
	if rr := f.state().Units["u1"].ReviewRunning; rr == nil || rr.SHA != h1 || rr.PID != os.Getpid() {
		t.Fatalf("review_running %+v", rr)
	}
	if line, _ := startBackgroundReview(f.ctx(), "u1", h1, false); line != "" {
		t.Fatal("a review in flight is not started twice")
	}

	// The child: the session keeps working in its worktree, so the review
	// runs in a guarded checkout of the requested commit; a blocker arrives
	// as a note and review_running clears.
	f.r.Commit(f.wt, map[string]string{"b.go": "package a\n"}, "wip: the session moved on")
	var seen string
	f.answer = func(req runner.Request) runner.Result {
		seen = f.r.GitIn(req.Dir, "rev-parse", "HEAD")
		return runner.Result{Report: rvBlocker + "\nVERDICT: BLOCK\n"}
	}
	res := f.run(f.r.Root, "review", "u1", "--at", h1)
	expect(t, "background", res, 1, nil, []string{"BLOCK"})
	req := f.fake.Requests[0]
	if !req.ReadOnly || req.Dir == f.wt || !strings.HasPrefix(req.Dir, filepath.Join(f.r.WorktreeBase(), ".train-ops-")) || seen != h1 {
		t.Errorf("background request in %s at %s, want a checkout of %s", req.Dir, seen, h1)
	}
	if _, err := os.Stat(req.Dir); !os.IsNotExist(err) {
		t.Errorf("the background checkout must be removed: %v", err)
	}
	u := f.state().Units["u1"]
	if u.ReviewRunning != nil || u.Review.SHA != h1 || len(u.OpenNotes()) != 1 {
		t.Fatalf("after the background review: running %+v review %+v", u.ReviewRunning, u.Review)
	}
	if line, _ := startBackgroundReview(f.ctx(), "u1", h1, false); line != "" {
		t.Fatal("a reviewed head is not reviewed again")
	}

	// A failed child clears review_running too.
	h2 := f.r.GitIn(f.wt, "rev-parse", "HEAD")
	if line, _ := startBackgroundReview(f.ctx(), "u1", h2, false); line == "" {
		t.Fatal("start h2")
	}
	f.answer = func(runner.Request) runner.Result { return runner.Result{Code: 1} }
	expect(t, "failed child", f.run(f.r.Root, "review", "u1", "--at", h2), 1, nil, []string{"review failed (exit=1)"})
	if f.state().Units["u1"].ReviewRunning != nil {
		t.Fatal("review_running left behind")
	}

	// A background review overtaken by a newer review stays in history.
	if line, _ := startBackgroundReview(f.ctx(), "u1", h2, false); line == "" {
		t.Fatal("restart h2")
	}
	f.answer = func(runner.Request) runner.Result {
		f.run(f.r.Root, "review", "u1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h2)
		return runner.Result{Report: rvBlocker + "\nVERDICT: BLOCK\n"}
	}
	res = f.run(f.r.Root, "review", "u1", "--at", h2)
	expect(t, "overtaken", res, 0, []string{"was overtaken by a newer review; kept in history only."}, nil)
	st := f.state()
	u = st.Units["u1"]
	last := u.ReviewHistory[len(u.ReviewHistory)-1]
	if u.Review.Verdict != "pass" || last.Verdict != "block" || st.L1Status("u1", f.tree(h2), nil) != model.PASS || u.ReviewRunning != nil {
		t.Errorf("overtaken: review %+v last %+v", u.Review, last)
	}

	// Overtaken by a review of another tree: the overtaken review decides
	// nothing for its own tree, writes no receipt and spends no head.
	h3 := f.r.Commit(f.wt, map[string]string{"c.go": "package a\n"}, "feat: c")
	if line, _ := startBackgroundReview(f.ctx(), "u1", h3, false); line == "" {
		t.Fatal("start h3")
	}
	var h4 string
	f.answer = func(runner.Request) runner.Result {
		h4 = f.r.Commit(f.wt, map[string]string{"d.go": "package a\n"}, "feat: d")
		f.run(f.r.Root, "review", "u1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h4)
		return runner.Result{Report: rvBlocker + "\nVERDICT: BLOCK\n"}
	}
	expect(t, "overtaken by another tree", f.run(f.r.Root, "review", "u1", "--at", h3), 0, []string{"was overtaken by a newer review"}, nil)
	st = f.state()
	u = st.Units["u1"]
	if st.DecidedReview("u1", f.tree(h3), nil) != nil || st.L1Status("u1", f.tree(h3), nil) != model.UNKNOWN || u.Review.SHA != h4 || len(st.OpenBlockers("u1")) != 0 {
		t.Errorf("overtaken review of another tree decides: review %+v open %v", u.Review, st.OpenBlockers("u1"))
	}
	for _, c := range u.ReviewHeads {
		if c == f.tree(h3) {
			t.Error("an overtaken review spends no head")
		}
	}
	if rc, _ := f.l.Receipts().Latest(f.tree(h3), "L1"); rc != nil {
		t.Errorf("an overtaken review writes no receipt: %+v", rc)
	}

	// Nor is it a baseline: the next round builds on h4, the latest review
	// that decided; and h3 can still be reviewed in the background.
	h5 := f.r.Commit(f.wt, map[string]string{"e.go": "package a\n"}, "feat: e")
	f.setAnswer("Fine.\nVERDICT: PASS\n")
	expect(t, "after overtaken", f.run(f.r.Root, "review", "u1", "--model", "opus"), 0, nil, nil)
	p := f.fake.Requests[len(f.fake.Requests)-1].Prompt
	if !strings.Contains(p, "passed at `"+review.Short(h4)+"`") || !strings.Contains(p, "`git diff "+h4+".."+h5+"`") || strings.Contains(p, h3) {
		t.Errorf("baseline after an overtaken review:\n%s", p)
	}
	if line, _ := startBackgroundReview(f.ctx(), "u1", h3, false); line == "" {
		t.Error("an overtaken review does not suppress a background review of its commit")
	}
}

// The background guard is the real runner's: a reviewer that writes into
// its checkout is rejected, and it sees the requested commit.
func TestBackgroundReviewGuardWithRealRunner(t *testing.T) {
	f := newRVFix(t)
	h1 := f.r.Commit(f.wt, map[string]string{"a.go": "package a\n"}, "feat: a")
	f.r.Commit(f.wt, map[string]string{"b.go": "package a\n"}, "wip")
	real := func(args ...string) rvResult {
		var out, errb bytes.Buffer
		o := Options{Prog: rvProg, Env: f.r.Env("PATH=" + f.bin + ":/usr/bin:/bin"), Dir: f.r.Root, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb}
		return rvResult{Code: Main(o, args), Stdout: out.String(), Stderr: errb.String()}
	}
	expect(t, "mutating reviewer", real("review", "u1", "--at", h1, "--cmd", "cat >/dev/null; touch x.txt; echo 'VERDICT: PASS'"), 1, nil,
		[]string{"reviewer `cmd:cat` mutated worktree " + filepath.Join(f.r.WorktreeBase(), ".train-ops-"), "rejecting non-read-only review"})
	expect(t, "reads the requested commit", real("review", "u1", "--at", h1, "--cmd", "cat >/dev/null; echo \"head=$(git rev-parse HEAD)\"; echo 'VERDICT: PASS'"), 0,
		[]string{"head=" + h1, "PASSED for 'u1' @ " + review.Short(h1)}, nil)
}

// coupling fixture: train/0.1 with u1 boarded (one commit).
func newCouplingFix(t *testing.T) (*rvFix, string) {
	f := newRVFix(t)
	h1 := f.r.Commit(f.wt, map[string]string{"x/a.go": "package x\n"}, "feat: a")
	f.r.Branch("train/0.1", h1)
	f.seed(model.TrainSubject("train/0.1"), model.TrainStarted{Base: "origin/main", BaseSHA: f.fork, Activate: true})
	f.seed(model.UnitSubject("u1"), model.UnitBoarded{Train: "train/0.1", Entry: model.TrainUnit{Name: "u1", TrainSHAs: []string{h1}, Files: []string{"x/a.go"}, Summary: "feat: a"}})
	return f, h1
}

func TestCouplingSingleUnitAndLLM(t *testing.T) {
	f, h1 := newCouplingFix(t)
	res := f.run(f.r.Root, "coupling", "--train", "train/0.1")
	expect(t, "single", res, 0, []string{"L2 coupling auto-PASSED (Single-unit train (u1); covered by L1 review)."}, nil)
	tr := f.state().Train("train/0.1")
	if tr.Coupling.Verdict != "pass" || tr.Coupling.SHA != h1 || tr.Coupling.Content != f.tree(h1) || len(f.fake.Requests) != 0 {
		t.Fatalf("coupling %+v", tr.Coupling)
	}
	if rc := f.receipt(f.tree(h1), "L2"); rc.Result != model.PASS || rc.Level != model.LevelTrain || rc.Subject != model.TrainSubject("train/0.1") {
		t.Errorf("L2 receipt %+v", rc)
	}

	f.seed(model.UnitSubject("u2"), model.UnitCreated{Branch: "unit/u2", Worktree: filepath.Join(f.r.WorktreeBase(), "u2"), ForkPoint: f.fork})
	f.seed(model.UnitSubject("u2"), model.UnitBoarded{Train: "train/0.1", Entry: model.TrainUnit{Name: "u2", TrainSHAs: []string{h1}, Files: []string{"x/a.go", "y.go"}, Summary: "feat: b"}})
	res = f.run(f.r.Root, "coupling", "--train", "train/0.1", "--print-prompt")
	expect(t, "print prompt", res, 0, []string{"Boarded units:\n- `u1`", "\"x/a.go\": [\n      \"u1\",\n      \"u2\"\n    ]"}, nil)

	f.setAnswer("Units collide.\nVERDICT: BLOCK\n")
	res = f.run(f.r.Root, "coupling", "--train", "train/0.1", "--model", "opus")
	expect(t, "block", res, 1, []string{"Running L2 cross-unit coupling review (2 units, 1 shared files, 1 shared dirs)..."},
		[]string{"L2 coupling review BLOCKED; drop conflicting unit via `gtrain drop <unit> --restore-worktree` or fix."})
	req := f.fake.Requests[0]
	if !req.ReadOnly || !strings.HasPrefix(req.Dir, filepath.Join(f.r.WorktreeBase(), ".train-ops-")) {
		t.Errorf("L2 request %+v", req)
	}
	if _, err := os.Stat(req.Dir); !os.IsNotExist(err) {
		t.Errorf("the throwaway worktree must be removed: %v", err)
	}
	if f.state().Train("train/0.1").Coupling.Verdict != "block" || f.receipt(f.tree(h1), "L2").Result != model.FAIL {
		t.Error("L2 block recorded")
	}

	res = f.run(f.r.Root, "coupling", "--train", "train/0.1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", "train/0.1")
	expect(t, "record", res, 0, []string{"L2 coupling review PASSED @ " + review.Short(h1)}, nil)
}

// A train that carries only an upstream sync layer has no unit, but its
// hand-made merge and the commits above it had no L1 review: coupling
// reviews it instead of refusing an empty train.
func TestCouplingReviewsASyncOnlyTrain(t *testing.T) {
	f := newRVFix(t)
	merge := f.r.Commit(f.wt, map[string]string{"x/a.go": "package x\n"}, "Merge upstream")
	fix := f.r.Commit(f.wt, map[string]string{"x/b.go": "package x\n"}, "fix: hold on new upstream")
	f.r.Branch("train/0.1", fix)
	f.seed(model.TrainSubject("train/0.1"), model.TrainStarted{Base: "origin/main", BaseSHA: f.fork, Activate: true})
	res := f.run(f.r.Root, "coupling", "--train", "train/0.1")
	expect(t, "empty", res, 1, nil, []string{"train/0.1 has no boarded units"})

	f.seed(model.TrainSubject("train/0.1"), model.TrainSynced{MergeSHA: merge, VendorSHA: "v1"})
	res = f.run(f.r.Root, "coupling", "--train", "train/0.1", "--print-prompt")
	expect(t, "prompt", res, 0, []string{"Boarded units:\n(none: the train carries only its upstream sync layer)",
		"Review every commit above the merge in full, as an L1 review would (`git log --stat -p " + merge + ".." + fix + "`)"}, nil)

	f.setAnswer("The sync layer holds.\nFINDING: none\nVERDICT: PASS\n")
	res = f.run(f.r.Root, "coupling", "--train", "train/0.1", "--model", "opus")
	expect(t, "llm", res, 0, []string{"Running L2 cross-unit coupling review (0 units, 0 shared files, 0 shared dirs)...", "L2 coupling review PASSED @ " + review.Short(fix)}, nil)
	if len(f.fake.Requests) != 1 {
		t.Fatalf("a sync-only train is reviewed by the model, not auto-passed: %d requests", len(f.fake.Requests))
	}
	if tr := f.state().Train("train/0.1"); tr.Coupling.Verdict != "pass" || tr.Coupling.SHA != fix {
		t.Fatalf("coupling %+v", tr.Coupling)
	}

	// one unit boarded on the sync layer: still reviewed, not auto-passed
	unit := f.r.Commit(f.wt, map[string]string{"x/c.go": "package x\n"}, "fix: c")
	f.r.Git("branch", "-f", "train/0.1", unit)
	f.seed(model.UnitSubject("u1"), model.UnitBoarded{Train: "train/0.1", Entry: model.TrainUnit{Name: "u1", TrainSHAs: []string{unit}, Files: []string{"x/c.go"}, Summary: "fix: c"}})
	res = f.run(f.r.Root, "coupling", "--train", "train/0.1", "--model", "opus")
	expect(t, "one unit on a sync layer", res, 0, []string{"Running L2 cross-unit coupling review (1 units", "L2 coupling review PASSED @ " + review.Short(unit)}, nil)
	if len(f.fake.Requests) != 2 {
		t.Fatalf("a unit on a sync layer is reviewed by the model, not auto-passed: %d requests", len(f.fake.Requests))
	}
}

// An L2 review converges as L1 does: its blockers belong to the train, the
// next round continues from it, and open blockers decide the result.
func TestCouplingConverges(t *testing.T) {
	f, h1 := newCouplingFix(t)
	f.seed(model.UnitSubject("u2"), model.UnitCreated{Branch: "unit/u2", Worktree: filepath.Join(f.r.WorktreeBase(), "u2"), ForkPoint: f.fork})
	f.seed(model.UnitSubject("u2"), model.UnitBoarded{Train: "train/0.1", Entry: model.TrainUnit{Name: "u2", TrainSHAs: []string{h1}, Files: []string{"y.go"}, Summary: "feat: b"}})
	const train = "train/0.1"

	// Round 1: one blocker with all the evidence L2 asks for; one that is a
	// unit's own defect, one off the real path and one whose repro names no
	// command (suggestions); one remark. No repro is run: the marker the
	// first one would leave never appears.
	marker := filepath.Join(t.TempDir(), "repro-ran")
	f.setAnswer("u1 and u2 disagree.\n" +
		"FINDING: P1 | x/a.go:1 | u1 and u2 both take the lock | category=crash | trigger=two requests | repro=touch " + marker + " | real-path=yes | introduced=new\n" +
		"FINDING: P1 | x/a.go:2 | u2 alone drops the error | category=crash | trigger=restart | repro=false | real-path=yes | introduced=pre_existing\n" +
		"FINDING: P1 | x/a.go:3 | unreachable branch | category=crash | trigger=never | repro=false | real-path=no | introduced=new\n" +
		"FINDING: P1 | x/a.go:4 | made-up tool | category=crash | trigger=restart | repro=no-such-tool-xyz --check | real-path=yes | introduced=new\n" +
		"FINDING: P2 | y.go:1 | naming\nVERDICT: BLOCK\n")
	res := f.run(f.r.Root, "coupling", "--train", train, "--model", "opus")
	expect(t, "round 1", res, 1, []string{"Findings: 1 blocker(s), 4 suggestion(s), 0 follow-up(s)"},
		[]string{"demoted unrunnable repro to suggestion: x/a.go:4", "  P1 x/a.go:1 — u1 and u2 both take the lock", "L2 coupling review BLOCKED"})
	if exists(marker) {
		t.Fatal("the reviewer's repro command was run on the host")
	}
	if p := f.fake.Requests[0].Prompt; strings.Contains(p, "Previous L2 Review") || strings.Contains(p, "PRIOR:") || !strings.Contains(p, "FINDING: P<n>") {
		t.Errorf("round 1 prompt:\n%s", p)
	}
	st := f.state()
	open := st.OpenTrainBlockers(train)
	if len(open) != 1 || open[0].Where != "x/a.go:1" || len(st.OpenBlockers("u1"))+len(st.OpenBlockers("u2")) != 0 ||
		st.L2Status(st.Train(train)) != model.FAIL || f.receipt(f.tree(h1), "L2").Result != model.FAIL {
		t.Fatalf("round 1: %+v", open)
	}
	report1 := st.Train(train).Coupling.ReportPath

	// The train changes. Round 2 is told what the last round said and what
	// changed since, and accounts for the open blocker; its own finding
	// has no repro, so the BLOCK it ends with does not block.
	h2 := f.r.Commit(f.wt, map[string]string{"x/a.go": "package x\n\nvar fixed = true\n"}, "fix: lock order")
	f.r.Git("branch", "-f", train, h2)
	f.setAnswer("Lock order is fixed.\nFINDING: P1 | y.go:3 | unclear ownership\nPRIOR: B1 | fixed | the lock is taken once\nVERDICT: BLOCK\n")
	res = f.run(f.r.Root, "coupling", "--train", train, "--model", "opus")
	expect(t, "round 2", res, 0, []string{"Findings: 0 blocker(s), 1 suggestion(s), 0 follow-up(s)", "L2 coupling review PASSED @ " + review.Short(h2)},
		[]string{"the reviewer blocked, but no finding is an open blocker"})
	p := f.fake.Requests[1].Prompt
	for _, x := range []string{
		"## Previous L2 Review (round 1 at `" + review.Short(h1) + "`: BLOCK)\nu1 and u2 disagree.",
		"`git diff " + h1 + " " + h2 + "` touches units `u1`",
		"- B1: P1 `x/a.go:1` — u1 and u2 both take the lock (category crash; trigger: two requests; repro: `touch " + marker + "`)",
		"`PRIOR: <id> | fixed|refuted|open | <evidence>`",
	} {
		if !strings.Contains(p, x) {
			t.Errorf("round 2 prompt lacks %q:\n%s", x, p)
		}
	}
	st = f.state()
	tr := st.Train(train)
	if len(st.OpenTrainBlockers(train)) != 0 || st.L2Status(tr) != model.PASS || tr.Coupling.Verdict != model.VerdictBlock || tr.Coupling.Round != 2 ||
		len(tr.CouplingHeads) != 2 || f.receipt(f.tree(h2), "L2").Result != model.PASS || tr.Coupling.ReportPath == report1 {
		t.Fatalf("round 2: %+v", tr.Coupling)
	}
	body, err := dlvBody(f.ctx(), train, h2)
	if err != nil || !strings.Contains(body, "**L2 cross-unit coupling review**: PASS (no blocker open; the rest are follow-ups)") {
		t.Fatalf("PR body: %v\n%s", err, body)
	}
	// `status --json` carries the same answer beside the reviewer's verdict.
	var view struct {
		Trains map[string]struct {
			Coupling struct {
				Verdict string
				Result  model.Result
			}
		}
	}
	if err := json.Unmarshal([]byte(f.run(f.r.Root, "status", "--json").Stdout), &view); err != nil {
		t.Fatal(err)
	}
	if c := view.Trains[train].Coupling; c.Verdict != model.VerdictBlock || c.Result != model.PASS {
		t.Fatalf("status --json coupling: %+v", c)
	}
	// A PR body for another head does not show this review as its own.
	h3 := f.r.Commit(f.wt, map[string]string{"new.txt": "new\n"}, "feat: more")
	if body, err = dlvBody(f.ctx(), train, h3); err != nil || strings.Contains(body, "coupling review**: PASS") ||
		!strings.Contains(body, "**L2 cross-unit coupling review**: PENDING on `"+review.Short(h3)+"` (last review: BLOCK at `"+review.Short(h2)+"`)") {
		t.Fatalf("PR body of another head: %v\n%s", err, body)
	}

	// A BLOCK in prose only still stands, and so does a recorded one.
	f.setAnswer("These units cannot ship together.\nVERDICT: BLOCK\n")
	expect(t, "prose block", f.run(f.r.Root, "coupling", "--train", train, "--model", "opus"), 1, nil, []string{"L2 coupling review BLOCKED"})
	expect(t, "record block", f.run(f.r.Root, "coupling", "--train", train, "--record", "block", "--reviewer", "opus"), 1, nil, []string{"L2 coupling review BLOCKED"})
	if st = f.state(); st.L2Status(st.Train(train)) != model.FAIL || len(st.Train(train).CouplingHeads) != 2 {
		t.Fatalf("a block without findings stands: %+v", st.Train(train).Coupling)
	}
}

// At the last budgeted train content the blockers that are not critical
// become follow-ups: the train passes L2 and its PR lists them.
func TestCouplingBudget(t *testing.T) {
	f, h := newCouplingFix(t)
	f.seed(model.UnitSubject("u2"), model.UnitCreated{Branch: "unit/u2", Worktree: filepath.Join(f.r.WorktreeBase(), "u2"), ForkPoint: f.fork})
	f.seed(model.UnitSubject("u2"), model.UnitBoarded{Train: "train/0.1", Entry: model.TrainUnit{Name: "u2", TrainSHAs: []string{h}, Files: []string{"y.go"}, Summary: "feat: b"}})
	const train = "train/0.1"
	blocker := func(n int) string {
		return fmt.Sprintf("Round %d.\nFINDING: P1 | x/a.go:%d | contract drift %d | category=purpose | trigger=always | repro=false | real-path=yes | introduced=new\nVERDICT: BLOCK\n", n, n, n)
	}
	for n := 1; n <= 2; n++ {
		f.setAnswer(blocker(n))
		expect(t, fmt.Sprintf("round %d", n), f.run(f.r.Root, "coupling", "--train", train, "--model", "opus"), 1, nil, []string{"L2 coupling review BLOCKED"})
		h = f.r.Commit(f.wt, map[string]string{"x/a.go": fmt.Sprintf("package x\n\nconst n = %d\n", n)}, "fix")
		f.r.Git("branch", "-f", train, h)
	}
	f.setAnswer(blocker(3))
	res := f.run(f.r.Root, "coupling", "--train", train, "--model", "opus")
	expect(t, "round 3", res, 0, []string{
		"L2 review budget spent (3 of 3 train contents): only real-path data-loss, permission and crash findings block now; the rest are follow-ups listed in the train's PR.",
		"L2 coupling review PASSED @ " + review.Short(h)}, nil)
	st := f.state()
	if n := len(st.TrainFindings(train, model.FindingFollowup, "open")); n != 3 || len(st.OpenTrainBlockers(train)) != 0 || st.Train(train).Exhausted[model.BudgetCouplingHeads] == "" {
		t.Fatalf("round 3: %d follow-ups, exhausted %v", n, st.Train(train).Exhausted)
	}
	body, err := dlvBody(f.ctx(), train, h)
	if err != nil || !strings.Contains(body, "## Follow-up Findings\n\n- `L2` P1 `x/a.go:1`: contract drift 1\n- `L2` P1 `x/a.go:2`: contract drift 2\n- `L2` P1 `x/a.go:3`: contract drift 3\n") {
		t.Fatalf("PR body: %v\n%s", err, body)
	}

	// Past the budget the prompt says so, and a crash on a real path still blocks.
	h = f.r.Commit(f.wt, map[string]string{"x/a.go": "package x\n\nconst n = 4\n"}, "fix")
	f.r.Git("branch", "-f", train, h)
	f.setAnswer("FINDING: P0 | x/a.go:4 | nil map write | category=crash | trigger=empty input | repro=false | real-path=yes | introduced=new\nVERDICT: BLOCK\n")
	res = f.run(f.r.Root, "coupling", "--train", train, "--model", "opus")
	expect(t, "round 4", res, 1, []string{"L2 review budget already spent: only real-path data-loss, permission and crash findings block this round."},
		[]string{"  P0 x/a.go:4 — nil map write", "L2 coupling review BLOCKED"})
	if p := f.fake.Requests[3].Prompt; !strings.Contains(p, "used its L2 review budget (content 4 of 3)") {
		t.Errorf("round 4 prompt:\n%s", p)
	}
}

// A review that another one overtook accounted for blockers it never saw:
// it stays in history, and the newer review's blockers stay open.
func TestCouplingOvertaken(t *testing.T) {
	f, h := newCouplingFix(t)
	const train = "train/0.1"
	tree := f.tree(h)
	f.mu.Lock()
	f.answer = func(runner.Request) runner.Result {
		// While this review runs, another one of the same head blocks.
		ev := model.MustNew(model.TrainSubject(train), model.ReviewFinished{Level: model.ReviewL2, SHA: h, Verdict: model.VerdictBlock, Converges: true,
			Items: []model.FindingItem{{P: "P1", Where: "x/a.go:1", Title: "u1 and u2 disagree", Category: "crash", Trigger: "both run", Repro: "false", RealPath: true, Introduced: "new"}}})
		ev.Actor, ev.Content = rvOwner, tree
		if _, err := rules.Commit(f.l, ev, policy.Default()); err != nil {
			t.Error(err)
		}
		return runner.Result{Report: "Clean.\nVERDICT: PASS\n"}
	}
	f.mu.Unlock()
	res := f.run(f.r.Root, "coupling", "--train", train, "--force-llm", "--model", "opus")
	expect(t, "overtaken", res, 1, []string{"was overtaken by a newer review; kept in history only."}, []string{"  P1 x/a.go:1 — u1 and u2 disagree", "L2 coupling review BLOCKED"})
	st := f.state()
	tr := st.Train(train)
	if st.L2Status(tr) != model.FAIL || len(st.OpenTrainBlockers(train)) != 1 || tr.Coupling.Verdict != model.VerdictBlock || tr.Coupling.Round != 1 {
		t.Fatalf("the overtaken PASS decided: %+v", tr.Coupling)
	}
	if rc, _ := f.l.Receipts().Latest(tree, "L2"); rc != nil {
		t.Fatalf("an overtaken review writes no receipt: %+v", rc)
	}
	evs := f.events(model.TypeReviewFinished)
	if p, _ := model.Decode[model.ReviewFinished](evs[len(evs)-1]); !p.Overtaken || p.Verdict != model.VerdictPass {
		t.Fatalf("history keeps the overtaken review: %+v", p)
	}
}

func TestCouplingStaleTrain(t *testing.T) {
	f, _ := newCouplingFix(t)
	f.seed(model.TrainSubject("train/0.1"), model.TrainStale{Reason: "train/0.0 landed"})
	expect(t, "--no-restack", f.run(f.r.Root, "coupling", "--train", "train/0.1", "--no-restack"), 0, []string{"auto-PASSED"}, nil)

	wired := rvRestackStale
	defer func() { rvRestackStale = wired }()
	var called []string
	rvRestackStale = func(c *Ctx, tr *state.Train) error { called = append(called, tr.Branch); return nil }
	expect(t, "hook", f.run(f.r.Root, "coupling", "--train", "train/0.1"), 0, []string{"auto-PASSED"}, nil)
	if len(called) != 1 || called[0] != "train/0.1" {
		t.Errorf("restack hook calls %v", called)
	}
	rvRestackStale = nil
	expect(t, "unwired", f.run(f.r.Root, "coupling", "--train", "train/0.1"), 1, nil,
		[]string{"train/0.1 is stale (train/0.0 landed); replay it first with `gtrain restack train/0.1`, or pass --no-restack to review it as it is"})

	// Wired, a stale train is replayed onto its base first.
	rvRestackStale = wired
	expect(t, "stale", f.run(f.r.Root, "coupling", "--train", "train/0.1"), 0,
		[]string{"train/0.1 is stale (train/0.0 landed); replaying it first...", "Restacked train/0.1 onto origin/main", "auto-PASSED"}, nil)
}

func TestReviewSmallTierAndCleanRebaseInherit(t *testing.T) {
	f := newRVFix(t)
	h1 := f.r.Commit(f.wt, map[string]string{"docs/note.md": "hello\n"}, "docs: add note")
	f.setAnswer("Clean.\nFINDING: none\nVERDICT: PASS\n")
	res := f.run(f.r.Root, "review", "u1")
	expect(t, "small tier pass", res, 0, []string{"tier=S", "L1 review (round 1) PASSED for 'u1' @ " + review.Short(h1)}, nil)
	if len(f.fake.Requests) != 1 || f.fake.Requests[0].Backend.Model != "gpt-6.3-astra" {
		t.Fatalf("small tier backend = %+v, want %s (Codex stays at high)", f.fake.Requests, "gpt-6.3-astra")
	}

	// Amend commit message (new SHA, identical net patch): must inherit PASS without calling reviewer.
	f.r.GitIn(f.wt, "commit", "--amend", "-m", "docs: add note (reworded)")
	h2 := f.r.GitIn(f.wt, "rev-parse", "HEAD")
	if h2 == h1 {
		t.Fatal("expected new SHA after amend")
	}
	res = f.run(f.r.Root, "review", "u1")
	expect(t, "clean rebase inherit", res, 0, []string{"Inherited L1 PASS from " + review.Short(h1), "L1 review (round 2) PASSED for 'u1' @ " + review.Short(h2)}, nil)
	if len(f.fake.Requests) != 1 {
		t.Fatalf("reviewer called %d times, want 1 (should inherit PASS on unchanged patch)", len(f.fake.Requests))
	}
}

func TestReviewVerifierEnabledByDefaultAndMediumTier(t *testing.T) {
	f := newRVFix(t)
	// Build a medium-tier code diff (>80 lines in non-low-risk Go file).
	var big strings.Builder
	big.WriteString("package a\n")
	for i := 0; i < 95; i++ {
		fmt.Fprintf(&big, "func f%d() int { return %d }\n", i, i)
	}
	f.r.Commit(f.wt, map[string]string{"a.go": big.String()}, "feat: add medium module")
	call := 0
	f.answer = func(req runner.Request) runner.Result {
		call++
		if call == 1 {
			return runner.Result{Report: rvBlocker + "\nVERDICT: BLOCK\n"}
		}
		return runner.Result{Report: "VERIFY: V1 | refuted | guarded by caller\n"}
	}
	// With default env (no TRAIN_REVIEW_VERIFY=0), Verifier runs automatically
	// with fast codex low model and refutes the false-positive blocker.
	res := f.runEnv(f.r.Root, nil, "review", "u1")
	expect(t, "default verifier refutes", res, 0, []string{"tier=M", "PASSED for 'u1'"}, []string{"verifier (codex:gpt-6.3-astra) refuted blocker"})
	if len(f.fake.Requests) != 2 {
		t.Fatalf("requests = %d, want 2 (primary + verifier)", len(f.fake.Requests))
	}
	if f.fake.Requests[0].Backend.Model != "gpt-6.3-astra" {
		t.Fatalf("M-tier primary model = %s, want %s", f.fake.Requests[0].Backend.Model, "gpt-6.3-astra")
	}
	if f.fake.Requests[1].Backend.Model != "gpt-6.3-astra" {
		t.Fatalf("verifier model = %s, want %s (Codex stays at high)", f.fake.Requests[1].Backend.Model, "gpt-6.3-astra")
	}
}

// TestReviewModelFromConfig pins that the reviewer comes from the model
// configuration: a changed file changes the model handed to the runner (the
// tier's entry, the Codex effort as its suffix), and with no configuration
// and no agent role to fall back to the review fails naming the key.
func TestReviewModelFromConfig(t *testing.T) {
	f := newRVFix(t)
	f.r.Commit(f.wt, map[string]string{"docs/note.md": "hello\n"}, "docs: add note")
	cfg := filepath.Join(f.r.Home, ".config", "gtrain", "models.yaml")
	if err := os.WriteFile(cfg, []byte("review:\n  l1:\n    S:\n      - {runner: agy, model: not-installed}\n      - {runner: codex, model: small-tier-model, effort: medium}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := f.run(f.r.Root, "review", "u1")
	expect(t, "configured S tier", res, 0, []string{"tier=S, reviewer=codex:small-tier-model-medium)"}, nil)
	if len(f.fake.Requests) != 1 || f.fake.Requests[0].Backend != (runner.Backend{Runner: runner.Codex, Model: "small-tier-model-medium"}) {
		t.Fatalf("requests %+v", f.fake.Requests)
	}

	// $GTRAIN_MODELS names another file and wins over ~/.config.
	other := filepath.Join(t.TempDir(), "models.yaml")
	if err := os.WriteFile(other, []byte("review:\n  l1:\n    S: {runner: claude, model: env-file-model}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.r.Commit(f.wt, map[string]string{"docs/note.md": "hello again\n"}, "docs: edit note")
	res = f.runEnv(f.r.Root, []string{"TRAIN_REVIEW_VERIFY=0", "GTRAIN_MODELS=" + other}, "review", "u1")
	expect(t, "GTRAIN_MODELS", res, 0, []string{"reviewer=claude:env-file-model)"}, nil)
	if got := f.fake.Requests[len(f.fake.Requests)-1].Backend; got != (runner.Backend{Runner: runner.Claude, Model: "env-file-model"}) {
		t.Fatalf("GTRAIN_MODELS backend %+v", got)
	}

	// No file and no agent role: an error naming the key, no model run.
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	n := len(f.fake.Requests)
	f.r.Commit(f.wt, map[string]string{"docs/note.md": "third\n"}, "docs: edit note again")
	res = f.run(f.r.Root, "review", "u1")
	if res.Code == 0 || !strings.Contains(res.Stderr, "no model configured for `review.l1.S`") || !strings.Contains(res.Stderr, "role \"analyst\"") {
		t.Fatalf("missing config: exit %d\nstdout:\n%s\nstderr:\n%s", res.Code, res.Stdout, res.Stderr)
	}
	if len(f.fake.Requests) != n {
		t.Fatalf("a reviewer ran without configuration: %+v", f.fake.Requests[n:])
	}

	// An agent role answers for a key the file does not set.
	roles := filepath.Join(f.r.Home, ".config", "gtrain", "roles")
	if err := os.MkdirAll(roles, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roles, "analyst.toml"), []byte("description = \"x\"\nbackend = \"openai\"\nmodel = \"role-model\"\neffort = \"xhigh\"\nprompt = \"\"\"\nmodel = \"not this\"\n\"\"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res = f.run(f.r.Root, "review", "u1")
	expect(t, "role fallback", res, 0, []string{"reviewer=codex:role-model-xhigh)"}, nil)
}

const l2Train = "train/0.1"

func l2Line(category, trigger, repro string) string {
	return fmt.Sprintf("FINDING: P1 | x/a.go:1 | u1 and u2 disagree | category=%s | trigger=%s | repro=%s | real-path=yes | introduced=new\n",
		category, trigger, repro)
}

func l2Run(f *rvFix, report string, extra ...string) rvResult {
	f.setAnswer(report)
	args := []string{"coupling", "--train", l2Train, "--force-llm", "--model", "opus"}
	return f.run(f.r.Root, append(args, extra...)...)
}

// l2Move gives the train a new head with another tree.
func l2Move(f *rvFix, content string) string {
	head := f.r.Commit(f.wt, map[string]string{"l2.txt": content}, "change train")
	f.r.Git("branch", "-f", l2Train, head)
	return head
}

func l2Commit(f *rvFix, head string, payload model.ReviewFinished) {
	f.t.Helper()
	payload.Level, payload.SHA = model.ReviewL2, head
	ev := model.MustNew(model.TrainSubject(l2Train), payload)
	ev.Actor, ev.Content = rvOwner, f.tree(head)
	if _, err := rules.Commit(f.l, ev, policy.Default()); err != nil {
		f.t.Fatal(err)
	}
}

// At the last budgeted content a report repeats the open purpose blocker
// and adds a crash at the same line: the crash is another finding and
// still blocks.
func TestCouplingKeepsACrashAtTheLineOfAnOlderBlocker(t *testing.T) {
	f, _ := newCouplingFix(t)
	purpose := l2Line("purpose", "contract mismatch", "false")
	expect(t, "first BLOCK", l2Run(f, purpose+"VERDICT: BLOCK\n"), 1, nil, nil)
	l2Move(f, "second tree")
	expect(t, "second BLOCK", l2Run(f, purpose+"VERDICT: BLOCK\n"), 1, nil, nil)
	l2Move(f, "third tree")
	crash := l2Line("crash", "callback runs before initialization", "false")
	expect(t, "crash on the last budgeted tree",
		l2Run(f, purpose+crash+"PRIOR: B1 | open | contract still differs\nVERDICT: BLOCK\n"), 1, nil, nil)
	open := f.state().OpenTrainBlockers(l2Train)
	if len(open) != 1 || open[0].Category != "crash" {
		t.Fatalf("open blockers: %+v", open)
	}
}

// A BLOCK that names no finding stands, whatever its PRIOR lines closed.
func TestCouplingBlockWithOnlyPriorLinesStands(t *testing.T) {
	f, _ := newCouplingFix(t)
	expect(t, "seed BLOCK", l2Run(f, l2Line("crash", "old trigger", "false")+"VERDICT: BLOCK\n"), 1, nil, nil)
	l2Move(f, "fixed old defect")
	expect(t, "BLOCK without findings",
		l2Run(f, "FINDING: none\nPRIOR: B1 | fixed | old trigger is gone\nVERDICT: BLOCK\n"), 1, nil, nil)
	if open := f.state().OpenTrainBlockers(l2Train); len(open) != 0 {
		t.Fatalf("the PRIOR line did not close the old blocker: %+v", open)
	}
}

// The automatic pass of a single-unit train answers with what the ledger
// says when a BLOCK of the same content was recorded while it ran.
func TestCouplingAutoPassOvertakenByABlock(t *testing.T) {
	f, head := newCouplingFix(t)
	c := f.ctx()
	c.Args = newArgs()
	injected := false
	c.Now = func() time.Time {
		files, _ := os.ReadDir(filepath.Join(c.Ledger.LogsDir(), "reviews"))
		if !injected && len(files) > 0 {
			injected = true
			l2Commit(f, head, model.ReviewFinished{Converges: true, Verdict: model.VerdictBlock})
		}
		return time.Now()
	}
	err := runCoupling(c)
	st := f.state()
	if !injected || st.L2Status(st.Train(l2Train)) != model.FAIL {
		t.Fatal("fixture did not commit the winning BLOCK")
	}
	if err == nil {
		t.Fatal("the automatic pass returned success despite the winning BLOCK")
	}
}

// Past the budget with every earlier content clean, the first finding the
// budget keeps from blocking tells the owner, once.
func TestCouplingBudgetEventAfterCleanContents(t *testing.T) {
	f, _ := newCouplingFix(t)
	p := filepath.Join(f.r.Root, ".train", "policy")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("review:\n  l2:\n    max_heads: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	expect(t, "first PASS", l2Run(f, "VERDICT: PASS\n"), 0, nil, nil)
	l2Move(f, "second tree")
	expect(t, "second PASS", l2Run(f, "VERDICT: PASS\n"), 0, nil, nil)
	for _, tree := range []string{"third tree", "fourth tree"} {
		l2Move(f, tree)
		expect(t, "follow-up", l2Run(f, l2Line("purpose", tree, "false")+"VERDICT: BLOCK\n", "--as", rvOwner), 0, nil, nil)
	}
	if n := len(f.events(model.TypeBudgetExhausted)); n != 1 {
		t.Errorf("budget events = %d, want 1", n)
	}
	events, err := f.l.Read()
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Load(f.r.Root, f.l.Dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := rules.Replay(events, 1, pol); err != nil || !d.Empty() {
		t.Fatalf("same-rule replay differed: %+v, %v", d, err)
	}
}

// An unidentified caller on an unsealed train: the budget event names
// whoever started the train.
func TestCouplingBudgetOwnerIsTheTrainStarter(t *testing.T) {
	f, _ := newCouplingFix(t)
	for i, tree := range []string{"first", "second", "third"} {
		if i != 0 {
			l2Move(f, tree)
		}
		l2Run(f, l2Line("purpose", "contract mismatch", "false")+"VERDICT: BLOCK\n")
	}
	events := f.events(model.TypeBudgetExhausted)
	if len(events) != 1 {
		t.Fatalf("budget events = %d", len(events))
	}
	p, err := model.Decode[model.BudgetExhausted](events[0])
	if err != nil || p.Owner != rvOwner {
		t.Fatalf("budget did not name the train's starter: %+v, %v", p, err)
	}
}

// A decided PASS recorded before the convergence rule is still what the
// next round continues from.
func TestCouplingContinuesFromAReviewBeforeTheRule(t *testing.T) {
	f, old := newCouplingFix(t)
	report := filepath.Join(t.TempDir(), "old-report.md")
	if err := os.WriteFile(report, []byte("Previous PASS report body."), 0o644); err != nil {
		t.Fatal(err)
	}
	l2Commit(f, old, model.ReviewFinished{Verdict: model.VerdictPass, ReportPath: report})
	head := l2Move(f, "new tree")
	res := f.run(f.r.Root, "coupling", "--train", l2Train, "--print-prompt")
	expect(t, "continuation", res, 0, []string{"Previous PASS report body.", "git diff " + old + " " + head}, nil)
	if tr := f.state().Train(l2Train); len(tr.CouplingHeads) != 0 || tr.Coupling.Round != 0 {
		t.Fatalf("a review before the rule spent a head or took a round: %+v", tr.Coupling)
	}
}

// status binds the L2 result to the head's tree, as the gates do.
func TestStatusBindsL2ToTheHeadsTree(t *testing.T) {
	f, _ := newCouplingFix(t)
	expect(t, "review", l2Run(f, "FINDING: P2 | x/a.go:1 | suggestion\nVERDICT: BLOCK\n"), 0, nil, nil)
	same := f.r.Commit(f.wt, nil, "same tree, different commit")
	f.r.Git("branch", "-f", l2Train, same)
	var view struct {
		Trains map[string]struct {
			Coupling struct{ Result model.Result }
		}
	}
	read := func() model.Result {
		t.Helper()
		res := f.run(f.r.Root, "status", "--json")
		if err := json.Unmarshal([]byte(res.Stdout), &view); err != nil {
			t.Fatal(err)
		}
		return view.Trains[l2Train].Coupling.Result
	}
	if res := f.run(f.r.Root, "status"); res.Code != 0 || !strings.Contains(res.Stdout, "L2=PASS") || read() != model.PASS {
		t.Errorf("a new commit of the same tree lost the PASS: %s %s", res.Stdout, res.Stderr)
	}
	l2Move(f, "different tree")
	if res := f.run(f.r.Root, "status"); !strings.Contains(res.Stdout, "L2=-") || read() != "" {
		t.Fatalf("a PASS shown for a tree that was not reviewed: %q\n%s", read(), res.Stdout)
	}
}

func TestReviewRepositoryGuidance(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(fmt.Sprintf("present=%t", present), func(t *testing.T) {
			f := newRVFix(t)
			files := map[string]string{"seed.go": "package seed\n"}
			const rule = "Check that seed identifiers remain unique."
			if present {
				files["AGENTS.md"] = "## Code Review Rules\n" + rule
			}
			head := f.r.Commit(f.wt, files, "feat: add seed")
			f.r.WriteFile(f.r.Root, "AGENTS.md", "Wrong checkout")
			f.r.Branch("train/sample", head)
			f.seed(model.TrainSubject("train/sample"), model.TrainStarted{Base: "origin/main", BaseSHA: f.fork, Activate: true})
			expect(t, "unit", f.run(f.r.Root, "review", "u1", "--no-dual"), 0, nil, nil)
			f.seed(model.UnitSubject("u1"), model.UnitBoarded{Train: "train/sample", Entry: model.TrainUnit{Name: "u1", TrainSHAs: []string{head}, Files: []string{"seed.go"}}})
			expect(t, "train", f.run(f.r.Root, "coupling", "--train", "sample", "--force-llm"), 0, nil, nil)
			if len(f.fake.Requests) != 2 {
				t.Fatalf("got %d reviews", len(f.fake.Requests))
			}
			for _, req := range f.fake.Requests {
				if strings.Contains(req.Prompt, rule) != present || strings.Contains(req.Prompt, "Wrong checkout") {
					t.Errorf("incorrect repository guidance for %s", req.Label())
				}
			}
		})
	}
}
