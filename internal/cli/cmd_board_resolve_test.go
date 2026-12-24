package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

type boardResolveEnv struct {
	t      *testing.T
	r      *testutil.Repo
	forge  *forge.Fake
	runner *runner.Fake
	now    time.Time
}

func (e *boardResolveEnv) run(args ...string) (int, string, string) {
	e.t.Helper()
	var stdout, stderr bytes.Buffer
	code := Main(Options{
		Prog:   "gtrain",
		Dir:    e.r.Root,
		Env:    e.r.Env("TRAIN_AS=agent:test-resolve1", "TRAIN_AUTO_REVIEW=1"),
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
		Now:    func() time.Time { return e.now },
		Forge:  e.forge,
		Runner: e.runner,
		Sink:   &sink.Fake{},
	}, args)
	return code, stdout.String(), stderr.String()
}

func (e *boardResolveEnv) must(args ...string) string {
	e.t.Helper()
	code, out, errOut := e.run(args...)
	if code != 0 {
		e.t.Fatalf("%v: exit %d\nstdout:\n%s\nstderr:\n%s", args, code, out, errOut)
	}
	return out
}

func (e *boardResolveEnv) state() *state.State {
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

func TestBoardAutoResolveRebasesRechecksReviewsAndBoards(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_resolve: mechanical\n",
		"pkg/app.go":    "package pkg\n\nimport (\n\t\"fmt\"\n)\n\nfunc Run() {\n\tfmt.Println(\"base\")\n}\n\nfunc Helper() {}\n",
	}, "chore: policy and base file")
	r.Git("push", "-q", "origin", "main")
	env := &boardResolveEnv{
		t: t, r: r, forge: forge.NewFake(forge.Forgejo), runner: &runner.Fake{},
		now: time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local),
	}

	env.must("spawn", "u1", "--scope", "pkg", "--spec", "add strings import")
	env.must("spawn", "u2", "--scope", "pkg", "--spec", "add time import")

	wt1 := filepath.Join(r.WorktreeBase(), "u1")
	wt2 := filepath.Join(r.WorktreeBase(), "u2")

	h1 := r.Commit(wt1, map[string]string{
		"pkg/app.go": "package pkg\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Run() {\n\tfmt.Println(\"base\")\n}\n\nfunc Helper() {}\n\nvar _ = strings.ToUpper\n",
	}, "feat(pkg): strings")
	h2 := r.Commit(wt2, map[string]string{
		"pkg/app.go": "package pkg\n\nimport (\n\t\"fmt\"\n\t\"time\"\n)\n\nfunc Run() {\n\tfmt.Println(\"base\")\n}\n\nfunc Helper() {}\n",
	}, "feat(pkg): time")

	env.must("check", "u1", "--no-review")
	env.must("review", "u1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h1, "--summary", "ok")
	env.must("check", "u2", "--no-review", "--allow-overlap")
	env.must("review", "u2", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h2, "--summary", "ok")

	// Board u1 cleanly first.
	env.must("board", "u1")

	// Boarding u2 without --auto-resolve pauses with a cherry-pick conflict.
	code, _, errOut := env.run("board", "u2")
	if code != 2 || !strings.Contains(errOut, "Cherry-pick conflict") {
		t.Fatalf("expected cherry-pick conflict without --auto-resolve, got code=%d stderr=%q", code, errOut)
	}
	env.must("board", "--abort")

	// Boarding u2 WITH --auto-resolve resolves mechanically, re-runs check AND
	// L1 review (which inherits L1 PASS because mechanical import union keeps
	// u2's net patch unchanged), and boards cleanly!
	out := env.must("board", "u2", "--auto-resolve", "--resolve-mode", "mechanical")
	if !strings.Contains(out, "Boarded 'u2'") {
		t.Fatalf("expected u2 boarded, stdout:\n%s", out)
	}
	st := env.state()
	if st.Units["u2"].Status != state.UnitBoarded {
		t.Fatalf("u2 status = %s, want boarded", st.Units["u2"].Status)
	}
	if st.Units["u2"].Check == nil || st.Units["u2"].Check.SHA == h2 {
		t.Fatalf("expected fresh check receipt on rebased HEAD, got %+v (orig %s)", st.Units["u2"].Check, h2)
	}
	tr := st.Trains[st.Units["u2"].BoardedTrain]
	if tr == nil {
		t.Fatalf("missing boarded train")
	}
	merged := r.Git("show", tr.Branch+":pkg/app.go")
	if !strings.Contains(merged, `"strings"`) || !strings.Contains(merged, `"time"`) || strings.Contains(merged, "<<<<<<<") {
		t.Fatalf("merged train file wrong:\n%s", merged)
	}
}

func TestBoardAutoResolveRefusesWhenPostResolveReviewBlocks(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\nschedule:\n  interval: 4h\n  cutoff_action: seal\n  empty_train: retire\n",
		"pkg/calc.go":   "package pkg\n\nfunc Calc() int { return 1 }\n",
	}, "chore: policy")
	r.Git("push", "-q", "origin", "main")
	reviewCalled := false
	fake := &runner.Fake{
		Respond: func(req runner.Request) (runner.Result, error) {
			if strings.Contains(req.Prompt, "resolving a git rebase conflict") {
				// Agent resolves semantic conflict with a genuinely new net patch.
				if err := os.WriteFile(filepath.Join(req.Dir, "pkg/calc.go"), []byte("package pkg\n\nfunc Calc() int { return 30 }\n"), 0o644); err != nil {
					return runner.Result{Code: 1}, err
				}
				r.GitIn(req.Dir, "add", "pkg/calc.go")
				return runner.Result{Code: 0, Report: "merged to 30\n", Log: req.LogPath}, nil
			}
			// L1 review sees the altered net patch and blocks it.
			reviewCalled = true
			return runner.Result{
				Label:  req.Backend.Label(),
				Report: "FINDING: P1 | pkg/calc.go:3 | semantic merge broke invariant | category=purpose | trigger=call Calc | repro=false | real-path=yes | introduced=new\nVERDICT: BLOCK\n",
				Log:    req.LogPath,
			}, nil
		},
	}
	env := &boardResolveEnv{
		t: t, r: r, forge: forge.NewFake(forge.Forgejo), runner: fake,
		now: time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local),
	}

	env.must("spawn", "u1", "--scope", "pkg", "--spec", "return 10")
	env.must("spawn", "u2", "--scope", "pkg", "--spec", "return 20")
	wt1 := filepath.Join(r.WorktreeBase(), "u1")
	wt2 := filepath.Join(r.WorktreeBase(), "u2")
	h1 := r.Commit(wt1, map[string]string{
		"pkg/calc.go": "package pkg\n\nfunc Calc() int { return 10 }\n",
	}, "feat(pkg): return 10")
	h2 := r.Commit(wt2, map[string]string{
		"pkg/calc.go": "package pkg\n\nfunc Calc() int { return 20 }\n",
	}, "feat(pkg): return 20")
	env.must("check", "u1", "--no-review")
	env.must("review", "u1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h1, "--summary", "ok")
	env.must("check", "u2", "--no-review", "--allow-overlap")
	env.must("review", "u2", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h2, "--summary", "ok")
	env.must("board", "u1")

	code, out, _ := env.run("board", "u2", "--auto-resolve", "--resolve-mode", "agent", "--resolve-cmd", "fake-resolver")
	if code == 0 {
		t.Fatalf("expected board --auto-resolve to refuse when post-resolve L1 blocks, got exit 0:\n%s", out)
	}
	if !reviewCalled {
		t.Fatalf("expected fresh L1 review to run after semantic conflict changed net patch")
	}
	if st := env.state(); st.Units["u2"].Status != state.UnitOpen {
		t.Fatalf("u2 status = %s, want open after blocking post-resolve L1", st.Units["u2"].Status)
	}
}

func TestPatrolAutoOpenForReadyAndAutoResolveBeforeCutoff(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\nschedule:\n  interval: 4h\n  cutoff_action: seal\n  empty_train: retire\n  auto_open_for_ready: true\n  auto_resolve: mechanical\n",
		"pkg/app.go":    "package pkg\n\nimport (\n\t\"fmt\"\n)\n\nfunc Run() {\n\tfmt.Println(\"base\")\n}\n\nfunc Helper() {}\n",
	}, "chore: policy")
	r.Git("push", "-q", "origin", "main")
	env := &boardResolveEnv{
		t: t, r: r, forge: forge.NewFake(forge.Forgejo), runner: &runner.Fake{},
		now: time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local),
	}

	env.must("spawn", "u1", "--scope", "pkg", "--spec", "add strings")
	env.must("spawn", "u2", "--scope", "pkg", "--spec", "add time")

	wt1 := filepath.Join(r.WorktreeBase(), "u1")
	wt2 := filepath.Join(r.WorktreeBase(), "u2")
	h1 := r.Commit(wt1, map[string]string{
		"pkg/app.go": "package pkg\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Run() {\n\tfmt.Println(\"base\")\n}\n\nfunc Helper() {}\n\nvar _ = strings.ToUpper\n",
	}, "feat(pkg): strings")
	h2 := r.Commit(wt2, map[string]string{
		"pkg/app.go": "package pkg\n\nimport (\n\t\"fmt\"\n\t\"time\"\n)\n\nfunc Run() {\n\tfmt.Println(\"base\")\n}\n\nfunc Helper() {}\n",
	}, "feat(pkg): time")
	env.must("check", "u1", "--no-review")
	env.must("review", "u1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h1, "--summary", "ok")
	env.must("check", "u2", "--no-review", "--allow-overlap")
	env.must("review", "u2", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h2, "--summary", "ok")

	// Advance past 12:00 cutoff: patrol auto-boards u1 cleanly, then hits conflict
	// on u2, auto-resolves mechanically, re-checks+reviews u2, and boards u2 before sealing!
	env.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := env.must("patrol", "--cutoff")
	if !strings.Contains(out, "auto-boarded u1") || !strings.Contains(out, "auto-boarded u2") {
		t.Fatalf("expected both u1 and u2 auto-boarded, got:\n%s", out)
	}
	st := env.state()
	if st.Units["u1"].Status != state.UnitBoarded || st.Units["u2"].Status != state.UnitBoarded {
		t.Fatalf("unit statuses: u1=%s u2=%s, want both boarded", st.Units["u1"].Status, st.Units["u2"].Status)
	}
}
