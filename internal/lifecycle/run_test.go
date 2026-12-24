package lifecycle_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/lifecycle"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/rules"
)

// workerFake answers worker sessions: commit commits a file in the unit
// worktree, code is the exit code.
func workerFake(s *sandbox, commit bool, code int) func(runner.Request) (runner.Result, error) {
	return func(req runner.Request) (runner.Result, error) {
		if commit {
			s.r.Commit(req.Dir, map[string]string{"work.txt": req.Backend.Model + "\n"}, "feat: work")
		}
		return runner.Result{Label: req.Backend.Label(), Report: "done: abc\n", Code: code, Elapsed: time.Second, Log: req.LogPath}, nil
	}
}

func budgetEvents(s *sandbox, unit string) []model.BudgetExhausted {
	var out []model.BudgetExhausted
	add := func(ev model.Event) {
		if ev.Type == model.TypeBudgetExhausted && ev.Subject == model.UnitSubject(unit) {
			b, _ := model.Decode[model.BudgetExhausted](ev)
			out = append(out, b)
		}
	}
	for _, typ := range []string{model.TypeBudgetExhausted, model.TypeUnitRunStarted} {
		for _, ev := range s.events(typ) {
			add(ev)
			for _, d := range ev.Derived {
				add(d)
			}
		}
	}
	return out
}

func needRunner(t *testing.T) { t.Helper() }

// TestRunWorkerClaudeOnly pins the shipped claude execution entry: with
// only claude on PATH, or --runner claude, the worker runs claude with the
// CLI's own model, as before models moved to the configuration.
func TestRunWorkerClaudeOnly(t *testing.T) {
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "claude") + ":/usr/bin:/bin"}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.runner.Respond = workerFake(s, true, 0)
	s.expect(0, []string{"run", "u1"}, "Dispatching worker (claude:default) in ")
	if req := s.runner.Requests[0]; req.Cmd != policy.BuiltinWorkerRunners["claude"].Cmd || !hasEnv(req.Env, "TRAIN_MODEL=") {
		t.Fatalf("claude-only request %+v", req)
	}
	s.env = []string{"PATH=" + fakeCLIs(t, "claude", "codex") + ":/usr/bin:/bin"}
	s.runner.Respond = workerFake(s, false, 0)
	s.expect(1, []string{"run", "u1", "--runner", "claude"}, "Dispatching worker (claude:default) in ")
}

// TestRunWorkerModelFromConfig pins that the worker model comes from the
// model configuration's execution entry: changing the file changes the
// model handed to codex, and no configuration is an error naming the key.
func TestRunWorkerModelFromConfig(t *testing.T) {
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		s.r.Commit(req.Dir, map[string]string{filepath.Base(req.Dir) + ".txt": req.Backend.Model + "\n"}, "feat: work")
		return runner.Result{Label: req.Backend.Label(), Report: "done: abc\n", Elapsed: time.Second, Log: req.LogPath}, nil
	}

	// The shipped configuration: GPT-6.3 Astra at medium.
	s.expect(0, []string{"run", "u1"}, "Dispatching worker (codex:gpt-6.3-astra-medium) in ")
	if req := s.runner.Requests[0]; !hasEnv(req.Env, "TRAIN_MODEL=gpt-6.3-astra-medium", "TRAIN_MODEL_BASE=gpt-6.3-astra", "TRAIN_EFFORT=medium") {
		t.Fatalf("shipped execution env %v", req.Env)
	}

	cfg := filepath.Join(s.r.Home, ".config", "gtrain", "models.yaml")
	if err := os.WriteFile(cfg, []byte("execution:\n  - {runner: codex, model: exec-model-under-test, effort: xhigh}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.must("spawn", "u2", "--spec", "x")
	s.expect(0, []string{"run", "u2"}, "Dispatching worker (codex:exec-model-under-test-xhigh) in ")
	if req := s.runner.Requests[len(s.runner.Requests)-1]; !hasEnv(req.Env, "TRAIN_MODEL_BASE=exec-model-under-test", "TRAIN_EFFORT=xhigh") {
		t.Fatalf("configured execution env %v", req.Env)
	}

	// A policy runner takes its execution entry too, by --runner or
	// worker.runner.
	if err := os.WriteFile(cfg, []byte("execution:\n  - {runner: mine, model: custom-model-1}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.policy("budgets:\n  attempts_per_unit: 9\nworker:\n  runner: mine\n  runners:\n    mine:\n      cmd: exec my-agent\n")
	s.must("spawn", "u4", "--spec", "x")
	s.expect(0, []string{"run", "u4"}, "Dispatching worker (mine:custom-model-1) in ")
	if req := s.runner.Requests[len(s.runner.Requests)-1]; req.Cmd != "exec my-agent" || !hasEnv(req.Env, "TRAIN_MODEL=custom-model-1") {
		t.Fatalf("policy runner request %+v", req)
	}
	s.policy("")

	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	s.must("spawn", "u3", "--spec", "x")
	s.expect(1, []string{"run", "u3"}, "no model configured for `execution`", "role \"coder\"")
}

func TestRunRefusals(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1")
	s.expect(1, []string{"run", "nope"}, "unit 'nope' is not registered (use `gtrain spawn` or `gtrain adopt`)")
	s.expect(1, []string{"run"}, "specify <unit> or run inside a registered unit worktree")
	s.expect(1, []string{"run", "u1"}, "unit 'u1' has no --spec and no --prompt; attach a task spec first")
	s.expect(1, []string{"run", "u1", "--prompt-file", "missing.md"}, "prompt file not found: missing.md")
	s.expect(64, []string{"run", "u1", "--prompt", "x", "--runner", "gemini"}, "unknown worker runner 'gemini' (configured: claude, codex;")
	s.expect(64, []string{"run", "u1", "--timeout", "soon"}, "argument --timeout: invalid duration: 'soon'")

	// A run in flight, and a run whose end was never recorded (its
	// supervisor died): the attempt still counts, and adopt keeps the record.
	s.record(model.UnitSubject("u1"), model.UnitRunStarted{Runner: "codex", Model: "gpt-6.1-sol", PID: os.Getpid(), Log: "/tmp/run.log", Attempt: 1})
	s.expect(64, []string{"run", "u1", "--prompt", "go"}, "unit 'u1' already has a worker running (attempt 1, pid ")
	s.record(model.UnitSubject("u1"), model.UnitRunStarted{Runner: "codex", Model: "gpt-6.1-sol", PID: 0, Log: "/tmp/run.log", Attempt: 2})
	s.expect(64, []string{"run", "u1", "--prompt", "go"}, "the worker run 2 on unit 'u1' (pid 0, since ",
		"never recorded its end, so its outcome is unknown and its worker may still be running", "record its end with `gtrain run u1 --reap`")
	s.expect(1, []string{"adopt", "u1"}, "unit 'u1' has worker run 2 recorded without its end")
	if u := s.state().Units["u1"]; u.Attempts != 2 || u.Exhausted[model.BudgetAttempts] == "" || u.Run == nil {
		t.Fatalf("lost attempt not counted: %+v", u)
	}

	// Two runs use the budget, whatever they delivered.
	s.must("spawn", "u3", "--spec", "x")
	for i := 1; i <= 2; i++ {
		s.record(model.UnitSubject("u3"), model.UnitRunStarted{Runner: "codex", Model: "m", Attempt: i})
		s.record(model.UnitSubject("u3"), model.UnitRunFinished{Head: "h1", Commits: 1})
	}
	s.expect(64, []string{"run", "u3"}, "unit 'u3' used its 2 worker attempt(s) (budgets.attempts_per_unit: 2); it waits for a person")
	if n := len(budgetEvents(s, "u3")); n != 1 {
		t.Fatalf("u3 budget.exhausted events: %d", n)
	}

	// A budget lowered after the runs runs out when one more is asked for.
	s.must("spawn", "u4", "--spec", "x")
	s.record(model.UnitSubject("u4"), model.UnitRunStarted{Runner: "codex", Model: "m", Attempt: 1})
	s.record(model.UnitSubject("u4"), model.UnitRunFinished{Head: "h1", Commits: 1})
	s.policy("budgets:\n  attempts_per_unit: 1\n")
	s.expect(64, []string{"run", "u4", "--as", "agent:codex-abcd1234"}, "unit 'u4' used its 1 worker attempt(s) (budgets.attempts_per_unit: 1)")
	s.expect(64, []string{"run", "u4"}, "used its 1 worker attempt(s)")
	if b := budgetEvents(s, "u4"); len(b) != 1 || b[0].Used != 1 || b[0].Owner != "agent:codex-abcd1234" {
		t.Fatalf("u4 budget.exhausted: %+v", b)
	}
	s.policy("")

	// A unit without a worktree.
	s.must("spawn", "u2", "--spec", "x")
	s.r.Git("worktree", "remove", "--force", s.unitDir("u2"))
	s.expect(1, []string{"run", "u2"}, "unit 'u2' has no active worktree")
}

func TestRunWorker(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"TRAIN_WORKER_MODEL=sonnet", "PATH=" + fakeCLIs(t, "claude", "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--scope", "seed")

	s.runner.Respond = workerFake(s, true, 0)
	res := s.expect(0, []string{"run", "u1", "--prompt", "Do the work", "--timeout", "90s"},
		"Dispatching worker (claude:sonnet) in "+s.unitDir("u1")+" for unit 'u1' ...", "Worker finished in ", "done: abc",
		"Verifying the worker's commits: `gtrain check u1` ...")
	if !strings.Contains(res.Stdout+res.Stderr, "No L1 review of ") {
		t.Fatalf("no review line:\n%s", res.Stdout+res.Stderr)
	}
	req := s.runner.Requests[0]
	if req.Timeout != 90*time.Second || req.Dir != s.unitDir("u1") || req.ReadOnly || !req.CmdWritesReport ||
		req.Cmd != policy.BuiltinWorkerRunners["claude"].Cmd || !hasEnv(req.Env, "TRAIN_MODEL=sonnet", "TRAIN_UNIT=u1") ||
		!strings.Contains(req.Prompt, "Do the work") || !strings.Contains(req.Prompt, "不要运行 `gtrain check`") {
		t.Fatalf("request %+v", req)
	}
	if u := s.state().Units["u1"]; u.Spec != "Do the work" || u.Attempts != 1 || u.Run != nil {
		t.Fatalf("unit %+v", u)
	}
	fin := s.events(model.TypeUnitRunFinished)
	if p, _ := model.Decode[model.UnitRunFinished](fin[0]); p.Commits != 1 || p.ExitCode != 0 || fin[0].Content == "" {
		t.Fatalf("run_finished %+v", p)
	}

	// A failing second run uses the budget up.
	s.runner.Respond = workerFake(s, false, 3)
	s.expect(1, []string{"run", "u1"}, "worker exited with code 3 after ",
		"This is the last worker attempt for 'u1' (2 of 2, budgets.attempts_per_unit); after it the unit waits for a person.")
	s.expect(64, []string{"run", "u1"}, "used its 2 worker attempt(s)")
}

func TestRunWorkerWithoutCommits(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.runner.Respond = workerFake(s, false, 0)
	s.expect(1, []string{"run", "u1", "--model", "sol"}, "worker made no commits on unit/u1; inspect ")
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		s.r.WriteFile(req.Dir, "left.txt", "x")
		return runner.Result{}, nil
	}
	s.expect(1, []string{"run", "u1", "--model", "sol"}, "worker left uncommitted changes in "+s.unitDir("u1"))
}

// fakeCLIs puts executables with the given names in a directory.
func fakeCLIs(t *testing.T, names ...string) string {
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(dir+"/"+n, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// hasEnv reports whether env holds every kv.
func hasEnv(env []string, kvs ...string) bool {
	for _, kv := range kvs {
		if !slices.Contains(env, kv) {
			return false
		}
	}
	return true
}

func TestRunWorkerLaunch(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex", "opencode") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.policy("worker:\n  runners:\n    opencode:\n      cmd: opencode run -m \"$TRAIN_MODEL\" > \"$TRAIN_REPORT\"\n      model: zen/big\n" +
		"    nocli:\n      cmd: no-such-cli-xyz go\n")
	s.runner.Respond = workerFake(s, true, 0)

	// A configured runner with its own default model.
	s.expect(0, []string{"run", "u1", "--runner", "opencode"}, "Dispatching worker (opencode:zen/big)")
	req := s.runner.Requests[0]
	if req.Cmd != `opencode run -m "$TRAIN_MODEL" > "$TRAIN_REPORT"` || req.Backend.Runner != "opencode" ||
		!hasEnv(req.Env, "TRAIN_MODEL=zen/big", "TRAIN_UNIT=u1", "TRAIN_WORKTREE="+s.unitDir("u1"), "TRAIN_REPORT="+req.ReportPath) {
		t.Fatalf("opencode request %+v", req)
	}
	if started := s.events(model.TypeUnitRunStarted); len(started) != 1 {
		t.Fatalf("run_started: %d", len(started))
	} else if p, _ := model.Decode[model.UnitRunStarted](started[0]); p.Runner != "opencode" || p.Model != "zen/big" {
		t.Fatalf("run_started %+v", p)
	}

	// A codex model name picks codex and splits off its reasoning level;
	// the model is passed as given, with no alias table.
	s.policy("budgets:\n  attempts_per_unit: 9\n")
	s.expect(0, []string{"run", "u1", "--model", "gpt-6.2-sol-xhigh"}, "Dispatching worker (codex:gpt-6.2-sol-xhigh)")
	if req := s.runner.Requests[1]; req.Cmd != policy.BuiltinWorkerRunners["codex"].Cmd ||
		!hasEnv(req.Env, "TRAIN_MODEL=gpt-6.2-sol-xhigh", "TRAIN_MODEL_BASE=gpt-6.2-sol", "TRAIN_EFFORT=xhigh") {
		t.Fatalf("codex request %+v", req)
	}
	// The unit worktree's git directory lies outside it: the launch names
	// what a sandboxed codex must be able to write to commit there.
	dirs := ""
	for _, kv := range s.runner.Requests[1].Env {
		if v, ok := strings.CutPrefix(kv, "TRAIN_CODEX_ADD_DIRS="); ok {
			dirs = v
		}
	}
	words := strings.Split(dirs, "\n")
	if len(words) != 8 {
		t.Fatalf("TRAIN_CODEX_ADD_DIRS %q", dirs)
	}
	for i, suffix := range []string{"/worktrees/u1", "/objects", "/refs", "/logs"} {
		if words[2*i] != "--add-dir" || !filepath.IsAbs(words[2*i+1]) || !strings.HasSuffix(words[2*i+1], suffix) {
			t.Fatalf("TRAIN_CODEX_ADD_DIRS pair %d (%s): %q", i, suffix, dirs)
		}
	}
	s.expect(0, []string{"run", "u1", "--model", "sol"}, "Dispatching worker (codex:sol)")

	// No model: the model configuration's execution entry.
	s.expect(0, []string{"run", "u1"}, "Dispatching worker (codex:gpt-6.3-astra-medium)")
	if req := s.runner.Requests[3]; !hasEnv(req.Env, "TRAIN_MODEL=gpt-6.3-astra-medium", "TRAIN_EFFORT=medium") {
		t.Fatalf("default request env %v", req.Env)
	}

	// A custom model name reaches the command as given.
	s.expect(0, []string{"run", "u1", "--model", "registry/model-high", "--cmd", "x"}, "Dispatching worker (cmd:registry/model-high)")
	if req := s.runner.Requests[4]; !hasEnv(req.Env, "TRAIN_MODEL=registry/model-high") {
		t.Fatalf("custom model env %v", req.Env)
	}

	// A one-off command replaces the runner.
	s.expect(0, []string{"run", "u1", "--cmd", "my-agent --go"}, "Dispatching worker (cmd:default)")
	if req := s.runner.Requests[5]; req.Cmd != "my-agent --go" || !req.CmdWritesReport {
		t.Fatalf("cmd request %+v", req)
	}

	// A policy command is shell, not looked up on PATH; a built-in one
	// whose CLI is missing starts nothing.
	s.policy("budgets:\n  attempts_per_unit: 9\nworker:\n  runners:\n    claude:\n      cmd: exec my-claude -p\n")
	s.expect(0, []string{"run", "u1", "--runner", "claude"}, "Dispatching worker (claude:default)")
	if req := s.runner.Requests[6]; req.Cmd != "exec my-claude -p" {
		t.Fatalf("overridden claude request %+v", req)
	}
	s.policy("budgets:\n  attempts_per_unit: 9\n")
	path := s.env
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":/usr/bin:/bin"}
	s.expect(1, []string{"run", "u1", "--runner", "claude"}, "`claude` CLI is not on PATH; cannot run worker")
	s.env = path
	if len(s.runner.Requests) != 7 {
		t.Fatalf("requests: %d", len(s.runner.Requests))
	}

	// --json: one JSON document (run's events); the check reports in text on stderr.
	s.runner.Respond = workerFake(s, true, 0)
	res := s.expect(0, []string{"run", "u1", "--json"}, "Verifying the worker's commits")
	if !json.Valid([]byte(res.Stdout)) || !strings.Contains(res.Stderr, "check PASSED") {
		t.Fatalf("run --json stdout is not one JSON document:\n%s", res.Stdout)
	}

	// A run that adds no commit to a unit that has some fails without a check.
	s.runner.Respond = workerFake(s, false, 0)
	res = s.expect(1, []string{"run", "u1"}, "worker made no commits on unit/u1; inspect ")
	if strings.Contains(res.Stdout+res.Stderr, "Verifying the worker") {
		t.Fatalf("checked a run without commits:\n%s", res.Stdout+res.Stderr)
	}
}

func TestRunWorkerCheckFails(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	red := "version: 1\nchecks:\n  unit:\n    - name: red\n      run: echo nope; exit 3\n"
	green := "version: 1\nchecks:\n  unit:\n    - name: red\n      run: echo fine\n"
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		body := red
		if len(s.runner.Requests) > 1 {
			body = green
		}
		s.r.Commit(req.Dir, map[string]string{policy.Path: body}, "feat: work")
		return runner.Result{Report: "done\n"}, nil
	}
	// The failed check goes to a second round, which fixes it.
	res := s.expect(0, []string{"run", "u1"}, "Worker finished in ", "Verifying the worker's commits: `gtrain check u1` ...",
		"The check failed; the next round fixes it.", "== Worker round 2 of 3 ==", "Unit 'u1' check PASSED")
	if !strings.Contains(res.Stdout+res.Stderr, "red") {
		t.Fatalf("check output missing:\n%s", res.Stdout+res.Stderr)
	}
	p := s.runner.Requests[1].Prompt
	if !strings.Contains(p, "上一轮的结果：") || !strings.Contains(p, "没通过 `gtrain check u1`") || !strings.Contains(p, "完整日志：") {
		t.Fatalf("round 2 prompt:\n%s", p)
	}
	fin := s.events(model.TypeUnitRunFinished)
	if f, _ := model.Decode[model.UnitRunFinished](fin[0]); len(fin) != 1 || f.Rounds != 2 || f.Commits != 2 {
		t.Fatalf("run_finished %+v", f)
	}
	if u := s.state().Units["u1"]; u.Attempts != 1 || u.Run != nil {
		t.Fatalf("one run is one attempt: %+v", u)
	}

	// The last round's failed check fails the run.
	s.must("spawn", "u2", "--spec", "x")
	s.runner.Requests = nil
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		s.r.Commit(req.Dir, map[string]string{policy.Path: red, "n.txt": strconv.Itoa(len(s.runner.Requests))}, "feat: work")
		return runner.Result{Report: "done\n"}, nil
	}
	s.expect(1, []string{"run", "u2", "--rounds", "1"}, "Verifying the worker's commits")
	if len(s.runner.Requests) != 1 {
		t.Fatalf("rounds: %d", len(s.runner.Requests))
	}
	s.expect(64, []string{"run", "u2", "--rounds", "0"}, "argument --rounds: must be at least 1")
}

func TestRunRoundTimedOut(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		if len(s.runner.Requests) == 1 {
			s.r.WriteFile(req.Dir, "half.txt", "half")
			return runner.Result{Code: -1, TimedOut: true, Elapsed: time.Second}, nil
		}
		s.r.Commit(req.Dir, map[string]string{"half.txt": "whole"}, "feat: work")
		return runner.Result{Report: "done\n"}, nil
	}
	s.expect(0, []string{"run", "u1", "--timeout", "5m"}, "Worker timed out after 1.0s (worker.timeout 5m0s); the next round picks up where it stopped.",
		"== Worker round 2 of 3 ==", "Unit 'u1' check PASSED")
	p := s.runner.Requests[1].Prompt
	if !strings.Contains(p, "上一轮在 5m0s 后超时被停止") || !strings.Contains(p, "?? half.txt") {
		t.Fatalf("round 2 prompt:\n%s", p)
	}

	// A timed-out last round fails the run and says what it left.
	s.must("spawn", "u2", "--spec", "x")
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		s.r.WriteFile(req.Dir, "half.txt", "half")
		return runner.Result{Code: -1, TimedOut: true, Elapsed: time.Second}, nil
	}
	s.expect(1, []string{"run", "u2", "--rounds", "2"}, "worker timed out after 1.0s (worker.timeout 2h0m0s; it left uncommitted changes in "+s.unitDir("u2"))
	fin := s.events(model.TypeUnitRunFinished)
	if f, _ := model.Decode[model.UnitRunFinished](fin[len(fin)-1]); f.Rounds != 2 || !f.TimedOut || !f.Dirty {
		t.Fatalf("run_finished %+v", f)
	}
}

// checked reports whether a unit check of sha is recorded.
func checked(s *sandbox, sha string) bool {
	data, _ := os.ReadFile(filepath.Join(s.r.StateDir, "events.jsonl"))
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, `"type":"`+model.TypeCheckFinished+`"`) && strings.Contains(line, sha) {
			return true
		}
	}
	return false
}

// l1 records an L1 verdict on the commit sha of the unit worktree dir, as
// a reviewer would: on its tree, with findings for the review rules.
func l1(s *sandbox, unit, dir, sha, verdict string, items ...model.FindingItem) {
	l, err := ledger.Open(s.r.StateDir)
	if err != nil {
		panic(err)
	}
	var findings []model.ReviewFinding
	for _, it := range items {
		findings = append(findings, model.ReviewFinding{P: it.P, Where: it.Where, Title: it.Title})
	}
	ev := model.MustNew(model.UnitSubject(unit), model.ReviewFinished{Level: model.ReviewL1, SHA: sha, Verdict: verdict, Reviewer: "rev",
		ReportPath: "/tmp/l1.md", Findings: findings, Items: items, PID: os.Getpid()})
	ev.Actor, ev.Content = "tester", strings.TrimSpace(s.r.GitIn(dir, "rev-parse", sha+"^{tree}"))
	if _, err := rules.Commit(l, ev, policy.Default()); err != nil {
		panic(err)
	}
}

var nilMap = model.FindingItem{P: "P1", Where: "a.go:3", Title: "nil map write", Trigger: "an empty seed", Repro: "true", Category: "crash", RealPath: true}

func TestRunFirstRoundReviewFeedback(t *testing.T) {
	needRunner(t)
	suggestion := model.FindingItem{P: "P1", Where: "a.go:2", Title: "naming"}
	for _, tc := range []struct {
		name         string
		items        []model.FindingItem
		moveHead     bool
		wantFeedback bool
	}{
		{name: "open blocker", items: []model.FindingItem{nilMap, suggestion}, wantFeedback: true},
		{name: "suggestions only", items: []model.FindingItem{suggestion}},
		{name: "unreviewed tree", items: []model.FindingItem{nilMap}, moveHead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSandbox(t)
			s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
			s.must("start", "1.0")
			s.must("spawn", "u1", "--spec", "x")
			wt := s.unitDir("u1")
			head := s.r.Commit(wt, map[string]string{"a.go": "1"}, "feat: add a")
			l1(s, "u1", wt, head, model.VerdictBlock, tc.items...)
			if tc.moveHead {
				s.r.Commit(wt, map[string]string{"a.go": "2"}, "fix: change a")
			}
			s.runner.Respond = workerFake(s, true, 0)
			s.must("run", "u1")
			prompt := s.runner.Requests[0].Prompt
			if strings.Contains(prompt, nilMap.Title) != tc.wantFeedback ||
				strings.Contains(prompt, "上一轮的结果：") != tc.wantFeedback || strings.Contains(prompt, suggestion.Title) {
				t.Fatalf("unexpected first-round feedback:\n%s", prompt)
			}
			if tc.wantFeedback {
				for _, want := range []string{"P1 a.go:3 — nil map write（触发条件：an empty seed）", "完整报告：/tmp/l1.md", "`gtrain note u1"} {
					if !strings.Contains(prompt, want) {
						t.Errorf("first-round prompt lacks %q:\n%s", want, prompt)
					}
				}
			}
		})
	}
}

func TestRunRoundReview(t *testing.T) {
	needRunner(t)
	lifecycle.SetReviewPoll(10 * time.Millisecond)
	t.Cleanup(func() { lifecycle.SetReviewPoll(10 * time.Second) })
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	// Round 1 is blocked; round 2's review is still running when its check
	// ends and passes later.
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		n := len(s.runner.Requests)
		head := s.r.Commit(req.Dir, map[string]string{"a.go": strconv.Itoa(n)}, "feat: work")
		if n == 1 {
			l1(s, "u1", req.Dir, head, model.VerdictBlock, nilMap)
			return runner.Result{Report: "done\n"}, nil
		}
		s.record(model.UnitSubject("u1"), model.ReviewStarted{Level: model.ReviewL1, SHA: head, PID: os.Getpid(), Log: "/tmp/l1.log"})
		go func() {
			// Pass once the check of head is recorded, so the run waits.
			for !checked(s, head) {
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(100 * time.Millisecond)
			l1(s, "u1", req.Dir, head, model.VerdictPass)
		}()
		return runner.Result{Report: "done\n"}, nil
	}
	s.expect(0, []string{"run", "u1"}, "The L1 review blocks; the next round fixes it.", "== Worker round 2 of 3 ==",
		"Waiting for the L1 review of ", "(log: /tmp/l1.log)", "PASS. Ready to board: `gtrain board u1`")
	p := s.runner.Requests[1].Prompt
	if !strings.Contains(p, "没通过 L1 审查，阻塞项") || !strings.Contains(p, "P1 a.go:3 — nil map write（触发条件：an empty seed）") ||
		!strings.Contains(p, "完整报告：/tmp/l1.md") || !strings.Contains(p, "`gtrain note u1 \"<理由>\"`") {
		t.Fatalf("round 2 prompt:\n%s", p)
	}

	// A BLOCK verdict of suggestions only does not block (the review rules).
	s.must("spawn", "u4", "--spec", "x")
	s.runner.Requests = nil
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		head := s.r.Commit(req.Dir, map[string]string{"b.go": "1"}, "feat: work")
		l1(s, "u4", req.Dir, head, model.VerdictBlock, model.FindingItem{P: "P2", Where: "b.go:1", Title: "naming"})
		return runner.Result{Report: "done\n"}, nil
	}
	s.expect(0, []string{"run", "u4"}, "PASS. Ready to board: `gtrain board u4`")
	if len(s.runner.Requests) != 1 {
		t.Fatalf("rounds: %d", len(s.runner.Requests))
	}

	// Still blocked after the last round; a round without commits stops.
	s.must("spawn", "u2", "--spec", "x")
	s.runner.Requests = nil
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		head := s.r.Commit(req.Dir, map[string]string{"c.go": strconv.Itoa(len(s.runner.Requests))}, "feat: work")
		l1(s, "u2", req.Dir, head, model.VerdictBlock, nilMap)
		return runner.Result{Report: "done\n"}, nil
	}
	s.expect(1, []string{"run", "u2", "--rounds", "2"}, "still blocks after 2 worker round(s) (report: /tmp/l1.md)")
	s.must("spawn", "u3", "--spec", "x")
	s.runner.Requests = nil
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		if len(s.runner.Requests) > 1 {
			return runner.Result{Report: "noted\n"}, nil
		}
		head := s.r.Commit(req.Dir, map[string]string{"d.go": "1"}, "feat: work")
		l1(s, "u3", req.Dir, head, model.VerdictBlock, nilMap)
		return runner.Result{Report: "done\n"}, nil
	}
	s.expect(1, []string{"run", "u3"}, "worker made no new commits in round 2 on unit/u3")
}

// A worker that only moves HEAD back made no commits: nothing is checked.
func TestRunWorkerRollsBack(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.r.Commit(s.unitDir("u1"), map[string]string{"a.txt": "1"}, "feat: one")
	s.r.Commit(s.unitDir("u1"), map[string]string{"a.txt": "2"}, "feat: two")
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		s.r.GitIn(req.Dir, "reset", "--keep", "HEAD^")
		return runner.Result{Report: "done\n"}, nil
	}
	res := s.expect(1, []string{"run", "u1"}, "worker made no commits on unit/u1")
	if strings.Contains(res.Stdout+res.Stderr, "Verifying the worker") {
		t.Fatalf("checked a rollback:\n%s", res.Stdout+res.Stderr)
	}
}

// The check steps of a run are recorded with its worker, so `run --reap`
// sees a step that outlived its supervisor.
func TestRunRecordsCheckGroups(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		req.OnStart(1234567)
		s.r.Commit(req.Dir, map[string]string{policy.Path: "version: 1\nchecks:\n  unit:\n    - name: a\n      run: 'true'\n    - name: b\n      run: 'true'\n"}, "feat: work")
		return runner.Result{Report: "done\n"}, nil
	}
	s.expect(0, []string{"run", "u1"}, "Unit 'u1' check PASSED")
	started, _ := model.Decode[model.UnitRunStarted](s.events(model.TypeUnitRunStarted)[0])
	data, err := os.ReadFile(started.Log + ".pgid")
	if err != nil {
		t.Fatal(err)
	}
	if f := strings.Fields(string(data)); len(f) != 3 || f[0] != "1234567" {
		t.Fatalf("recorded groups %q", data)
	}
}

func TestRunReap(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.expect(1, []string{"run", "u1", "--reap"}, "unit 'u1' has no worker run without a recorded end; nothing to reap")

	s.record(model.UnitSubject("u1"), model.UnitRunStarted{Runner: "codex", PID: os.Getpid(), Log: "/tmp/run.log", Attempt: 1})
	s.expect(64, []string{"run", "u1", "--reap"}, "the worker run 1 on unit 'u1' is still supervised (pid ")
	s.expect(64, []string{"run", "u1", "--reap", "--force"}, "the worker run 1 on unit 'u1' is still supervised (pid ")

	// The supervisor is gone but its worker group lives on.
	log := filepath.Join(t.TempDir(), "run2.log")
	worker := exec.Command("/bin/sleep", "60")
	worker.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Process.Kill(); _ = worker.Wait() })
	if err := os.WriteFile(log+".pgid", []byte("999999\n"+strconv.Itoa(worker.Process.Pid)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.record(model.UnitSubject("u1"), model.UnitRunStarted{Runner: "codex", PID: 0, Log: log, Attempt: 2})
	s.expect(64, []string{"run", "u1", "--reap"}, "a process of run 2 on unit 'u1' (its worker or a check step) outlived its supervisor and is still running (process group "+strconv.Itoa(worker.Process.Pid))
	_ = worker.Process.Kill()
	_ = worker.Wait()
	s.expect(0, []string{"run", "u1", "--reap"}, "Recorded worker run 2 on 'u1' as ended with an unknown outcome (HEAD=", "clean; log "+log+")")

	// Without a process group record (lost, or a run that never started its
	// worker), reaping waits for a person to say no worker is left.
	s.policy("budgets:\n  attempts_per_unit: 9\n")
	lost := filepath.Join(t.TempDir(), "run3.log")
	s.record(model.UnitSubject("u1"), model.UnitRunStarted{Runner: "codex", PID: 0, Log: lost, Attempt: 3})
	s.expect(64, []string{"run", "u1", "--reap"}, "the worker process group of run 3 on unit 'u1' was not recorded ("+lost+".pgid)",
		"`gtrain run u1 --reap --force`")
	s.expect(0, []string{"run", "u1", "--reap", "--force"}, "Recorded worker run 3 on 'u1'")
	u := s.state().Units["u1"]
	if u.Run != nil || u.Attempts != 3 {
		t.Fatalf("unit after reap %+v", u)
	}
	fin := s.events(model.TypeUnitRunFinished)
	if p, _ := model.Decode[model.UnitRunFinished](fin[len(fin)-1]); !p.Reaped || p.ExitCode != -1 || p.Head == "" || p.Log != lost || fin[len(fin)-1].Content != "" {
		t.Fatalf("reaped run_finished %+v content %q", p, fin[len(fin)-1].Content)
	}
	// Reaped, the unit no longer refuses for the lost run; its budget still counts it.
	s.policy("")
	s.expect(64, []string{"run", "u1"}, "used its 3 worker attempt(s)")
}

func TestBrief(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1", "--scope", "seed")
	s.expect(1, []string{"brief", "u1"}, "unit 'u1' has no --spec and no --prompt; attach a task spec first")
	s.must("spawn", "u2", "--scope", "orchard", "--spec", "Retry seed imports")
	// An unread reply stays unread: brief writes nothing.
	s.must("note", "u2", "question", "--as", "agent:codex-aaaa1111")
	s.must("note", "u2", "answer", "--as", "agent:claude-bbbb2222")
	written := func() int {
		return len(s.events(model.TypeNoteSeen)) + len(s.events(model.TypeNoteClosed)) + len(s.events(model.TypeUnitUpdated))
	}
	before := written()
	res := s.expect(0, []string{"brief", "u2", "--prompt", "Mind the lock", "--as", "agent:codex-aaaa1111"}, "你是被派生的", "Retry seed imports",
		"补充说明：\nMind the lock", "`gtrain check u2`", s.unitDir("u2"))
	if strings.Contains(res.Stdout, "Dispatching") || written() != before || len(s.runner.Requests) != 0 {
		t.Fatalf("brief recorded or started something:\n%s", res.Stdout)
	}
	// Without a spec, the prompt is the task.
	s.expect(0, []string{"brief", "u1", "--prompt", "Do it"}, "任务与验收要求：\nDo it\n")
}

// A worker whose process group cannot be recorded is stopped and the run
// fails: `run --reap` could not tell later whether it still runs.
func TestRunWorkerUnrecordedGroup(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	worker := exec.Command("/bin/sleep", "60")
	worker.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Process.Kill(); _ = worker.Wait() })
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		if err := os.Mkdir(req.LogPath+".pgid", 0o755); err != nil { // the record cannot be written
			t.Fatal(err)
		}
		req.OnStart(worker.Process.Pid)
		return runner.Result{}, nil
	}
	s.expect(1, []string{"run", "u1"}, "worker failed after ", "could not record the worker's process group, so it was stopped")
	if err := worker.Wait(); err == nil {
		t.Fatal("the unrecorded worker was not stopped")
	}
	if u := s.state().Units["u1"]; u.Run != nil {
		t.Fatalf("run left open: %+v", u.Run)
	}
}

// A unit whose commits share a file with an earlier open unit stops after
// the first round: no worker round can fix that.
func TestRunStopsOnFilesSharedWithAnEarlierUnit(t *testing.T) {
	needRunner(t)
	s := newSandbox(t)
	s.env = []string{"PATH=" + fakeCLIs(t, "codex") + ":" + os.Getenv("PATH")}
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.r.Commit(s.unitDir("u1"), map[string]string{"a.go": "1"}, "feat: a")
	time.Sleep(1100 * time.Millisecond) // created_at has second precision
	s.must("spawn", "u2", "--spec", "x")
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		s.r.Commit(req.Dir, map[string]string{"a.go": "2"}, "feat: a again")
		return runner.Result{Report: "done\n"}, nil
	}
	s.expect(1, []string{"run", "u2"}, "unit 'u2' changes files that earlier open unit(s) also change: u1 (a.go)")
	if len(s.runner.Requests) != 1 {
		t.Fatalf("rounds: %d, want 1", len(s.runner.Requests))
	}
}
