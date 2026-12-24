package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/testutil"
)

var goTest = plan.Step{Name: "go-test", Run: "go test ./...", Level: plan.LevelUnit}

const gatePolicy = "judge_ref: v1\nacceptance:\n  require_cases: [\"billing/**\"]\n"

const headPolicy = gatePolicy + `  cases:
    - id: c1
      run: sh tests/c1.sh
      covers: ["billing/**"]
      harness: ["tests/c1.sh"]
      faults:
        - id: break
          edits: [{file: billing/retry.go, find: ok, replace: bad}]
    - id: weak
      run: "true"
      covers: ["billing/**"]
      harness: ["tests/c1.sh"]
      faults:
        - id: break
          edits: [{file: billing/retry.go, find: ok, replace: bad}]
`

type gateRepo struct {
	r          *testutil.Repo
	base, head string
	wt         string
	forge      *forge.Fake
}

// newGateRepo: train/1 on a trunk that requires acceptance cases for
// billing/**, and unit u1 that changes billing/retry.go and declares c1.
func newGateRepo(t *testing.T) *gateRepo {
	t.Helper()
	r := testutil.NewRepo(t)
	base := r.Commit(r.Root, map[string]string{".train/policy": gatePolicy, "billing/retry.go": "bug\n"}, "chore: policy")
	r.Git("push", "-q", "origin", "main")
	r.Git("fetch", "-q", "origin")
	r.Branch("train/1", base)
	wt := r.AddWorktree("u1", "unit/u1", base)
	head := r.Commit(wt, map[string]string{".train/policy": headPolicy, "billing/retry.go": "ok\n", "tests/c1.sh": "grep -q ok billing/retry.go\n"}, "feat: retry")
	g := &gateRepo{r: r, base: base, head: head, wt: wt, forge: forge.NewFake(forge.Forgejo)}
	g.write(t, func(c *Ctx) error {
		if _, err := c.Commit(model.MustNew(model.TrainSubject("train/1"), model.TrainStarted{Base: "origin/main", BaseSHA: base, Activate: true})); err != nil {
			return err
		}
		_, err := c.Commit(model.MustNew(model.UnitSubject("u1"), model.UnitCreated{Branch: "unit/u1", Worktree: wt, ForkPoint: base, TargetTrain: "train/1"}))
		return err
	})
	return g
}

func (g *gateRepo) write(t *testing.T, fn func(*Ctx) error) {
	t.Helper()
	if res := run(t, g.r, g.r.Root, fn, "x-write"); res.code != 0 {
		t.Fatalf("seed: %+v", res)
	}
}

func (g *gateRepo) tree(rev string) string { return g.r.Git("rev-parse", rev+"^{tree}") }

func (g *gateRepo) gt(t *testing.T, dir string, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := Main(Options{Prog: "gtrain", Env: g.r.Env(), Dir: dir, Stdout: &out, Stderr: &errb, Sink: &sink.Fake{},
		Plan: plan.Fixed(goTest), Forge: g.forge}, args)
	return result{code, out.String(), errb.String()}
}

func (g *gateRepo) footprint(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(g.r.StateDir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + g.r.Git("worktree", "list")
}

func TestVerdictCommand(t *testing.T) {
	g := newGateRepo(t)
	before := g.footprint(t)
	res := g.gt(t, g.r.Root, "verdict", "u1")
	if res.code != model.ExitUnknown {
		t.Fatalf("%+v", res)
	}
	for _, want := range []string{
		"UNKNOWN  unit u1 @ tree " + g.tree(g.head)[:7] + "\n",
		"go-test  UNKNOWN  no receipt for this content",
		"L1       UNKNOWN  no L1 review",
		"c1       UNKNOWN  not admitted: nothing proves the case can fail",
		"judge_ref v1 (policy at " + g.base[:7] + ")\n",
		"remedy:\n  gtrain check u1\n  gtrain review u1\n  gtrain admit c1 --unit u1\n  gtrain admit weak --unit u1\n",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Fatalf("missing %q in:\n%s", want, res.stdout)
		}
	}
	if g.footprint(t) != before {
		t.Fatal("verdict wrote events or left a worktree behind")
	}

	res = g.gt(t, g.wt, "verdict", "--json")
	var v judge.Verdict
	if err := json.Unmarshal([]byte(res.stdout), &v); err != nil || res.code != 2 {
		t.Fatalf("%v %+v", err, res)
	}
	if v.Gate != judge.GateBoard || v.Subject != model.UnitSubject("u1") || v.Result != model.UNKNOWN || v.JudgeRef != "v1" || v.Content != g.tree(g.head) {
		t.Fatalf("%+v", v)
	}
	for _, args := range [][]string{{"verdict", "--gate", "dispatch", "u1"}, {"verdict", "--gate", "unit", "train/1"}, {"verdict", "--gate", "land"}} {
		if res := g.gt(t, g.r.Root, args...); res.code != model.ExitUsage {
			t.Fatalf("%v: %+v", args, res)
		}
	}
	if res := g.gt(t, g.r.Root, "verdict", "nope"); res.code != model.ExitFail || !strings.Contains(res.stderr, "no unit or train named 'nope'") {
		t.Fatalf("%+v", res)
	}

	// Evidence arrives: receipt, review, admission.
	tree := g.tree(g.head)
	g.write(t, func(c *Ctx) error {
		if err := c.Ledger.Receipts().Put(&model.Receipt{Kind: model.ReceiptCheck, Check: "go-test", DefHash: goTest.Hash(), Content: tree,
			Commit: g.head, Subject: model.UnitSubject("u1"), Result: model.PASS, Origin: "local"}); err != nil {
			return err
		}
		ev := model.MustNew(model.UnitSubject("u1"), model.ReviewFinished{Level: model.ReviewL1, SHA: g.head, Verdict: model.VerdictPass, Reviewer: "codex"})
		ev.Content = tree
		_, err := c.Commit(ev)
		return err
	})
	if res := g.gt(t, g.r.Root, "admit", "c1", "--unit", "u1"); res.code != 0 || !strings.Contains(res.stdout, "admitted case c1: it catches 1 injected fault(s) and passes at "+g.head[:7]) {
		t.Fatalf("admit: %+v", res)
	}
	if res := g.gt(t, g.wt, "admit", "weak"); res.code != model.ExitFail || !strings.Contains(res.stdout, "fault break not caught: the case passes with the fault injected") {
		t.Fatalf("weak case: %+v", res)
	}
	res = g.gt(t, g.r.Root, "verdict", "u1")
	if res.code != model.ExitUnknown || !strings.Contains(res.stdout, "c1       PASS     admitted (fault), passes") ||
		!strings.Contains(res.stdout, "weak     UNKNOWN  admission failed: fault break not caught") || !strings.Contains(res.stdout, "L1       PASS") {
		t.Fatalf("%+v", res)
	}
	if res := g.gt(t, g.r.Root, "admit", "c1", "--unit", "u1"); res.code != 0 || !strings.Contains(res.stdout, "already admitted (fault") {
		t.Fatalf("again: %+v", res)
	}

	// The harness changes: the admission no longer counts.
	g.r.Commit(g.wt, map[string]string{"tests/c1.sh": "grep -q 'ok' billing/retry.go\n"}, "test: harness")
	res = g.gt(t, g.r.Root, "verdict", "--gate", "unit", "unit:u1")
	if res.code != model.ExitUnknown || !strings.Contains(res.stdout, "c1       UNKNOWN  admitted for another definition or harness") {
		t.Fatalf("%+v", res)
	}
}

func TestVerdictOfATrain(t *testing.T) {
	g := newGateRepo(t)
	for _, args := range [][]string{{"verdict", "train/1"}, {"verdict", "--train", "1"}, {"verdict", "train:1"}, {"verdict"}} {
		res := g.gt(t, g.r.Root, args...)
		if res.code != model.ExitFail || !strings.HasPrefix(res.stdout, "FAIL  train train/1 @ tree "+g.tree(g.base)[:7]) ||
			!strings.Contains(res.stdout, "L2      FAIL     train/1 has no boarded units to dispatch") ||
			!strings.Contains(res.stdout, "open    PASS     0 open train PR(s), max 2") ||
			!strings.HasSuffix(res.stdout, "remedy:\n  gtrain check --train 1\n") {
			t.Fatalf("%v: %+v", args, res)
		}
	}
	if res := g.gt(t, g.r.Root, "verdict", "--gate", "train", "train/1"); res.code != model.ExitUnknown || !strings.Contains(res.stdout, "L2      PASS     no boarded units") {
		t.Fatalf("train gate: %+v", res)
	}
	g.forge.Err = map[string]error{"list": os.ErrDeadlineExceeded}
	if res := g.gt(t, g.r.Root, "verdict", "--json", "--gate", "dispatch", "train/1"); res.code != model.ExitFail || !strings.Contains(res.stdout, `"gate": "dispatch"`) ||
		!strings.Contains(res.stdout, "open train PRs unknown") {
		t.Fatalf("%+v", res)
	}
}

func TestVerdictWhenEvidenceCannotBeGathered(t *testing.T) {
	g := newGateRepo(t)
	if err := os.RemoveAll(g.wt); err != nil {
		t.Fatal(err)
	}
	res := g.gt(t, g.r.Root, "verdict", "u1", "--json")
	var v judge.Verdict
	if err := json.Unmarshal([]byte(res.stdout), &v); err != nil || res.code != model.ExitUnknown {
		t.Fatalf("%v %+v", err, res)
	}
	if v.Result != model.UNKNOWN || len(v.Items) != 1 || !strings.Contains(v.Items[0].Note, "no worktree and no archived head") ||
		len(v.Remedy) != 1 || v.Remedy[0] != "gtrain status" {
		t.Fatalf("%+v", v)
	}
}

func TestVerdictWithAMalformedLocalPolicy(t *testing.T) {
	g := newGateRepo(t)
	// The working-tree policy of the main checkout is broken; the gates
	// judge with the one committed at the trunk.
	if err := os.WriteFile(filepath.Join(g.r.Root, ".train/policy"), []byte("judge_ref: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := g.footprint(t)
	res := g.gt(t, g.r.Root, "verdict", "u1")
	if res.code != model.ExitUnknown {
		t.Fatalf("%+v", res)
	}
	if !strings.Contains(res.stderr, "warning: ") || !strings.Contains(res.stderr, "; judging with the committed trunk policy") {
		t.Fatalf("stderr %q", res.stderr)
	}
	for _, want := range []string{
		"UNKNOWN  unit u1 @ tree " + g.tree(g.head)[:7] + "\n",
		"c1       UNKNOWN  not admitted",
		"judge_ref v1 (policy at " + g.base[:7] + ")\n",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Fatalf("missing %q:\n%s", want, res.stdout)
		}
	}
	// The train is judged too (it has nothing boarded: FAIL).
	res = g.gt(t, g.r.Root, "verdict", "train/1", "--json")
	var v judge.Verdict
	if err := json.Unmarshal([]byte(res.stdout), &v); err != nil || res.code != model.ExitFail || v.Result != model.FAIL || v.JudgeRef != "v1" || v.JudgeRefAt != g.base {
		t.Fatalf("%v %+v", err, res)
	}
	if g.footprint(t) != before {
		t.Fatal("verdict wrote")
	}
}

func TestAdmitCommandUsage(t *testing.T) {
	g := newGateRepo(t)
	if res := g.gt(t, g.wt, "admit", "c1", "--at", g.base); res.code != model.ExitUsage || !strings.Contains(res.stderr, "--at applies only with --observed") {
		t.Fatalf("%+v", res)
	}
	if res := g.gt(t, g.r.Root, "admit", "c1"); res.code != model.ExitFail || !strings.Contains(res.stderr, "specify --unit <unit>") {
		t.Fatalf("%+v", res)
	}
	if res := g.gt(t, g.wt, "admit", "nope"); res.code != model.ExitFail || !strings.Contains(res.stderr, `no acceptance case "nope"`) {
		t.Fatalf("%+v", res)
	}
	res := g.gt(t, g.wt, "admit", "c1", "--observed", "--json")
	var out map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &out); err != nil || res.code != 0 {
		t.Fatalf("%v %+v", err, res)
	}
	adm, _ := out["admission"].(map[string]any)
	if out["admitted"] != true || adm["method"] != "observed" || adm["observed_commit"] != g.base || out["event"] == "" {
		t.Fatalf("%s", res.stdout)
	}
}

func TestAdmitCommandSetupFailure(t *testing.T) {
	g := newGateRepo(t)
	// c5's harness runs a tool the unit adds but does not declare as
	// harness: on the fork point the tool is missing and sh exits 127.
	g.r.Commit(g.wt, map[string]string{
		".train/policy":  headPolicy + "    - id: c5\n      run: sh tests/c5.sh\n      harness: [tests/c5.sh]\n",
		"tests/c5.sh":    "sh tools/check.sh\n",
		"tools/check.sh": "grep -q ok billing/retry.go\n",
	}, "test: c5")
	res := g.gt(t, g.wt, "admit", "c5", "--observed")
	if res.code != model.ExitUnknown {
		t.Fatalf("%+v", res)
	}
	for _, want := range []string{
		"case c5 not admitted: setup failure on " + g.base[:7] + ": exit 127 is not one of the case's fail_exit_codes [1] (log: ",
		"declare its failing exits and output (fail_exit_codes, fail_output)",
		"\n  gtrain admit c5 --unit u1 --observed\n",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Fatalf("missing %q:\n%s", want, res.stdout)
		}
	}
	res = g.gt(t, g.wt, "admit", "c5", "--observed", "--json")
	var out map[string]any
	if err := json.Unmarshal([]byte(res.stdout), &out); err != nil || res.code != model.ExitUnknown {
		t.Fatalf("%v %+v", err, res)
	}
	if out["admitted"] != false || !strings.Contains(fmt.Sprint(out["setup"]), "exit 127") || fmt.Sprint(out["remedy"]) != "[gtrain admit c5 --unit u1 --observed]" || out["event"] != nil {
		t.Fatalf("%s", res.stdout)
	}
	if strings.Contains(g.footprint(t), "case.admitted") {
		t.Fatal("a setup failure recorded an admission")
	}
}

func TestVerdictAll(t *testing.T) {
	g := newGateRepo(t)
	g.write(t, func(c *Ctx) error {
		_, err := c.Commit(model.MustNew(model.UnitSubject("gone"), model.UnitCreated{Branch: "unit/gone", Worktree: filepath.Join(g.r.Root, "missing"), ForkPoint: g.base, TargetTrain: "train/1"}))
		return err
	})
	before := g.footprint(t)
	res := g.gt(t, g.r.Root, "verdict", "--all")
	if res.code != 0 {
		t.Fatalf("%+v", res)
	}
	lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "unknown ") || !strings.Contains(lines[0], " gone ") ||
		!strings.Contains(lines[1], "-> gtrain status") ||
		!strings.HasPrefix(lines[2], "needs-check ") || !strings.Contains(lines[2], " u1 ") || !strings.Contains(lines[2], "check go-test: no receipt for this content") ||
		!strings.Contains(lines[3], "-> gtrain check u1") {
		t.Fatalf("%q", res.stdout)
	}
	if g.footprint(t) != before {
		t.Fatal("verdict --all wrote events or left a worktree behind")
	}

	res = g.gt(t, g.r.Root, "verdict", "--all", "--json")
	var vs []judge.Verdict
	if err := json.Unmarshal([]byte(res.stdout), &vs); err != nil || res.code != 0 || len(vs) != 2 {
		t.Fatalf("%v %+v", err, res)
	}
	if vs[1].Subject != model.UnitSubject("u1") || vs[1].Gate != judge.GateBoard || vs[1].Phase != judge.PhaseNeedsCheck {
		t.Fatalf("%+v", vs[1])
	}
	if it, ok := vs[1].PhaseItem(); !ok || len(it.Remedy) != 1 || it.Remedy[0] != "gtrain check u1" {
		t.Fatalf("%+v", it)
	}
	for _, args := range [][]string{{"verdict", "--all", "u1"}, {"verdict", "--all", "--gate", "board"}} {
		if res := g.gt(t, g.r.Root, args...); res.code != model.ExitUsage {
			t.Fatalf("%v: %+v", args, res)
		}
	}
}
