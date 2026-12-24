package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

const dlvAgent = "agent:codex-abcd1234"

// dlvEnv is one sandbox repo with a Go-managed train/0.2.0 carrying unit u1.
type dlvEnv struct {
	t      *testing.T
	r      *testutil.Repo
	forge  *forge.Fake
	judge  func(judge.Input) judge.Verdict
	tip    string
	stdin  io.Reader
	noFake bool // use the real forge routing (unknown remote: git push only)
}

func dlvSetup(t *testing.T) *dlvEnv {
	t.Helper()
	r := testutil.NewRepo(t)
	mainSHA := r.RevParse("main")
	r.Branch("train/0.2.0", "main")
	r.Git("checkout", "-q", "train/0.2.0")
	tip := r.Commit(r.Root, map[string]string{"orchard/a.go": "package orchard\n"}, "fix(orchard): a")
	r.Git("checkout", "-q", "main")
	r.Git("update-ref", "refs/train/units/u1", tip)
	e := &dlvEnv{t: t, r: r, forge: forge.NewFake(forge.Forgejo), tip: tip,
		judge: func(in judge.Input) judge.Verdict { return dlvVerdict(in, model.PASS) }}
	e.seed(
		dlvEv(model.TrainSubject("train/0.2.0"), model.TrainStarted{Base: "origin/main", BaseSHA: mainSHA, Activate: true}),
		dlvEv(model.UnitSubject("u1"), model.UnitCreated{Branch: "unit/u1", TargetTrain: "train/0.2.0"}),
		dlvEv(model.UnitSubject("u1"), model.UnitBoarded{Train: "train/0.2.0", Entry: model.TrainUnit{
			Name: "u1", Files: []string{"orchard/a.go"}, Summary: "fix(orchard): a", TrainSHAs: []string{tip}, ReviewSHA: tip, Reviewer: "codex"}}),
	)
	return e
}

func dlvEv(subj model.Subject, p model.Payload) model.Event {
	ev := model.MustNew(subj, p)
	ev.Actor = dlvAgent
	return ev
}

func dlvVerdict(in judge.Input, res model.Result, items ...judge.Item) judge.Verdict {
	return judge.Verdict{Gate: in.Gate, Subject: in.Subject, Content: in.Content, Result: res, Items: append([]judge.Item{}, items...)}
}

func (e *dlvEnv) seed(evs ...model.Event) {
	e.t.Helper()
	l, err := ledger.Open(e.r.StateDir)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := rules.CommitAll(l, evs, policy.Default()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *dlvEnv) state() *state.State {
	e.t.Helper()
	l, err := ledger.Open(e.r.StateDir)
	if err != nil {
		e.t.Fatal(err)
	}
	st, err := l.State()
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

func (e *dlvEnv) count(typ string) int {
	l, _ := ledger.Open(e.r.StateDir)
	evs, err := l.Read()
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

func (e *dlvEnv) run(args ...string) result {
	e.t.Helper()
	var out, errb bytes.Buffer
	o := Options{Prog: "gtrain", Env: e.r.Env(), Dir: e.r.Root, Stdout: &out, Stderr: &errb, Stdin: e.stdin,
		Sink: &sink.Fake{}, Judge: judge.Func(e.judge)}
	if o.Stdin == nil {
		o.Stdin = strings.NewReader("")
	}
	if !e.noFake {
		o.Forge = e.forge
	}
	code := Main(o, args)
	return result{code, out.String(), errb.String()}
}

func (e *dlvEnv) must(args ...string) result {
	e.t.Helper()
	res := e.run(args...)
	if res.code != 0 {
		e.t.Fatalf("%v: exit %d\nstdout:\n%s\nstderr:\n%s", args, res.code, res.stdout, res.stderr)
	}
	return res
}

func TestDispatchCreatesThePRAndSeals(t *testing.T) {
	e := dlvSetup(t)
	res := e.must("dispatch")
	url := "https://forge.test/demo/sample/pulls/1"
	want := url + "\nDispatched train/0.2.0 (1 units) -> " + url + "\n" +
		"train/0.2.0 is now sealed: it only takes fixes (`gtrain board <unit> --fix`) and drops. Collect what comes next with `gtrain start <name> --stack 0.2.0`.\n"
	if res.stdout != want {
		t.Fatalf("stdout\n%s\nwant\n%s", res.stdout, want)
	}
	if len(e.forge.Pushed) != 1 || e.forge.Pushed[0].Branch != "train/0.2.0" || e.forge.PRs[1].Title != "fix(orchard): a" || !e.forge.PRs[1].Draft {
		t.Fatalf("forge: pushed %+v prs %+v", e.forge.Pushed, e.forge.PRs[1])
	}
	tr := e.state().Train("train/0.2.0")
	if tr.Status != state.TrainDispatched || tr.PR != (model.PR{Host: "forgejo", Number: 1, URL: url, Draft: true}) || !tr.Sealed() {
		t.Fatalf("train %+v", tr)
	}
	body, err := os.ReadFile(filepath.Join(e.r.StateDir, "logs", "go", "pr-body-0.2.0.md"))
	if err != nil || !strings.Contains(string(body), "| `u1` | `"+e.tip[:10]+"` | fix(orchard): a | PASS (r1 `"+e.tip[:10]+"` via codex) |") ||
		!strings.Contains(string(body), "NOT RUN on `"+e.tip[:10]+"`") {
		t.Fatalf("body %v:\n%s", err, body)
	}

	// Again: the same PR is updated, nothing is created, the seal is not repeated.
	res = e.must("dispatch")
	if res.stdout != "Dispatched train/0.2.0 (1 units) -> "+url+"\n" || len(e.forge.PRs) != 1 || e.forge.Calls[len(e.forge.Calls)-1] != "update" {
		t.Fatalf("re-dispatch: %q calls %v", res.stdout, e.forge.Calls)
	}
}

func TestDispatchReentryFindsTheUnrecordedPR(t *testing.T) {
	e := dlvSetup(t)
	// An earlier dispatch created the PR and stopped before its event.
	if _, err := e.forge.Create(t.Context(), forge.CreateRequest{Head: "train/0.2.0", Base: "main", Title: "x"}); err != nil {
		t.Fatal(err)
	}
	e.forge.PRs[2] = &forge.PR{Number: 2, Head: "feature/y"}
	e.judge = func(in judge.Input) judge.Verdict {
		return dlvVerdict(in, model.FAIL, judge.Item{Kind: judge.ItemPRs, Name: "open PRs", Result: model.FAIL})
	}
	res := e.must("dispatch")
	if !strings.Contains(res.stderr, "PR #1 for train/0.2.0 already exists; updating it") || e.count(model.TypeOverrideRecorded) != 0 {
		t.Fatalf("re-entry: %+v", res)
	}
	for _, c := range e.forge.Calls[1:] {
		if c == "create" {
			t.Fatal("a second PR was created")
		}
	}
	if tr := e.state().Train("train/0.2.0"); tr.PR.Number != 1 {
		t.Fatalf("pr %+v", tr.PR)
	}
}

func TestDispatchGate(t *testing.T) {
	e := dlvSetup(t)
	e.judge = func(in judge.Input) judge.Verdict {
		return dlvVerdict(in, model.FAIL, judge.Item{Kind: judge.ItemCheck, Name: "train", Result: model.FAIL, Note: "no receipt"})
	}
	res := e.run("dispatch")
	if res.code != 1 || !strings.Contains(res.stderr, "FAIL  train train/0.2.0") ||
		!strings.Contains(res.stderr, "gtrain error: dispatch gate is FAIL on train/0.2.0 @ "+e.tip[:10]) || len(e.forge.Pushed) != 0 {
		t.Fatalf("refusal: %+v", res)
	}
	e.judge = func(in judge.Input) judge.Verdict { return dlvVerdict(in, model.UNKNOWN) }
	if res := e.run("dispatch"); res.code != 2 {
		t.Fatalf("unknown: %+v", res)
	}
	for _, args := range [][]string{
		{"dispatch", "--force"},
		{"dispatch", "--override"},
		{"dispatch", "--override", "--reason", "hotfix"}, // no identity
	} {
		if res := e.run(args...); res.code != model.ExitUsage {
			t.Fatalf("%v: %+v", args, res)
		}
	}
	res = e.must("dispatch", "--override", "--reason", "example override", "--as", "tester")
	if !strings.Contains(res.stderr, "override: dispatch gate is UNKNOWN on train:train/0.2.0") || e.count(model.TypeOverrideRecorded) != 1 {
		t.Fatalf("override: %+v", res)
	}
	body, _ := os.ReadFile(filepath.Join(e.r.StateDir, "logs", "go", "pr-body-0.2.0.md"))
	if !strings.Contains(string(body), "## Gate Overrides\n\n- **dispatch** gate on `train:train/0.2.0` passed despite UNKNOWN by tester at ") ||
		!strings.Contains(string(body), ": example override\n") {
		t.Fatalf("body lacks the override:\n%s", body)
	}
}

func TestDispatchOpenPRLimit(t *testing.T) {
	e := dlvSetup(t)
	e.judge = func(in judge.Input) judge.Verdict {
		return dlvVerdict(in, model.FAIL, judge.Item{Kind: judge.ItemPRs, Name: "open PRs", Result: model.FAIL, Note: "2 open >= 2"})
	}
	if res := e.run("dispatch"); res.code != 1 {
		t.Fatalf("limit: %+v", res)
	}
	if res := e.run("dispatch", "--allow-extra-pr"); res.code != model.ExitUsage || !strings.Contains(res.stderr, "--allow-extra-pr needs --reason") {
		t.Fatalf("no reason: %+v", res)
	}
	e.must("dispatch", "--allow-extra-pr", "--reason", "CI is red on main", "--as", dlvAgent)
	if e.count(model.TypeOverrideRecorded) != 1 || len(e.forge.PRs) != 1 {
		t.Fatal("extra PR not recorded as an override")
	}
	// --allow-extra-pr does not cover any other item.
	e2 := dlvSetup(t)
	e2.judge = func(in judge.Input) judge.Verdict {
		return dlvVerdict(in, model.FAIL, judge.Item{Kind: judge.ItemPRs, Result: model.FAIL}, judge.Item{Kind: judge.ItemCheck, Result: model.UNKNOWN})
	}
	if res := e2.run("dispatch", "--allow-extra-pr", "--reason", "x", "--as", dlvAgent); res.code != 1 {
		t.Fatalf("allow-extra-pr covered a check: %+v", res)
	}
}

func TestDispatchDryRunAndRefusals(t *testing.T) {
	e := dlvSetup(t)
	res := e.must("dispatch", "--dry-run")
	if !strings.HasPrefix(res.stdout, "=== DRY RUN DISPATCH: train/0.2.0 -> main ===\nTitle: fix(orchard): a\n\n## Summary\n") || len(e.forge.Calls) != 0 {
		t.Fatalf("dry run: %+v calls %v", res, e.forge.Calls)
	}
	if res := e.run("dispatch", "--title", "修复"); res.code != 1 || !strings.Contains(res.stderr, "PR title must be in English") {
		t.Fatalf("cjk: %+v", res)
	}
	e.r.Branch("train/0.3.0", e.tip) // stacked on the tip of train/0.2.0: not stale
	e.seed(
		dlvEv(model.TrainSubject("train/0.3.0"), model.TrainStarted{Base: "origin/main", BaseSHA: e.tip, ParentTrain: "train/0.2.0"}),
		dlvEv(model.UnitSubject("u2"), model.UnitCreated{Branch: "unit/u2", TargetTrain: "train/0.2.0"}),
	)
	if res := e.run("dispatch", "--train", "0.3.0"); res.code != 1 || !strings.Contains(res.stderr, "train/0.3.0 has no boarded units to dispatch") {
		t.Fatalf("empty: %+v", res)
	}
	if res := e.must("dispatch", "--dry-run"); !strings.Contains(res.stderr, "Not aboard train/0.2.0: u2. They stay as units and board the next train.") {
		t.Fatalf("open units: %+v", res)
	}
}

func TestDispatchRefusesAnUnknownForge(t *testing.T) {
	e := dlvSetup(t)
	e.noFake = true // the origin is a local path: no known forge
	res := e.run("dispatch")
	if res.code != 1 || !strings.Contains(res.stderr, "remote origin ("+e.r.Origin+") is no known forge, so no PR can be opened; set forge.kind") {
		t.Fatalf("%+v", res)
	}
	if out := e.r.GitIn(e.r.Origin, "for-each-ref", "refs/heads/train/"); out != "" || e.count(model.TypeTrainDispatched) != 0 {
		t.Fatalf("pushed or recorded: %q", out)
	}
}

func (e *dlvEnv) snapshot(mod func(*forge.Snapshot)) {
	s := forge.Snapshot{Host: forge.Forgejo, Repo: "demo/sample", Number: 1, URL: "https://forge.test/demo/sample/pulls/1", State: "OPEN", Draft: true,
		Mergeable: "true", HeadSHA: e.tip, HeadRef: "train/0.2.0", BaseRef: "main",
		Checks: []forge.Check{{Name: "lint", Bucket: forge.BucketPass, State: "success"}, {Name: "orchard-test", Bucket: forge.BucketFail, State: "failure", URL: "https://ci/1"}}}
	if mod != nil {
		mod(&s)
	}
	e.forge.Snapshots[1] = s
}

func TestCIRecordsObservationsAndApprovals(t *testing.T) {
	e := dlvSetup(t)
	e.must("dispatch")
	e.snapshot(func(s *forge.Snapshot) {
		s.Reviews = []forge.Review{{Author: "alice", State: "APPROVED", Commit: e.tip}, {Author: "ci-bot", State: "APPROVED", Bot: true}}
	})
	res := e.run("ci")
	want := "PR #1 [DRAFT] (OPEN) : https://forge.test/demo/sample/pulls/1\n" +
		"Branch     : train/0.2.0 (" + e.tip[:10] + ") -> main  mergeable=True\n" +
		"CI Checks  : 1 pass, 1 fail, 0 pending (total 2)\n" +
		"  [FAIL] orchard-test (failure)  https://ci/1\n" +
		"Reviews    : @alice:APPROVED, @ci-bot:APPROVED\n" +
		"\nSuspect unit attribution (candidate poison-pill eviction):\n" +
		"  ! unit `u1`:\n      - failed check 'orchard-test' maps only to this unit's scope\n" +
		"      -> Evict & fix without blocking healthy units: gtrain drop u1 --restore-worktree\n" +
		"\nGate       : NOT READY\n  - 1 failing CI check(s): orchard-test\n"
	if res.code != 1 || res.stdout != want {
		t.Fatalf("exit %d\n%s\nwant\n%s\nstderr %s", res.code, res.stdout, want, res.stderr)
	}
	tr := e.state().Train("train/0.2.0")
	if tr.CI == nil || tr.CI.Result != model.FAIL || tr.CI.HeadSHA != e.tip || tr.CI.Receipt == "" {
		t.Fatalf("ci state %+v", tr.CI)
	}
	l, _ := ledger.Open(e.r.StateDir)
	tree := e.r.Git("rev-parse", e.tip+"^{tree}")
	rc, err := l.Receipts().Latest(tree, model.CIReceiptCheck)
	if err != nil || rc == nil || rc.Result != model.FAIL || rc.Commit != e.tip || rc.Kind != model.ReceiptCI || rc.ID != tr.CI.Receipt {
		t.Fatalf("receipt %+v %v", rc, err)
	}
	if len(tr.HumanConfirmed) != 1 || tr.HumanConfirmed[0].Login != "alice" || tr.HumanConfirmed[0].Source != "pr-approval" || tr.HumanConfirmed[0].Head != e.tip {
		t.Fatalf("approvals %+v", tr.HumanConfirmed)
	}

	// Nothing new: nothing recorded.
	e.run("ci")
	if e.count(model.TypeCIObserved) != 1 || e.count(model.TypeHumanConfirmed) != 1 {
		t.Fatalf("repeated observation recorded: %d %d", e.count(model.TypeCIObserved), e.count(model.TypeHumanConfirmed))
	}
	e.snapshot(func(s *forge.Snapshot) { s.Checks[1].Bucket, s.Checks[1].State = forge.BucketPass, "success" })
	res = e.run("ci", "--json")
	var out map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &out); err != nil || res.code != 0 || out["gate_ready"] != true || e.count(model.TypeCIObserved) != 2 {
		t.Fatalf("json %v %+v", err, res)
	}
	if tr := e.state().Train("train/0.2.0"); tr.CI.Result != model.PASS {
		t.Fatalf("latest %+v", tr.CI)
	}
	if res := e.run("ci", "--pr", "9"); res.code != 1 || !strings.Contains(res.stderr, "no snapshot for #9") {
		t.Fatalf("forge error: %+v", res)
	}
}

// An observation recorded without a receipt (the PR head was not local
// then) is recorded again once the head's tree is known, so the merge gate
// has the receipt it names.
func TestCIRecordsAgainWhenTheLastObservationHadNoReceipt(t *testing.T) {
	e := dlvSetup(t)
	e.must("dispatch")
	e.snapshot(func(*forge.Snapshot) {})
	e.run("ci")
	obs := e.state().Train("train/0.2.0").CI.CIObserved
	obs.Meta, obs.Receipt = model.Meta{}, ""
	e.seed(dlvEv(model.TrainSubject("train/0.2.0"), obs))
	e.run("ci")
	if tr := e.state().Train("train/0.2.0"); e.count(model.TypeCIObserved) != 3 || tr.CI.Receipt == "" {
		t.Fatalf("%d observations, latest %+v", e.count(model.TypeCIObserved), tr.CI)
	}
	e.run("ci")
	if n := e.count(model.TypeCIObserved); n != 3 {
		t.Fatalf("repeated observation recorded: %d", n)
	}
}

func TestPRReportWithoutATrain(t *testing.T) {
	e := dlvSetup(t)
	e.must("dispatch")
	e.snapshot(func(s *forge.Snapshot) { s.Checks = s.Checks[:1] })
	e.seed(dlvEv(model.TrainSubject("train/0.2.0"), model.TrainLanded{Units: []string{"u1"}, Activate: true}))
	res := e.must("pr", "--pr", "1")
	if !strings.HasPrefix(res.stdout, "PR #1 [DRAFT] (OPEN)") || e.count(model.TypeCIObserved) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestCIWithoutPR(t *testing.T) {
	e := dlvSetup(t)
	if res := e.run("ci"); res.code != 1 || !strings.Contains(res.stderr, "no remote PR found for this train (run `gtrain dispatch` first or pass `--pr <num>`)") {
		t.Fatalf("%+v", res)
	}
}

// dlvMergeJudge passes the merge gate only with a human confirmation of
// the PR head.
func (e *dlvEnv) dlvMergeJudge(in judge.Input) judge.Verdict {
	if in.Gate != judge.GateMerge {
		return dlvVerdict(in, model.PASS)
	}
	for _, h := range in.State.Train("train/0.2.0").HumanConfirmed {
		if h.Head == e.tip {
			return dlvVerdict(in, model.PASS, judge.Item{Kind: judge.ItemHuman, Result: model.PASS})
		}
	}
	return dlvVerdict(in, model.FAIL, judge.Item{Kind: judge.ItemHuman, Name: "sensitive paths", Result: model.FAIL})
}

func TestPRReadyAndMergeWithTTYConfirmation(t *testing.T) {
	e := dlvSetup(t)
	e.must("dispatch")
	e.snapshot(func(s *forge.Snapshot) { s.Checks = s.Checks[:1] })
	res := e.must("pr", "--ready")
	if !strings.HasPrefix(res.stdout, "Marked PR #1 ready for review.\nPR #1 (OPEN)") || e.state().Train("train/0.2.0").PR.Draft {
		t.Fatalf("ready: %+v", res)
	}
	e.judge = e.dlvMergeJudge

	// An agent is never asked.
	if res := e.run("pr", "--merge", "--as", dlvAgent); res.code != 1 || !strings.Contains(res.stderr, "refusing to merge PR #1: merge gate is FAIL") {
		t.Fatalf("agent: %+v", res)
	}
	// Not a terminal: no prompt either.
	if res := e.run("pr", "--merge"); res.code != 1 || strings.Contains(res.stderr, "Type 'yes'") {
		t.Fatalf("no tty: %+v", res)
	}
	old := dlvIsTerminal
	dlvIsTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { dlvIsTerminal = old })
	e.stdin = strings.NewReader("no\n")
	if res := e.run("pr", "--merge"); res.code != 1 || !strings.Contains(res.stderr, "Type 'yes'") || len(e.forge.Merged) != 0 {
		t.Fatalf("declined: %+v", res)
	}
	e.stdin = strings.NewReader("yes\n")
	res = e.must("pr", "--merge")
	if len(e.forge.Merged) != 1 || e.forge.Merged[0] != (forge.MergeRequest{Number: 1, Style: "rebase"}) {
		t.Fatalf("merge %+v", e.forge.Merged)
	}
	if !strings.Contains(res.stdout, "Merged PR #1 via rebase.\nMarked train/0.2.0 as LANDED and cleaned up archived unit refs & worktrees.\n") {
		t.Fatalf("stdout %q", res.stdout)
	}
	st := e.state()
	tr := st.Train("train/0.2.0")
	if tr.Status != state.TrainLanded || st.Units["u1"].Status != state.UnitLanded || st.ActiveTrain != "" {
		t.Fatalf("landed %+v active %q", tr.Status, st.ActiveTrain)
	}
	wantLogin := "unidentified"
	if user := strings.TrimSpace(os.Getenv("USER")); user != "" {
		wantLogin = "human:" + user
	}
	if h := tr.HumanConfirmed; len(h) != 1 || h[0].Source != "tty" || h[0].Login != wantLogin {
		t.Fatalf("confirmation %+v (want login %q)", h, wantLogin)
	}
	if e.r.Git("branch", "--list", "train/0.2.0") != "" || e.r.Git("for-each-ref", "refs/train/units/") != "" {
		t.Fatal("branch or unit ref left behind")
	}

	// Re-entry after the merge: the PR is merged, landing repeats cleanly.
	e.snapshot(func(s *forge.Snapshot) { s.State = "MERGED" })
	res = e.must("pr", "--merge", "--train", "0.2.0")
	if !strings.HasPrefix(res.stdout, "PR #1 is already merged.\nMarked train/0.2.0 as LANDED") || len(e.forge.Merged) != 1 || e.count(model.TypeTrainLanded) != 1 {
		t.Fatalf("re-entry: %+v merged %v", res, e.forge.Merged)
	}
}

func TestPRReadyGate(t *testing.T) {
	e := dlvSetup(t)
	e.must("dispatch")
	e.snapshot(nil)
	e.judge = func(in judge.Input) judge.Verdict {
		return dlvVerdict(in, model.FAIL, judge.Item{Kind: judge.ItemCI, Result: model.FAIL}, judge.Item{Kind: judge.ItemHuman, Result: model.FAIL})
	}
	if res := e.run("pr", "--ready"); res.code != 1 || !strings.Contains(res.stderr, "refusing to mark PR #1 ready: merge gate is FAIL on train/0.2.0") || !e.forge.PRs[1].Draft {
		t.Fatalf("ready with failing CI: %+v", res)
	}
	e.judge = e.dlvMergeJudge
	if res := e.run("pr", "--ready"); res.code != 1 || !e.forge.PRs[1].Draft {
		t.Fatalf("ready without a human confirmation: %+v", res)
	}
	old := dlvIsTerminal
	dlvIsTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { dlvIsTerminal = old })
	e.snapshot(func(s *forge.Snapshot) { s.Checks = s.Checks[:1] })
	e.stdin = strings.NewReader("yes\n")
	if res := e.must("pr", "--ready"); !strings.HasPrefix(res.stdout, "Marked PR #1 ready for review.\n") || e.forge.PRs[1].Draft {
		t.Fatalf("ready after the TTY confirmation: %+v", res)
	}
}

func TestPRNeverActsOnAnotherTrainsPR(t *testing.T) {
	e := dlvSetup(t)
	e.must("dispatch")
	e.snapshot(nil)
	other := e.forge.Snapshots[1]
	other.Number, other.HeadRef, other.State = 2, "feature/x", "MERGED"
	e.forge.Snapshots[2] = other
	res := e.run("pr", "--merge", "--pr", "2")
	if res.code != 1 || !strings.Contains(res.stderr, "note: PR #2 (head feature/x) is not the PR of train/0.2.0") ||
		!strings.Contains(res.stderr, "--ready and --merge need the PR's train") {
		t.Fatalf("active train: %+v", res)
	}
	if res := e.run("pr", "--merge", "--pr", "2", "--train", "0.2.0"); res.code != 1 || !strings.Contains(res.stderr, "PR #2 (head feature/x) is not the PR of train/0.2.0") {
		t.Fatalf("named train: %+v", res)
	}
	// An older PR from the same branch is not the recorded one either.
	same := e.forge.Snapshots[1]
	same.Number, same.State = 3, "MERGED"
	e.forge.Snapshots[3] = same
	if res := e.run("pr", "--merge", "--pr", "3"); res.code != 1 || !strings.Contains(res.stderr, "note: PR #3 (head train/0.2.0) is not the PR of train/0.2.0 (#1)") {
		t.Fatalf("same branch: %+v", res)
	}
	if e.state().Train("train/0.2.0").Status == state.TrainLanded || e.count(model.TypeCIObserved) != 0 {
		t.Fatal("another PR landed or was recorded on the train")
	}
}

func TestDispatchFailsClosedWhenThePRLookupFails(t *testing.T) {
	e := dlvSetup(t)
	e.forge.Err = map[string]error{"list": errors.New("tea pr list failed: 502")}
	res := e.run("dispatch")
	if res.code != 1 || !strings.Contains(res.stderr, "cannot look for an existing PR of train/0.2.0: tea pr list failed: 502") {
		t.Fatalf("%+v", res)
	}
	for _, c := range e.forge.Calls {
		if c == "push" || c == "create" {
			t.Fatalf("acted after a failed lookup: %v", e.forge.Calls)
		}
	}
}

func TestPRMergeStyleAndOverride(t *testing.T) {
	e := dlvSetup(t)
	e.must("dispatch")
	e.snapshot(nil)
	e.seed(dlvEv(model.TrainSubject("train/0.2.0"), model.TrainSynced{MergeSHA: e.tip, VendorSHA: e.tip}))
	e.judge = func(in judge.Input) judge.Verdict {
		return dlvVerdict(in, model.FAIL, judge.Item{Kind: judge.ItemCI, Result: model.FAIL})
	}
	if res := e.run("pr", "--merge", "--force"); res.code != model.ExitUsage {
		t.Fatalf("--force: %+v", res)
	}
	res := e.must("pr", "--merge", "--override", "--reason", "flaky e2e", "--as", "tester")
	if !strings.Contains(res.stdout, "This train carries an upstream sync; merging with a merge commit so the sync keeps its upstream parent.\n") ||
		e.forge.Merged[0].Style != "merge" || e.count(model.TypeOverrideRecorded) != 1 || e.count(model.TypePRMerged) != 1 {
		t.Fatalf("merge: %+v %v", res, e.forge.Merged)
	}
}

func TestPRMergeManagedAndNoTrain(t *testing.T) {
	e := dlvSetup(t)
	e.forge = forge.NewFake(forge.Managed)
	e.must("dispatch")
	e.snapshot(nil)
	e.forge.Err = map[string]error{"merge": forge.ErrUnsupported, "ready": forge.ErrUnsupported}
	res := e.run("pr", "--merge")
	if res.code != 1 || !strings.Contains(res.stderr, "demo/sample is Managed-governed (the Managed bot App does not merge PRs directly). Merge PR #1 via rebase/merge-commit in GitHub after review approval, then run `gtrain land --merged`.") {
		t.Fatalf("managed merge: %+v", res)
	}
	if res := e.run("pr", "--ready"); res.code != 1 || !strings.Contains(res.stderr, "re-dispatch with `gtrain dispatch --ready`") {
		t.Fatalf("managed ready: %+v", res)
	}
}

func TestLandAncestryPromotionNotesAndIdempotence(t *testing.T) {
	e := dlvSetup(t)
	e.r.Branch("train/0.2.1", e.tip)
	e.seed(
		dlvEv(model.TrainSubject("train/0.2.1"), model.TrainStarted{Base: "origin/main", BaseSHA: e.tip, ParentTrain: "train/0.2.0"}),
		dlvEv(model.UnitSubject("u1"), model.NotePosted{NoteID: 1, Text: "please rename", By: "tester"}),
	)
	res := e.run("land")
	if res.code != 1 || !strings.Contains(res.stderr, "train/0.2.0 ("+e.tip[:10]+") is not yet an ancestor of origin/main. Merge the PR via rebase/merge-commit first (or pass --merged if rebased on remote).") {
		t.Fatalf("ancestry: %+v", res)
	}
	e.r.Git("merge", "-q", "--ff-only", "train/0.2.0")
	e.r.Git("push", "-q", "origin", "main")
	res = e.must("land")
	want := "Unanswered note on 'u1' from tester closed with the unit: please rename\n" +
		"Marked train/0.2.0 as LANDED and cleaned up archived unit refs & worktrees.\n" +
		"Active train switched to stacked child 'train/0.2.1'. Replaying it onto origin/main now.\n"
	if !strings.HasPrefix(res.stdout, want) || res.stderr != "" {
		t.Fatalf("stdout\n%s\nstderr\n%s\nwant prefix\n%s", res.stdout, res.stderr, want)
	}
	// The in-process restack moved the child onto the landed base.
	if child := e.state().Train("train/0.2.1"); child.StaleReason != "" || child.BaseSHA != e.r.RevParse("origin/main") || e.count(model.TypeTrainRestacked) != 1 {
		t.Fatalf("child after land: stale %q base %s restacked %d\n%s", child.StaleReason, child.BaseSHA, e.count(model.TypeTrainRestacked), res.stdout)
	}
	st := e.state()
	if st.ActiveTrain != "train/0.2.1" || st.Units["u1"].Notes != nil || st.Train("train/0.2.0").Status != state.TrainLanded {
		t.Fatalf("state active=%q notes=%v", st.ActiveTrain, st.Units["u1"].Notes)
	}
	res = e.must("land", "--train", "0.2.0")
	// Landing again repeats the cleanup only: the child left the landed
	// parent when it was replayed, so nothing is promoted or replayed twice.
	if e.count(model.TypeTrainLanded) != 1 || e.count(model.TypeTrainRestacked) != 1 || !strings.Contains(res.stdout, "Marked train/0.2.0 as LANDED") || strings.Contains(res.stdout, "train/0.2.1") {
		t.Fatalf("second land: %+v", res)
	}
}

func TestLandForceIsRecorded(t *testing.T) {
	e := dlvSetup(t)
	e.must("land", "--force")
	l, _ := ledger.Open(e.r.StateDir)
	evs, _ := l.Read()
	last := evs[len(evs)-1]
	p, err := model.Decode[model.TrainLanded](last)
	if err != nil || !p.Forced || p.Merged || len(p.Units) != 1 {
		t.Fatalf("train.landed %+v %v", p, err)
	}
}

func TestLandFailsClosedWithoutRefs(t *testing.T) {
	e := dlvSetup(t)
	e.r.Git("branch", "-D", "train/0.2.0")
	if res := e.run("land"); res.code != 1 || !strings.Contains(res.stderr, "cannot tell whether train/0.2.0 landed: the branch is missing locally. Pass --merged if its PR is merged.") {
		t.Fatalf("missing branch: %+v", res)
	}
	e.must("land", "--merged")

	e2 := dlvSetup(t)
	e2.seed(dlvEv(model.TrainSubject("train/0.4.0"), model.TrainStarted{Base: "origin/gone"}))
	e2.r.Branch("train/0.4.0", "main")
	if res := e2.run("land", "--train", "0.4.0"); res.code != 1 || !strings.Contains(res.stderr, "cannot tell whether train/0.4.0 landed: origin/gone does not resolve.") {
		t.Fatalf("missing base: %+v", res)
	}
	if e2.state().Train("train/0.4.0").Status == state.TrainLanded {
		t.Fatal("landed without evidence")
	}
}

func TestLandReplaysTheStackedChild(t *testing.T) {
	e := dlvSetup(t)
	e.seed(dlvEv(model.TrainSubject("train/0.2.1"), model.TrainStarted{Base: "origin/main", ParentTrain: "train/0.2.0"}))
	rs := Lookup("restack")
	oldRun, oldSpec := rs.Run, rs.Spec
	t.Cleanup(func() { rs.Run, rs.Spec = oldRun, oldSpec })
	var got []string
	rs.Spec = Spec{Positionals: []Positional{{Name: "train", Nargs: Opt}}}
	rs.Run = func(c *Ctx) error {
		got = append(got, c.Args.String("train"))
		c.Printf("Restacked %s\n", c.Args.String("train"))
		return nil
	}
	res := e.must("land", "--merged")
	if !reflect.DeepEqual(got, []string{"train/0.2.1"}) ||
		!strings.Contains(res.stdout, "Active train switched to stacked child 'train/0.2.1'. Replaying it onto origin/main now.\nRestacked train/0.2.1\n") {
		t.Fatalf("restack %v: %+v", got, res)
	}
	rs.Run = func(c *Ctx) error { return Failf("conflict in a.go") }
	e2 := dlvSetup(t)
	e2.seed(dlvEv(model.TrainSubject("train/0.2.1"), model.TrainStarted{Base: "origin/main", ParentTrain: "train/0.2.0"}))
	res = e2.must("land", "--merged")
	if !strings.Contains(res.stderr, "warning: train/0.2.1 was not replayed: conflict in a.go (finish with `gtrain restack train/0.2.1`)") ||
		e2.state().Train("train/0.2.0").Status != state.TrainLanded {
		t.Fatalf("restack failure: %+v", res)
	}
}

// TestPRReadyMergeRereadsMergeability: the gate judges the draft, whose
// mergeability Forgejo does not report; a conflict seen once the PR is
// ready stops the merge.
func TestPRReadyMergeRereadsMergeability(t *testing.T) {
	e := dlvSetup(t)
	e.must("dispatch")
	e.snapshot(func(s *forge.Snapshot) { s.Checks = s.Checks[:1]; s.Mergeable = "false"; s.BaseRef = "main" })
	res := e.run("pr", "--ready", "--merge")
	if res.code != 1 || !strings.Contains(res.stderr, "refusing to merge PR #1: it has merge conflicts with main (run `gtrain restack` + `gtrain dispatch`)") ||
		len(e.forge.Merged) != 0 || e.forge.PRs[1].Draft {
		t.Fatalf("%+v merged %v", res, e.forge.Merged)
	}
}
