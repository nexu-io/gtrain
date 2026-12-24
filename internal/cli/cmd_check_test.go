package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/checkrun"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

const checkTestPolicy = `version: 1
checks:
  unit:
    - name: state is ok
      run: grep -q ok src/state.txt
      reuse: input-files
      inputs: [src/]
      lane: a
    - name: always
      run: echo always
      lane: b
  train:
    - name: train state
      run: grep -q ok src/state.txt && pwd
`

// checkRepo is a repository with a policy on main, a registered unit u1
// with one commit, and the train it targets.
func checkRepo(t *testing.T) (*testutil.Repo, string) {
	t.Helper()
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": checkTestPolicy}, "chore: add the check policy")
	base := r.RevParse("HEAD")
	wt := r.AddWorktree("u1", "unit/u1", "main")
	r.Commit(wt, map[string]string{"src/state.txt": "ok\n"}, "feat: add state")
	res := run(t, r, r.Root, func(c *Ctx) error {
		commitAs(t, c, "agent:codex-abcd1234", model.TrainSubject("train/0.7.16"), model.TrainStarted{Base: "origin/main", BaseSHA: base, Activate: true})
		commitAs(t, c, "agent:codex-abcd1234", model.UnitSubject("u1"), model.UnitCreated{Branch: "unit/u1", Worktree: wt, ForkPoint: base, TargetTrain: "train/0.7.16"})
		return nil
	}, "x-write")
	if res.code != 0 {
		t.Fatalf("%+v", res)
	}
	return r, wt
}

func mustCode(t *testing.T, res result, code int, args string) {
	t.Helper()
	if res.code != code {
		t.Fatalf("%s: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", args, res.code, code, res.stdout, res.stderr)
	}
}

func unitState(t *testing.T, r *testutil.Repo) *state.Unit {
	t.Helper()
	l := probe.ctx.Ledger
	st, err := l.State()
	if err != nil {
		t.Fatal(err)
	}
	return st.Units["u1"]
}

func TestCheckReviewLinesFollowGate(t *testing.T) {
	const suggestions = "FINDING: P1 | a.go:2 | naming\nFINDING: P2 | a.go:3 | wording\n"
	for _, tc := range []struct {
		name       string
		blocker    string
		reviewCode int
	}{
		{name: "suggestions only"},
		{name: "open blocker", blocker: rvBlocker + "\n", reviewCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRVFix(t)
			head := f.r.Commit(f.wt, map[string]string{"a.go": "package a\n"}, "feat: add a")
			f.setAnswer(tc.blocker + suggestions + "VERDICT: BLOCK\n")
			expect(t, "review", f.run(f.wt, "review", "--model", "opus"), tc.reviewCode, nil, nil)
			report := f.state().Units["u1"].Review.ReportPath
			res := f.run(f.wt, "check", "--no-review", "--cmd", "true")
			prefix := "L1 review of " + checkrun.Short(head) + ": "
			want := prefix + "PASS. Findings recorded as suggestions (2) do not block the gate. Full report: " + report + "\n"
			if tc.blocker != "" {
				want = prefix + "BLOCK\n  P1 a.go:1 — nil map write\n  full report: " + report +
					"\n  Run `gtrain run u1` to fix the blockers and review again automatically.\n"
			}
			expect(t, "check", res, 0, []string{want + "Unit 'u1' check PASSED"}, nil)
		})
	}
}

func TestCheckUnitEndToEnd(t *testing.T) {
	r, wt := checkRepo(t)
	head := r.GitIn(wt, "rev-parse", "HEAD")
	receipts := &ledger.Receipts{Dir: filepath.Join(r.StateDir, "receipts")}
	tree := func() string { return r.GitIn(wt, "rev-parse", "HEAD^{tree}") }

	res := run(t, r, r.Root, nil, "check", "u1", "--no-review")
	mustCode(t, res, 0, "check u1")
	for _, want := range []string{
		"Checking unit 'u1' @ " + checkrun.Short(head) + " (1 changed files, 2 steps)...\n",
		"  [OK] state is ok (", "  [OK] always (", "Full log: ",
		"Unit 'u1' check PASSED @ " + checkrun.Short(head) + "\n",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, res.stdout)
		}
	}
	first, _ := receipts.Latest(tree(), "state is ok")
	if first == nil || first.Result != model.PASS || first.DefHash == "" || first.InputKey == "" || first.Commit != head {
		t.Fatalf("receipt: %+v", first)
	}
	run(t, r, r.Root, func(*Ctx) error { return nil }, "x-read")
	if u := unitState(t, r); u.Check == nil || !u.Check.OK || u.Check.SHA != head || u.CheckSteps["always"].SHA != head {
		t.Fatalf("unit state: %+v", u)
	}

	// Only a file outside the step's inputs changes: carried forward.
	r.Commit(wt, map[string]string{"docs/note.md": "x\n"}, "docs: add a note")
	res = run(t, r, wt, nil, "check", "--no-review")
	mustCode(t, res, 0, "check (second)")
	if want := "  [SKIP] state is ok — passed at " + checkrun.Short(head) + ", nothing it reads changed since\n"; !strings.Contains(res.stdout, want) || !strings.Contains(res.stdout, "  [OK] always (") {
		t.Fatalf("stdout lacks the reuse line:\n%s", res.stdout)
	}
	if rc, _ := receipts.Latest(tree(), "state is ok"); rc == nil || rc.ReusedFrom != first.ID || rc.Result != model.PASS {
		t.Fatalf("carried receipt: %+v", rc)
	}
	res = run(t, r, wt, nil, "check", "--no-review", "--fresh")
	mustCode(t, res, 0, "check --fresh")
	if strings.Contains(res.stdout, "[SKIP]") {
		t.Fatalf("--fresh reused:\n%s", res.stdout)
	}

	// --json: the event payload on stdout, the progress on stderr.
	res = run(t, r, wt, nil, "--json", "check", "--no-review")
	mustCode(t, res, 0, "--json check")
	var j struct {
		Subject model.Subject     `json:"subject"`
		OK      bool              `json:"ok"`
		Steps   []model.CheckStep `json:"steps"`
		Content string            `json:"content"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &j); err != nil || !j.OK || len(j.Steps) != 2 || j.Content != tree() || j.Subject != model.UnitSubject("u1") {
		t.Fatalf("json %v: %s", err, res.stdout)
	}
	if !strings.Contains(res.stderr, "Unit 'u1' check PASSED") {
		t.Fatalf("stderr: %s", res.stderr)
	}

	// --cmd replaces the plan with one step.
	res = run(t, r, wt, nil, "check", "--no-review", "--cmd", "echo custom")
	mustCode(t, res, 0, "check --cmd")
	if !strings.Contains(res.stdout, "(2 changed files, 1 steps)") || !strings.Contains(res.stdout, "  [OK] custom override check (") {
		t.Fatalf("stdout:\n%s", res.stdout)
	}

	// A dirty worktree is refused; --allow-dirty runs it and never passes.
	r.WriteFile(wt, "src/state.txt", "bad\n")
	res = run(t, r, wt, nil, "check", "--no-review")
	mustCode(t, res, 1, "dirty check")
	if !strings.Contains(res.stderr, "has uncommitted files; commit or clean before `gtrain check`:\n") || !strings.Contains(res.stderr, "src/state.txt") {
		t.Fatalf("stderr:\n%s", res.stderr)
	}
	res = run(t, r, wt, nil, "check", "--no-review", "--allow-dirty")
	mustCode(t, res, 1, "check --allow-dirty")
	if !strings.Contains(res.stderr, "--- Failure Excerpt ---\nFailed step: state is ok\nCommand: grep -q ok src/state.txt\n") {
		t.Fatalf("stderr:\n%s", res.stderr)
	}
	if rc, _ := receipts.Latest(tree(), "state is ok"); rc == nil || rc.Result != model.PASS {
		t.Fatalf("a dirty run shadowed HEAD's evidence: %+v", rc)
	}
	run(t, r, r.Root, nil, "x-read")
	if u := unitState(t, r); u.Check == nil || !u.Check.Dirty || u.CheckSteps["state is ok"].SHA == "" {
		t.Fatalf("dirty check folded: %+v", u)
	}
	r.WriteFile(wt, "src/state.txt", "ok\n")
	// A passing --allow-dirty run records no receipt, dirty or clean.
	r.WriteFile(wt, "src/extra.txt", "x\n")
	res = run(t, r, wt, nil, "check", "--no-review", "--allow-dirty")
	mustCode(t, res, 0, "passing --allow-dirty")
	dirtyTree, err := checkrun.WorktreeTree(probe.ctx.GitAt(wt))
	if err != nil {
		t.Fatal(err)
	}
	if all, _ := receipts.List(dirtyTree); len(all) != 0 {
		t.Fatalf("dirty receipts: %+v", all)
	}
	if err := os.Remove(filepath.Join(wt, "src", "extra.txt")); err != nil {
		t.Fatal(err)
	}
	before, _ := receipts.List(tree())
	res = run(t, r, wt, nil, "check", "--no-review", "--allow-dirty")
	mustCode(t, res, 0, "--allow-dirty on a clean tree")
	if after, _ := receipts.List(tree()); len(after) != len(before) {
		t.Fatalf("--allow-dirty on a clean tree wrote receipts: %d -> %d", len(before), len(after))
	}

	// Commit hygiene.
	bad := r.Commit(wt, map[string]string{"src/x.txt": "x\n"}, "修复")
	res = run(t, r, wt, nil, "check", "--no-review")
	mustCode(t, res, 1, "hygiene")
	if !strings.Contains(res.stderr, "  [FAIL] commit hygiene: "+checkrun.Short(bad)+": commit subject must be in English ('修复')\n") || !strings.Contains(res.stderr, "commit hygiene gate failed") {
		t.Fatalf("stderr:\n%s", res.stderr)
	}
	r.GitIn(wt, "reset", "-q", "--hard", "HEAD~1")

	// Usage errors.
	mustCode(t, run(t, r, r.Root, nil, "check", "nope", "--no-review"), 1, "unknown unit")
	mustCode(t, run(t, r, r.Root, nil, "check", "--no-review"), 1, "no unit here")
	mustCode(t, run(t, r, wt, nil, "check", "--no-review", "--timeout", "soon"), model.ExitUsage, "bad timeout")
}

func TestCheckTrainEndToEnd(t *testing.T) {
	r, wt := checkRepo(t)
	r.Commit(wt, map[string]string{"docs/n.md": "n\n"}, "docs: note")
	r.Branch("train/0.7.16", "unit/u1")
	sha := r.RevParse("train/0.7.16")

	res := run(t, r, r.Root, nil, "check", "--train")
	mustCode(t, res, 0, "check --train")
	for _, want := range []string{
		"Checking train 'train/0.7.16' @ " + checkrun.Short(sha) + " (2 changed files, 1 steps)...\n",
		"  [OK] train state (", "Train 'train/0.7.16' integration check PASSED @ " + checkrun.Short(sha) + "\n",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, res.stdout)
		}
	}
	stable := filepath.Join(r.WorktreeBase(), "_check-0.7.16")
	logPath := strings.TrimSpace(strings.SplitN(strings.SplitN(res.stdout, "Full log: ", 2)[1], "\n", 2)[0])
	log, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(log), stable+"\n") {
		t.Fatalf("the step did not run in %s (%v):\n%s", stable, err, log)
	}
	if _, err := os.Stat(stable); !os.IsNotExist(err) {
		t.Fatalf("throwaway checkout left behind: %v", err)
	}
	run(t, r, r.Root, nil, "x-read")
	st, _ := probe.ctx.Ledger.State()
	if tr := st.Train("train/0.7.16"); tr == nil || tr.CheckedSHA != sha {
		t.Fatalf("train state: %+v", tr)
	}

	res = run(t, r, r.Root, nil, "check", "--train", "0.7.16", "--cmd", "echo nope; exit 2")
	mustCode(t, res, 1, "failing train check")
	if !strings.Contains(res.stdout, "Tip: `gtrain bisect` finds the unit that broke integration; evict it with `gtrain drop <unit> --restore-worktree`.\n") ||
		!strings.Contains(res.stderr, "Failed step: custom override check\nCommand: echo nope; exit 2\nnope") {
		t.Fatalf("stdout:\n%s\nstderr:\n%s", res.stdout, res.stderr)
	}
	st, _ = probe.ctx.Ledger.State()
	// Only successful checks store the SHA; a --cmd run leaves the
	// per-step record alone.
	if tr := st.Train("train/0.7.16"); tr.CheckedSHA != "" || tr.CheckSteps["train state"].SHA != sha {
		t.Fatalf("train state after a failed check: %+v", tr)
	}
}

func TestPolicyCheckCommand(t *testing.T) {
	r, wt := checkRepo(t)
	res := run(t, r, wt, nil, "policy", "check")
	mustCode(t, res, 0, "policy check")
	for _, want := range []string{
		"Policy: " + filepath.Join(wt, ".train", "policy") + " (valid)\n",
		"Unit-level plan for 1 changed files (unit 'u1' since its fork point): 2 steps\n",
		"  1. state is ok  [lane a, reuse input-files, timeout 1h0m0s, policy]\n     $ grep -q ok src/state.txt\n",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, res.stdout)
		}
	}
	res = run(t, r, r.Root, nil, "policy", "check", "--train", "--file", "src/a", "--file", "b")
	mustCode(t, res, 0, "policy check --train")
	if !strings.Contains(res.stdout, "Train-level plan for 2 changed files (--file): 1 steps\n  1. train state  [alone, reuse none, timeout 1h0m0s, policy]\n") {
		t.Fatalf("stdout:\n%s", res.stdout)
	}
	res = run(t, r, wt, nil, "--json", "policy", "check", "--diff", "main")
	mustCode(t, res, 0, "--json policy check")
	var j policyJSON
	if err := json.Unmarshal([]byte(res.stdout), &j); err != nil || j.Level != model.LevelUnit || len(j.Steps) != 2 || len(j.Files) != 1 || j.Steps[0].DefHash == "" {
		t.Fatalf("json %v: %s", err, res.stdout)
	}
	mustCode(t, run(t, r, wt, nil, "policy", "check", "--file", "a", "--diff", "main"), model.ExitUsage, "--file with --diff")

	r.WriteFile(r.Root, ".train/policy", checkTestPolicy+"surprise: 1\n")
	res = run(t, r, r.Root, nil, "policy", "check")
	mustCode(t, res, 1, "invalid policy")
	if !strings.Contains(res.stderr, "invalid policy: ") || !strings.Contains(res.stderr, "surprise") {
		t.Fatalf("stderr:\n%s", res.stderr)
	}
}

// Compatibility: an empty plan passes at unit level and
// is refused at train level.
func TestCheckEmptyPlan(t *testing.T) {
	r := testutil.NewRepo(t)
	base := r.RevParse("HEAD")
	wt := r.AddWorktree("u1", "unit/u1", "main")
	r.Commit(wt, map[string]string{"notes.txt": "x\n"}, "docs: add notes")
	run(t, r, r.Root, func(c *Ctx) error {
		commitAs(t, c, "agent:codex-abcd1234", model.TrainSubject("train/0.7.16"), model.TrainStarted{Base: "origin/main", BaseSHA: base, Activate: true})
		commitAs(t, c, "agent:codex-abcd1234", model.UnitSubject("u1"), model.UnitCreated{Branch: "unit/u1", Worktree: wt, ForkPoint: base})
		return nil
	}, "x-write")
	res := run(t, r, wt, nil, "check", "--no-review")
	mustCode(t, res, 0, "empty unit plan")
	if !strings.Contains(res.stdout, "(1 changed files, 0 steps)...\n") || !strings.Contains(res.stdout, "Unit 'u1' check PASSED") {
		t.Fatalf("stdout:\n%s", res.stdout)
	}
	r.Branch("train/0.7.16", "unit/u1")
	res = run(t, r, r.Root, nil, "check", "--train")
	mustCode(t, res, 1, "empty train plan")
	if !strings.Contains(res.stderr, "no check plan for this repository; pass `--cmd '<command>'`") {
		t.Fatalf("stderr:\n%s", res.stderr)
	}
}

// An older check of a unit that finishes after a newer one must not narrow
// the unit's dependencies from its outdated head over the newer result.
func TestCheckNarrowingSkipsAUnitThatMoved(t *testing.T) {
	const tr, actor = "train/0.7.16", "agent:codex-abcd1234"
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": "version: 1\nchecks:\n  unit:\n    - name: always\n      run: echo always\n"}, "chore: add the check policy")
	base := r.RevParse("HEAD")
	ewt := r.AddWorktree("e", "unit/e", "main")
	eSHA := r.Commit(ewt, map[string]string{"e.txt": "e\n"}, "feat: add e")
	// u1 forks above e, boarded on the train; an earlier check narrowed e
	// away because u1 only adds f.txt.
	wt := r.AddWorktree("u1", "unit/u1", eSHA)
	older := r.Commit(wt, map[string]string{"f.txt": "f\n"}, "feat: add f")
	res := run(t, r, r.Root, func(c *Ctx) error {
		commitAs(t, c, actor, model.TrainSubject(tr), model.TrainStarted{Base: "origin/main", BaseSHA: base, Activate: true})
		commitAs(t, c, actor, model.UnitSubject("e"), model.UnitCreated{Branch: "unit/e", Worktree: ewt, ForkPoint: base, TargetTrain: tr})
		commitAs(t, c, actor, model.UnitSubject("e"), model.UnitBoarded{Train: tr, Entry: model.TrainUnit{Name: "e", Files: []string{"e.txt"}, TrainSHAs: []string{eSHA}}})
		commitAs(t, c, actor, model.UnitSubject("u1"), model.UnitCreated{Branch: "unit/u1", Worktree: wt, ForkPoint: eSHA, TargetTrain: tr,
			DependsOn: []string{}, DepsPosition: []string{"e"}})
		return nil
	}, "x-write")
	mustCode(t, res, 0, "seed")

	// While the check of older runs, u1 edits e's file and a newer check
	// runs to completion: it depends on e again.
	saved := checkStartReview
	t.Cleanup(func() { checkStartReview = saved })
	var newer string
	var nested result
	checkStartReview = func(*Ctx, *state.Unit, string, string) (string, error) {
		newer = r.Commit(wt, map[string]string{"e.txt": "e, edited by u1\n"}, "feat: edit e")
		nested = run(t, r, r.Root, nil, "check", "u1", "--no-review")
		return "", nil
	}
	res = run(t, r, r.Root, nil, "check", "u1")
	mustCode(t, nested, 0, "newer check")
	mustCode(t, res, 0, "older check")
	if strings.Contains(nested.stdout, "Dependencies:") {
		t.Fatalf("newer check stdout:\n%s", nested.stdout)
	}
	if want := "Dependencies: narrowing skipped because unit 'u1' moved while this check ran.\n"; !strings.Contains(res.stdout, want) || strings.Contains(res.stderr, "warning") {
		t.Fatalf("older check lacks %q:\nstdout:\n%s\nstderr:\n%s", want, res.stdout, res.stderr)
	}
	run(t, r, r.Root, nil, "x-read")
	u := unitState(t, r)
	if strings.Join(u.DependsOn, ",") != "e" || strings.Join(u.DepsPosition, ",") != "e" {
		t.Fatalf("after the older check: depends_on %v deps_position %v (newer %s)", u.DependsOn, u.DepsPosition, checkrun.Short(newer))
	}
	// The older check's result itself is still recorded.
	if u.Check == nil || u.Check.SHA != older || !u.Check.OK {
		t.Fatalf("check record %+v, want the older check at %s", u.Check, checkrun.Short(older))
	}
	// Nor does a check that started from another registration or train.
	for field, change := range map[string]func(*state.Unit){
		"worktree":     func(s *state.Unit) { s.Worktree += "-old" },
		"branch":       func(s *state.Unit) { s.Branch = "unit/u1-old" },
		"fork point":   func(s *state.Unit) { s.ForkPoint = base },
		"target train": func(s *state.Unit) { s.TargetTrain = "train/0.7.15" },
	} {
		res := run(t, r, r.Root, func(c *Ctx) error {
			st, err := c.State()
			if err != nil {
				return err
			}
			snap := *st.Units["u1"]
			change(&snap)
			if _, _, err := narrowUnitDeps(c, &snap, newer); !errors.Is(err, errCheckUnitMoved) {
				return Failf("%s changed: narrowing returned %v", field, err)
			}
			return nil
		}, "x-write")
		mustCode(t, res, 0, field)
	}
}

// A unit that changes a file an earlier open unit also changes is stopped
// before its steps run; the earlier unit, a disjoint unit and one built on
// the earlier unit (--on) are not, and --allow-overlap lets it through.
func TestCheckStopsTheLaterOfTwoUnitsSharingFiles(t *testing.T) {
	r, _ := checkRepo(t)
	base := r.RevParse("main")
	created := time.Now().Add(time.Minute)
	add := func(name string, files map[string]string, deps ...string) {
		wt := r.AddWorktree(name, "unit/"+name, "main")
		r.Commit(wt, files, "feat: "+name)
		created = created.Add(time.Second) // spawned in this order, never in the same second
		res := run(t, r, r.Root, func(c *Ctx) error {
			ev := model.MustNew(model.UnitSubject(name), model.UnitCreated{Branch: "unit/" + name, Worktree: wt, ForkPoint: base, TargetTrain: "train/0.7.16", DepsNamed: deps})
			ev.Actor, ev.At = "agent:codex-abcd1234", model.FormatTime(created)
			_, err := c.Commit(ev)
			return err
		}, "x-write")
		mustCode(t, res, 0, "create "+name)
	}
	add("u4", map[string]string{"src/state.txt": "ok\n"}, "u1")
	add("u2", map[string]string{"src/state.txt": "ok\n", "src/b.txt": "b\n"})
	add("u3", map[string]string{"src/c.txt": "c\n"})

	res := run(t, r, r.Root, nil, "check", "u2", "--no-review")
	mustCode(t, res, 1, "check u2")
	if want := "unit 'u2' changes files that earlier open unit(s) also change: u1 (src/state.txt)"; !strings.Contains(res.stderr, want) {
		t.Fatalf("stderr %q, want %q", res.stderr, want)
	}
	if strings.Contains(res.stdout, "Checking unit") {
		t.Fatalf("steps ran:\n%s", res.stdout)
	}
	mustCode(t, run(t, r, r.Root, nil, "check", "u2", "--no-review", "--allow-overlap"), 0, "check u2 --allow-overlap")
	mustCode(t, run(t, r, r.Root, nil, "check", "u1", "--no-review"), 0, "check u1")
	mustCode(t, run(t, r, r.Root, nil, "check", "u3", "--no-review", "--cmd", "true"), 0, "check u3")
	mustCode(t, run(t, r, r.Root, nil, "check", "u4", "--no-review"), 0, "check u4")
}

// The train check runs every step and names each failure; --fail-fast
// stops at the first one, as the unit check does.
func TestCheckTrainNamesEveryFailingStep(t *testing.T) {
	r, wt := checkRepo(t)
	r.Commit(wt, map[string]string{".train/policy": "version: 1\nchecks:\n  train:\n    - {name: first, run: 'echo one; exit 2'}\n    - {name: middle, run: 'true'}\n    - {name: last, run: 'echo three; exit 3'}\n"}, "chore: a train plan with two failing steps")
	r.Branch("train/0.7.16", "unit/u1")

	res := run(t, r, r.Root, nil, "check", "--train")
	mustCode(t, res, 1, "check --train")
	for _, want := range []string{"  [FAIL] first (", "  [OK] middle (", "  [FAIL] last ("} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, res.stdout)
		}
	}
	for _, want := range []string{"2 steps failed.", "Failed step: first\n", "Failed step: last\n"} {
		if !strings.Contains(res.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, res.stderr)
		}
	}

	res = run(t, r, r.Root, nil, "check", "--train", "--fail-fast")
	mustCode(t, res, 1, "check --train --fail-fast")
	if !strings.Contains(res.stdout, "  [FAIL] first (") || strings.Contains(res.stdout, "middle (") || strings.Contains(res.stdout, "last (") {
		t.Fatalf("--fail-fast ran past the first failure:\n%s", res.stdout)
	}
	if strings.Contains(res.stderr, "steps failed.") || !strings.Contains(res.stderr, "Failed step: first\n") {
		t.Fatalf("--fail-fast excerpt:\n%s", res.stderr)
	}
}
