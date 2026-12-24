package checkrun

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/testutil"
)

type harness struct {
	t        *testing.T
	r        *testutil.Repo
	receipts *ledger.Receipts
	logs     string
	out      bytes.Buffer
}

func newHarness(t *testing.T) *harness {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{"src/a.txt": "a\n", "docs/d.md": "d\n"}, "test: fixture")
	return &harness{t: t, r: r, receipts: &ledger.Receipts{Dir: filepath.Join(r.StateDir, "receipts")}, logs: t.TempDir()}
}

func (h *harness) env(ctx context.Context) Env {
	return Env{Context: ctx, Env: h.r.Env(), Home: h.r.Home, Out: &h.out, LogsDir: h.logs, Receipts: h.receipts, Actor: "agent:test"}
}

func steps(ss ...plan.Step) []plan.Step {
	for i := range ss {
		if ss[i].Reuse == "" {
			ss[i].Reuse = policy.ReuseNone
		}
		ss[i].Level = plan.LevelUnit
		ss[i].DefHash = ss[i].Hash()
	}
	return ss
}

// runOf is a unit check of ss at the fixture's head.
func (h *harness) runOf(ss []plan.Step) Run {
	return Run{
		Label: "unit-u", Dir: h.r.Root, Git: gitx.New(h.r.Root, h.r.Env()), Steps: ss,
		Subject: model.UnitSubject("u"), Level: plan.LevelUnit,
		Commit: h.r.RevParse("HEAD"), Content: h.r.Git("rev-parse", "HEAD^{tree}"),
	}
}

func (h *harness) run(ctx context.Context, reuse, allowDirty bool, ss []plan.Step) *Result {
	h.t.Helper()
	h.out.Reset()
	r := h.runOf(ss)
	r.AllowDirty, r.Reuse = allowDirty, reuse
	res, err := Execute(h.env(ctx), r)
	if err != nil {
		h.t.Fatal(err)
	}
	return res
}

func statuses(res *Result) []string {
	var out []string
	for _, s := range res.Steps {
		out = append(out, s.Status)
	}
	return out
}

func TestExecutePhasesAndReceipts(t *testing.T) {
	h := newHarness(t)
	flags := t.TempDir()
	// Each lane step waits for the other to start: they pass only when the
	// shared phase runs them side by side.
	meet := func(mine, other string) string {
		return "touch " + mine + "; i=0; while [ ! -f " + other + " ] && [ $i -lt 100 ]; do sleep 0.05; i=$((i+1)); done; [ -f " + other + " ] && echo met"
	}
	ss := steps(
		plan.Step{Name: "first", Run: "echo first > $FLAGS/order; echo $GOFLAGS", Env: map[string]string{"GOFLAGS": "-trimpath"}},
		plan.Step{Name: "a", Run: meet("$FLAGS/a", "$FLAGS/b"), Lane: "a"},
		plan.Step{Name: "b", Run: meet("$FLAGS/b", "$FLAGS/a"), Lane: "b"},
		plan.Step{Name: "b2", Run: "[ -f $FLAGS/b ] && echo after-b", Lane: "b"},
		plan.Step{Name: "last", Run: "[ -f $FLAGS/order ] && echo last", Exclusive: true, Lane: "x"},
	)
	for i := range ss {
		ss[i].Env = map[string]string{"FLAGS": flags, "GOFLAGS": ss[i].Env["GOFLAGS"]}
	}
	res := h.run(context.Background(), true, false, ss)
	if !res.OK || strings.Join(statuses(res), ",") != "ok,ok,ok,ok,ok" {
		t.Fatalf("result %v %v\n%s", res.OK, statuses(res), h.out.String())
	}
	out := h.out.String()
	for _, want := range []string{"  [OK] first (", "  [OK] a (", "  [OK] last (", "(3 ran side by side)\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	log, err := os.ReadFile(res.Log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "] first ===\n$ echo first") || !strings.Contains(string(log), "-trimpath\n") || !strings.Contains(string(log), "[exit=0 elapsed=") {
		t.Fatalf("log:\n%s", log)
	}
	if parts, _ := filepath.Glob(filepath.Join(h.logs, "*.part")); len(parts) != 0 {
		t.Fatalf("part files left: %v", parts)
	}
	content := h.r.Git("rev-parse", "HEAD^{tree}")
	for i, s := range res.Steps {
		rc, err := h.receipts.Latest(content, s.Step.Name)
		if err != nil || rc == nil {
			t.Fatalf("%s: no receipt (%v)", s.Step.Name, err)
		}
		if rc.Result != model.PASS || rc.DefHash != ss[i].DefHash || rc.InputKey != content || rc.ID != s.Receipt || rc.Log != res.Log || rc.Actor != "agent:test" {
			t.Fatalf("%s: receipt %+v", s.Step.Name, rc)
		}
	}
	cs := res.CheckSteps()
	if len(cs) != 5 || cs[0].Receipt == "" || cs[0].DefHash != ss[0].DefHash || cs[0].Cmd != ss[0].Run {
		t.Fatalf("check steps: %+v", cs)
	}
	// A second run with an equal log label gets its own log file.
	res2 := h.run(context.Background(), true, false, ss[:1])
	if res2.Log == res.Log {
		t.Fatal("log path reused")
	}
}

func TestExecuteFailFast(t *testing.T) {
	h := newHarness(t)
	ss := steps(
		plan.Step{Name: "slow", Run: "sleep 30", Lane: "a"},
		plan.Step{Name: "boom", Run: "sleep 0.5; echo line1; echo bad >&2; exit 3", Lane: "b"},
		plan.Step{Name: "after", Run: "echo never", Lane: "b"},
		plan.Step{Name: "alone", Run: "echo never"},
	)
	start := time.Now()
	res := h.run(context.Background(), true, false, ss)
	if time.Since(start) > 15*time.Second {
		t.Fatalf("fail-fast did not stop the slow step (%s)", time.Since(start))
	}
	if res.OK || strings.Join(statuses(res), ",") != "cancelled,fail,skipped,skipped" {
		t.Fatalf("statuses %v\n%s", statuses(res), h.out.String())
	}
	if !strings.Contains(h.out.String(), "  [FAIL] boom (") {
		t.Fatalf("output:\n%s", h.out.String())
	}
	if !strings.HasPrefix(res.Excerpt, "Failed step: boom\nCommand: sleep 0.5; echo line1; echo bad >&2; exit 3\n") || !strings.Contains(res.Excerpt, "line1\nbad") {
		t.Fatalf("excerpt:\n%s", res.Excerpt)
	}
	log, _ := os.ReadFile(res.Log)
	for _, want := range []string{"[stopped: another step failed first]", "[not run: another step failed first]", "[exit=3 elapsed="} {
		if !strings.Contains(string(log), want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	content := h.r.Git("rev-parse", "HEAD^{tree}")
	all, err := h.receipts.List(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Check != "boom" || all[0].Result != model.FAIL || all[0].ExitCode != 3 || !strings.Contains(all[0].Tail, "bad") {
		t.Fatalf("receipts: %+v", all)
	}
}

// A KeepGoing run stops for no failure: every step runs, each failure is in
// the excerpt, and the passing steps leave receipts a re-run reuses.
func TestExecuteKeepGoingRunsEveryStep(t *testing.T) {
	h := newHarness(t)
	ss := steps(
		plan.Step{Name: "gate", Run: "echo gate-out; exit 2"},
		plan.Step{Name: "slow", Run: "sleep 1; echo slow-done", Lane: "a", Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"}},
		plan.Step{Name: "boom", Run: "echo boom-out; exit 3", Lane: "b"},
		plan.Step{Name: "after", Run: "echo after-done", Lane: "b"},
		plan.Step{Name: "alone", Run: "echo alone-done"},
	)
	r := h.runOf(ss)
	r.Reuse, r.KeepGoing = true, true
	res, err := Execute(h.env(context.Background()), r)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || strings.Join(statuses(res), ",") != "fail,ok,fail,ok,ok" {
		t.Fatalf("statuses %v\n%s", statuses(res), h.out.String())
	}
	for _, want := range []string{"2 steps failed.", "Failed step: gate\n", "gate-out", "Failed step: boom\n", "boom-out"} {
		if !strings.Contains(res.Excerpt, want) {
			t.Errorf("excerpt lacks %q:\n%s", want, res.Excerpt)
		}
	}
	if strings.Index(res.Excerpt, "Failed step: gate") > strings.Index(res.Excerpt, "Failed step: boom") {
		t.Errorf("excerpt is not in plan order:\n%s", res.Excerpt)
	}
	log, _ := os.ReadFile(res.Log)
	if strings.Contains(string(log), "another step failed first") {
		t.Errorf("a step was stopped or skipped:\n%s", log)
	}
	all, err := h.receipts.List(h.r.Git("rev-parse", "HEAD^{tree}"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]model.Result{}
	for _, rc := range all {
		got[rc.Check] = rc.Result
	}
	want := map[string]model.Result{"gate": model.FAIL, "slow": model.PASS, "boom": model.FAIL, "after": model.PASS, "alone": model.PASS}
	if len(got) != len(want) {
		t.Fatalf("receipts: %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("receipt of %s = %q, want %q", k, got[k], v)
		}
	}

	// The re-run carries the reusable pass forward and runs the rest again.
	h.out.Reset()
	res, err = Execute(h.env(context.Background()), r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(statuses(res), ",") != "fail,reused,fail,ok,ok" {
		t.Fatalf("re-run statuses %v\n%s", statuses(res), h.out.String())
	}
}

// An interrupt still stops a KeepGoing run and records nothing.
func TestExecuteKeepGoingInterrupted(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	ss := steps(
		plan.Step{Name: "boom", Run: "exit 3", Lane: "a"},
		plan.Step{Name: "slow", Run: "sleep 30", Lane: "b"},
	)
	r := h.runOf(ss)
	r.KeepGoing = true
	go func() {
		time.Sleep(700 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res, err := Execute(h.env(ctx), r)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 15*time.Second {
		t.Fatalf("the interrupt did not stop the run (%s)", time.Since(start))
	}
	if !res.Interrupted || res.OK {
		t.Fatalf("interrupted=%v ok=%v", res.Interrupted, res.OK)
	}
	all, err := h.receipts.List(h.r.Git("rev-parse", "HEAD^{tree}"))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("an interrupted run left receipts: %+v", all)
	}
}

func TestExecuteTimeout(t *testing.T) {
	h := newHarness(t)
	ss := steps(plan.Step{Name: "hang", Run: "sleep 30", Timeout: 300 * time.Millisecond})
	res := h.run(context.Background(), true, false, ss)
	if res.OK || res.Steps[0].Status != model.StepTimeout {
		t.Fatalf("status %v", statuses(res))
	}
	if !strings.Contains(h.out.String(), "  [FAIL] hang (") || !strings.Contains(h.out.String(), "timed out after 300ms)") {
		t.Fatalf("output:\n%s", h.out.String())
	}
	rc, _ := h.receipts.Latest(h.r.Git("rev-parse", "HEAD^{tree}"), "hang")
	if rc == nil || rc.Result != model.UNKNOWN || !rc.TimedOut {
		t.Fatalf("receipt: %+v", rc)
	}
	// The run's --timeout overrides the step's.
	h.out.Reset()
	content := h.r.Git("rev-parse", "HEAD^{tree}")
	ss = steps(plan.Step{Name: "quick", Run: "sleep 30", Timeout: time.Hour})
	res, err := Execute(h.env(context.Background()), Run{Label: "unit-u", Dir: h.r.Root, Git: gitx.New(h.r.Root, h.r.Env()), Steps: ss,
		Subject: model.UnitSubject("u"), Level: plan.LevelUnit, Commit: h.r.RevParse("HEAD"), Content: content, Timeout: 200 * time.Millisecond})
	if err != nil || res.Steps[0].Status != model.StepTimeout || !strings.Contains(h.out.String(), "timed out after 200ms") {
		t.Fatalf("run timeout: %v %v\n%s", err, statuses(res), h.out.String())
	}
}

func TestExecuteReuse(t *testing.T) {
	h := newHarness(t)
	src := plan.Step{Name: "src", Run: "cat src/a.txt", Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"}}
	always := plan.Step{Name: "always", Run: "true"}
	first := h.run(context.Background(), true, false, steps(src, always))
	if !first.OK {
		t.Fatal(h.out.String())
	}
	firstID := first.Steps[0].Receipt

	// Only docs change: the src step is carried forward, the none step reruns.
	h.r.Commit(h.r.Root, map[string]string{"docs/d.md": "changed\n"}, "docs: change")
	head := h.r.RevParse("HEAD")
	second := h.run(context.Background(), true, false, steps(src, always))
	if strings.Join(statuses(second), ",") != "reused,ok" || !second.OK {
		t.Fatalf("statuses %v\n%s", statuses(second), h.out.String())
	}
	if want := "  [SKIP] src — passed at " + Short(h.r.RevParse("HEAD~1")) + ", nothing it reads changed since\n"; !strings.Contains(h.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, h.out.String())
	}
	content := h.r.Git("rev-parse", "HEAD^{tree}")
	rc, _ := h.receipts.Latest(content, "src")
	if rc == nil || rc.Result != model.PASS || rc.ReusedFrom != firstID || rc.Commit != head || rc.Content != content {
		t.Fatalf("carried receipt: %+v", rc)
	}
	if cs := second.CheckSteps(); cs[0].Status != model.StepReused || cs[0].Receipt != firstID || cs[0].ReusedSHA != h.r.RevParse("HEAD~1") {
		t.Fatalf("check step: %+v", cs[0])
	}
	// A chain names the run that actually happened.
	h.r.Commit(h.r.Root, map[string]string{"docs/d.md": "again\n"}, "docs: again")
	h.run(context.Background(), true, false, steps(src, always))
	if rc, _ := h.receipts.Latest(h.r.Git("rev-parse", "HEAD^{tree}"), "src"); rc == nil || rc.ReusedFrom != firstID {
		t.Fatalf("chained receipt: %+v", rc)
	}

	// --fresh (reuse off), a changed definition, a changed input: rerun.
	for name, tc := range map[string]struct {
		reuse bool
		step  plan.Step
		edit  map[string]string
	}{
		"fresh":      {false, src, nil},
		"definition": {true, plan.Step{Name: "src", Run: "cat src/a.txt; true", Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"}}, nil},
		"input":      {true, src, map[string]string{"src/a.txt": "b\n"}},
	} {
		if tc.edit != nil {
			h.r.Commit(h.r.Root, tc.edit, "feat: edit")
		}
		res := h.run(context.Background(), tc.reuse, false, steps(tc.step))
		if res.Steps[0].Status != model.StepOK {
			t.Errorf("%s: status %s", name, res.Steps[0].Status)
		}
	}

	// A failure for the same inputs shadows the older pass.
	failing := plan.Step{Name: "flaky", Run: "[ -f $HOME/fail ] && exit 1 || true", Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"}}
	h.run(context.Background(), true, false, steps(failing))
	h.r.WriteFile(h.r.Home, "fail", "")
	h.r.Commit(h.r.Root, map[string]string{"docs/d.md": "3\n"}, "docs: 3")
	if res := h.run(context.Background(), true, false, steps(failing)); res.Steps[0].Status != model.StepReused {
		t.Fatalf("pass not reused: %v", statuses(res))
	}
	h.r.Commit(h.r.Root, map[string]string{"docs/d.md": "4\n"}, "docs: 4")
	h.run(context.Background(), false, false, steps(failing)) // fresh run fails
	h.r.Commit(h.r.Root, map[string]string{"docs/d.md": "5\n"}, "docs: 5")
	if res := h.run(context.Background(), true, false, steps(failing)); res.Steps[0].Status != model.StepFail {
		t.Fatalf("an older pass was reused over a newer failure: %v", statuses(res))
	}
}

func TestExecuteAllowDirtyRecordsNothing(t *testing.T) {
	h := newHarness(t)
	src := plan.Step{Name: "src", Run: "true", Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"}}
	h.run(context.Background(), true, false, steps(src))
	headTree := h.r.Git("rev-parse", "HEAD^{tree}")
	before, _ := h.receipts.List(headTree)
	allowDirty := func(content string) *Result {
		t.Helper()
		h.out.Reset()
		res, err := Execute(h.env(context.Background()), Run{Label: "unit-u", Dir: h.r.Root, Git: gitx.New(h.r.Root, h.r.Env()), Steps: steps(src),
			Subject: model.UnitSubject("u"), Level: plan.LevelUnit, Commit: h.r.RevParse("HEAD"), Content: content, AllowDirty: true, Reuse: true})
		if err != nil {
			t.Fatal(err)
		}
		if res.Steps[0].Status != model.StepOK || res.Steps[0].Receipt != "" || strings.Contains(h.out.String(), "[SKIP]") {
			t.Fatalf("--allow-dirty run reused or recorded: %+v\n%s", res.Steps[0], h.out.String())
		}
		return res
	}
	// A clean tree: still no receipt, and HEAD's evidence is untouched.
	allowDirty(headTree)
	if after, _ := h.receipts.List(headTree); len(after) != len(before) {
		t.Fatalf("--allow-dirty on a clean tree wrote receipts: %d -> %d", len(before), len(after))
	}
	// A dirty tree is its own content; nothing is recorded for it either.
	h.r.WriteFile(h.r.Root, "src/a.txt", "dirty\n")
	tree, err := WorktreeTree(gitx.New(h.r.Root, h.r.Env()))
	if err != nil {
		t.Fatal(err)
	}
	if tree == headTree {
		t.Fatal("worktree tree equals HEAD's")
	}
	if staged := h.r.Git("diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("the real index changed: %q", staged)
	}
	allowDirty(tree)
	if all, _ := h.receipts.List(tree); len(all) != 0 {
		t.Fatalf("dirty receipts: %+v", all)
	}
}

// A Go closure step whose closure cannot be computed is keyed by its
// content and never carried to other content, nor rerun-skipped.
func TestExecuteUnreusableClosure(t *testing.T) {
	h := newHarness(t)
	esc := plan.Step{Name: "esc", Run: "true", Reuse: policy.ReuseGoModuleClosure, Modules: []string{"nowhere"}}
	content := h.r.Git("rev-parse", "HEAD^{tree}")
	h.run(context.Background(), true, false, steps(esc))
	res := h.run(context.Background(), true, false, steps(esc))
	if res.Steps[0].Status != model.StepOK {
		t.Fatalf("status %v", statuses(res))
	}
	rc, _ := h.receipts.Latest(content, "esc")
	if rc == nil || rc.InputKey != content || rc.DefHash == "" {
		t.Fatalf("receipt: %+v", rc)
	}
}

func TestExecuteInterruptedRecordsNothing(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	res := h.run(ctx, true, false, steps(plan.Step{Name: "long", Run: "sleep 30"}, plan.Step{Name: "next", Run: "true"}))
	if !res.Interrupted || res.OK {
		t.Fatalf("interrupted=%v ok=%v", res.Interrupted, res.OK)
	}
	if all, _ := h.receipts.List(h.r.Git("rev-parse", "HEAD^{tree}")); len(all) != 0 {
		t.Fatalf("an interrupted run wrote receipts: %+v", all)
	}
	log, _ := os.ReadFile(res.Log)
	if !strings.Contains(string(log), "[stopped: interrupted]") || !strings.Contains(string(log), "[not run: interrupted]") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestExecuteInterruptedPreservesCompletedOKReceipts(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(600 * time.Millisecond)
		cancel()
	}()
	s := steps(
		plan.Step{Name: "fast", Run: "true", Lane: "a"},
		plan.Step{Name: "slow", Run: "sleep 30", Lane: "b"},
	)
	res := h.run(ctx, true, false, s)
	if !res.Interrupted || res.OK {
		t.Fatalf("interrupted=%v ok=%v", res.Interrupted, res.OK)
	}
	content := h.r.Git("rev-parse", "HEAD^{tree}")
	fastRC, err := h.receipts.Latest(content, "fast")
	if err != nil || fastRC == nil || fastRC.Result != model.PASS {
		t.Fatalf("expected fast OK step receipt to be preserved on interrupt, got %+v err=%v", fastRC, err)
	}
	slowRC, err := h.receipts.Latest(content, "slow")
	if err != nil || slowRC != nil {
		t.Fatalf("canceled step must not write a receipt, got %+v err=%v", slowRC, err)
	}
}

func TestExecuteStartFailureIsUnknown(t *testing.T) {
	h := newHarness(t)
	content := h.r.Git("rev-parse", "HEAD^{tree}")
	res, err := Execute(h.env(context.Background()), Run{Label: "unit-u", Dir: filepath.Join(h.r.Home, "missing"), Git: gitx.New(h.r.Root, h.r.Env()),
		Steps: steps(plan.Step{Name: "x", Run: "true"}), Subject: model.UnitSubject("u"), Level: plan.LevelUnit, Commit: h.r.RevParse("HEAD"), Content: content})
	if err != nil {
		t.Fatal(err)
	}
	rc, _ := h.receipts.Latest(content, "x")
	if res.OK || rc == nil || rc.Result != model.UNKNOWN || len(rc.Problems) == 0 || !strings.HasPrefix(rc.Problems[0], "could not start: ") {
		t.Fatalf("ok=%v receipt=%+v", res.OK, rc)
	}
}

func TestEphemeral(t *testing.T) {
	r := testutil.NewRepo(t)
	g := gitx.New(r.Root, r.Env())
	base := r.WorktreeBase()
	head := r.RevParse("HEAD")
	wt, cleanup, err := Ephemeral(g, base, head, "_check-x", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if wt != filepath.Join(base, "_check-x") {
		t.Fatalf("stable path not used: %s", wt)
	}
	list := r.Git("worktree", "list", "--porcelain")
	if !strings.Contains(list, "detached") || !strings.Contains(list, "locked train pid ") {
		t.Fatalf("worktree list:\n%s", list)
	}
	// In use by a live process: a one-off path instead.
	wt2, cleanup2, err := Ephemeral(g, base, head, "_check-x", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(wt2), ".train-ops-") {
		t.Fatalf("fallback path: %s", wt2)
	}
	cleanup2()
	cleanup()
	for _, p := range []string{wt, wt2} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s left behind", p)
		}
	}
	// Left by a dead process: removed and recreated at the stable path.
	r.Git("worktree", "add", "-q", "--detach", "--lock", "--reason", "train pid 999999", filepath.Join(base, "_check-y"), head)
	if PIDAlive(999999) {
		t.Skip("pid 999999 exists")
	}
	wt3, cleanup3, err := Ephemeral(g, base, head, "_check-y", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup3()
	if wt3 != filepath.Join(base, "_check-y") {
		t.Fatalf("stale stable worktree not reclaimed: %s", wt3)
	}
}

// One-off checkouts a killed process left are removed; a live process's,
// and a worktree train did not lock, are kept.
func TestSweepOrphans(t *testing.T) {
	r := testutil.NewRepo(t)
	g := gitx.New(r.Root, r.Env())
	base := r.WorktreeBase()
	head := r.RevParse("HEAD")
	if PIDAlive(999999) {
		t.Skip("pid 999999 exists")
	}
	dead := filepath.Join(base, ".train-ops-999999-1")
	live := filepath.Join(base, fmt.Sprintf(".train-ops-%d-1", os.Getpid()))
	unlocked := filepath.Join(base, ".train-ops-999999-2")
	r.Git("worktree", "add", "-q", "--detach", "--lock", "--reason", "train pid 999999", dead, head)
	r.Git("worktree", "add", "-q", "--detach", "--lock", "--reason", fmt.Sprintf("train pid %d", os.Getpid()), live, head)
	r.Git("worktree", "add", "-q", "--detach", unlocked, head)
	SweepOrphans(g, base)
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("%s left behind", dead)
	}
	for _, p := range []string{live, unlocked} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s removed: %v", p, err)
		}
	}
	if list := r.Git("worktree", "list", "--porcelain"); strings.Contains(list, dead) {
		t.Fatalf("still listed:\n%s", list)
	}
}

// An advisory step that fails is noted, stops nothing and leaves the run
// passing; its receipt still records the failure.
func TestExecuteAdvisoryFailureGatesNothing(t *testing.T) {
	h := newHarness(t)
	res := h.run(context.Background(), false, false, steps(
		plan.Step{Name: "regression: a.go:1", Run: "echo unsound; exit 3", Advisory: true},
		plan.Step{Name: "after", Run: "true"},
	))
	if got := strings.Join(statuses(res), ","); !res.OK || got != model.StepFail+","+model.StepOK || res.Excerpt != "" {
		t.Fatalf("ok=%v statuses=%s excerpt=%q", res.OK, got, res.Excerpt)
	}
	if out := h.out.String(); !strings.Contains(out, "[NOTE] regression: a.go:1 did not pass") || strings.Contains(out, "[FAIL]") {
		t.Fatalf("output:\n%s", out)
	}
	rc, err := h.receipts.Latest(h.r.Git("rev-parse", "HEAD^{tree}"), "regression: a.go:1")
	if err != nil || rc == nil || rc.Result != model.FAIL {
		t.Fatalf("receipt = %+v, %v", rc, err)
	}
	// The same failure in a step that gates fails the run, as before.
	res = h.run(context.Background(), false, false, steps(plan.Step{Name: "regression: a.go:1", Run: "exit 3"}))
	if res.OK {
		t.Fatal("a gating step's failure passed the run")
	}
}

// An advisory step that times out gates nothing either: its receipt says
// timed out and the next step runs.
func TestExecuteAdvisoryTimeoutGatesNothing(t *testing.T) {
	h := newHarness(t)
	res := h.run(context.Background(), false, false, steps(
		plan.Step{Name: "regression: a.go:1", Run: "sleep 30", Advisory: true, Timeout: 300 * time.Millisecond},
		plan.Step{Name: "after", Run: "true"},
	))
	if got := strings.Join(statuses(res), ","); !res.OK || got != model.StepTimeout+","+model.StepOK {
		t.Fatalf("ok=%v statuses=%s\n%s", res.OK, got, h.out.String())
	}
	if out := h.out.String(); !strings.Contains(out, "[NOTE] regression: a.go:1 did not pass") || !strings.Contains(out, "timed out after") {
		t.Fatalf("output:\n%s", out)
	}
	rc, err := h.receipts.Latest(h.r.Git("rev-parse", "HEAD^{tree}"), "regression: a.go:1")
	if err != nil || rc == nil || !rc.TimedOut {
		t.Fatalf("receipt = %+v, %v", rc, err)
	}
}

// A step whose inner test runner prints Go's test-timeout panic before the
// outer step timeout fires is still recorded as a timeout (UNKNOWN), not a
// deterministic failure.
func TestExecuteInnerTestTimeoutMarksTimeoutReceipt(t *testing.T) {
	if !HasInnerTimeout("ok pkg 1s\npanic: test timed out after 2m0s\ngoroutine 1:") {
		t.Fatal("expected HasInnerTimeout to match Go test timeout panic")
	}
	if !HasInnerTimeout("  panic: test timed out after 10m0s\n") {
		t.Fatal("expected HasInnerTimeout to match indented Go test timeout panic")
	}
	if HasInnerTimeout("--- FAIL: TestFoo (0.1s)\n    foo_test.go:10: want 1 got 2\n") {
		t.Fatal("unexpected HasInnerTimeout match on regular test failure")
	}
	h := newHarness(t)
	res := h.run(context.Background(), false, false, steps(
		plan.Step{Name: "sample-race", Run: `echo "panic: test timed out after 2m0s"; exit 2`},
	))
	if res.OK {
		t.Fatal("inner timeout step must not pass the run")
	}
	if got := strings.Join(statuses(res), ","); got != model.StepTimeout {
		t.Fatalf("statuses = %s, want %s", got, model.StepTimeout)
	}
	rc, err := h.receipts.Latest(h.r.Git("rev-parse", "HEAD^{tree}"), "sample-race")
	if err != nil || rc == nil || !rc.TimedOut || rc.Result != model.UNKNOWN {
		t.Fatalf("receipt = %+v, %v (want TimedOut=true Result=UNKNOWN)", rc, err)
	}
}

func TestExecuteOnBeforeSharedGating(t *testing.T) {
	// Leading exclusive step fails -> OnBeforeShared must NOT fire.
	h := newHarness(t)
	fired := 0
	r := h.runOf(steps(
		plan.Step{Name: "hygiene", Exclusive: true, Run: "exit 1"},
		plan.Step{Name: "tests", Lane: "a", Run: "true"},
	))
	r.OnBeforeShared = func() { fired++ }
	res, err := Execute(h.env(context.Background()), r)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || fired != 0 {
		t.Fatalf("ok=%v fired=%d, want ok=false fired=0", res.OK, fired)
	}

	// Leading exclusive step passes -> OnBeforeShared fires exactly once before shared lane runs.
	marker := filepath.Join(t.TempDir(), "order.log")
	r2 := h.runOf(steps(
		plan.Step{Name: "hygiene", Exclusive: true, Run: fmt.Sprintf("echo hygiene >> %q", marker)},
		plan.Step{Name: "tests", Lane: "a", Run: fmt.Sprintf("echo tests >> %q", marker)},
	))
	r2.OnBeforeShared = func() {
		fired++
		f, _ := os.OpenFile(marker, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if f != nil {
			_, _ = f.WriteString("review\n")
			_ = f.Close()
		}
	}
	res, err = Execute(h.env(context.Background()), r2)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || fired != 1 {
		t.Fatalf("ok=%v fired=%d, want ok=true fired=1", res.OK, fired)
	}
	data, _ := os.ReadFile(marker)
	order := strings.TrimSpace(string(data))
	if order != "hygiene\nreview\ntests" {
		t.Fatalf("execution order = %q, want %q", order, "hygiene\nreview\ntests")
	}
}
