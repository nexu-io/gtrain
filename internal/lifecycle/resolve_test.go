package lifecycle_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
)

func TestRebaseAutoResolveMechanicalGoImportsAndTests(t *testing.T) {
	s := newSandbox(t)
	s.r.Commit(s.r.Root, map[string]string{
		"pkg/app.go":      "package pkg\n\nimport (\n\t\"fmt\"\n)\n\nfunc Run() {\n\tfmt.Println(\"ok\")\n}\n\nfunc Helper() {\n\tfmt.Println(\"helper\")\n}\n",
		"pkg/app_test.go": "package pkg\n\nimport \"testing\"\n\nfunc TestBase(t *testing.T) {}\n",
	}, "chore: seed pkg")
	s.r.Git("push", "-q", "origin", "main")
	s.must("start", "1.0")

	s.must("spawn", "u1", "--scope", "pkg", "--spec", "add strings import and test A")
	s.must("spawn", "u2", "--scope", "pkg", "--spec", "add time import and test B")

	wt2 := filepath.Join(s.r.WorktreeBase(), "u2")

	// Advance contract/train with u1's changes (adds "strings" import and TestOne).
	s.must("contract", "--open")
	cwt := filepath.Join(s.r.WorktreeBase(), "_contract-1.0")
	contractSHA := s.r.Commit(cwt, map[string]string{
		"pkg/app.go":      "package pkg\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nfunc Run() {\n\tfmt.Println(\"ok\")\n}\n\nfunc Helper() {\n\tfmt.Println(\"helper\")\n}\n\nvar _ = strings.TrimSpace\n",
		"pkg/app_test.go": "package pkg\n\nimport \"testing\"\n\nfunc TestBase(t *testing.T) {}\n\nfunc TestOne(t *testing.T) {}\n",
	}, "feat(pkg): one")
	s.must("contract", "--seal")

	// u2 adds "time" import in the same import block and appends TestTwo at EOF.
	s.r.Commit(wt2, map[string]string{
		"pkg/app.go":      "package pkg\n\nimport (\n\t\"fmt\"\n\t\"time\"\n)\n\nfunc Run() {\n\tfmt.Println(\"ok\")\n}\n\nfunc Helper() {\n\tfmt.Println(\"helper\")\n}\n",
		"pkg/app_test.go": "package pkg\n\nimport \"testing\"\n\nfunc TestBase(t *testing.T) {}\n\nfunc TestTwo(t *testing.T) {}\n",
	}, "feat(pkg): two")

	res := s.must("rebase", "u2", "--resolve-mode", "mechanical")
	if !strings.Contains(res.Stdout, "Auto-resolved rebase conflicts for unit 'u2' (tier=mechanical") {
		t.Fatalf("unexpected stdout:\n%s", res.Stdout)
	}
	if st := s.state(); st.Units["u2"].ForkPoint != contractSHA {
		t.Fatalf("fork_point = %s, want %s", st.Units["u2"].ForkPoint, contractSHA)
	}
	appBytes, err := os.ReadFile(filepath.Join(wt2, "pkg/app.go"))
	if err != nil {
		t.Fatal(err)
	}
	app := string(appBytes)
	if !strings.Contains(app, `"strings"`) || !strings.Contains(app, `"time"`) || strings.Contains(app, "<<<<<<<") {
		t.Fatalf("merged app.go missing imports or has markers:\n%s", app)
	}
	testBytes, err := os.ReadFile(filepath.Join(wt2, "pkg/app_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	tests := string(testBytes)
	if !strings.Contains(tests, "func TestOne") || !strings.Contains(tests, "func TestTwo") || strings.Contains(tests, "<<<<<<<") {
		t.Fatalf("merged app_test.go missing tests or has markers:\n%s", tests)
	}
}

func TestRebaseAutoResolveGuardrailsSensitiveMaxFilesAndAgent(t *testing.T) {
	s := newSandbox(t)
	s.r.Commit(s.r.Root, map[string]string{
		".train/policy": "version: 1\nsensitive:\n  paths:\n    - \"auth/**\"\n",
		"auth/login.go": "package auth\n\nfunc Mode() string { return \"v1\" }\n",
		"pkg/calc.go":   "package pkg\n\nfunc Calc() int { return 1 }\n",
		"pkg/extra.go":  "package pkg\n\nfunc Extra() int { return 1 }\n",
	}, "chore: seed policy and files")
	s.r.Git("push", "-q", "origin", "main")
	s.must("start", "1.0")

	// Spawn units before contract moves.
	s.must("spawn", "u-sens", "--scope", "auth", "--spec", "change login mode")
	s.must("spawn", "u-sem", "--scope", "pkg", "--spec", "add calc and extra")

	s.must("contract", "--open")
	cwt := filepath.Join(s.r.WorktreeBase(), "_contract-1.0")
	contractSHA := s.r.Commit(cwt, map[string]string{
		"auth/login.go": "package auth\n\nfunc Mode() string { return \"upstream\" }\n",
		"pkg/calc.go":   "package pkg\n\nfunc Calc() int { return 10 }\n",
		"pkg/extra.go":  "package pkg\n\nfunc Extra() int { return 10 }\n",
	}, "feat: upstream changes")
	s.must("contract", "--seal")

	// 1. Sensitive path conflict is refused even in agent mode and cleanly aborted.
	wtSens := filepath.Join(s.r.WorktreeBase(), "u-sens")
	origSensHead := s.r.Commit(wtSens, map[string]string{
		"auth/login.go": "package auth\n\nfunc Mode() string { return \"unit\" }\n",
	}, "feat(auth): unit mode")
	res := s.run("rebase", "u-sens", "--auto-resolve", "--resolve-cmd", "echo should-not-run > \"$TRAIN_REPORT\"")
	if res.Code == 0 || !strings.Contains(res.Stderr, "sensitive path") {
		t.Fatalf("expected sensitive path refusal, got code=%d stderr=%q", res.Code, res.Stderr)
	}
	if got := s.r.GitIn(wtSens, "rev-parse", "HEAD"); got != origSensHead {
		t.Fatalf("worktree HEAD changed after aborted sensitive conflict: %s != %s", got, origSensHead)
	}

	// 2. Two conflicted files exceed --resolve-max-files 1 and abort cleanly.
	wtSem := filepath.Join(s.r.WorktreeBase(), "u-sem")
	origSemHead := s.r.Commit(wtSem, map[string]string{
		"pkg/calc.go":  "package pkg\n\nfunc Calc() int { return 20 }\n",
		"pkg/extra.go": "package pkg\n\nfunc Extra() int { return 20 }\n",
	}, "feat(pkg): unit calc")
	res = s.run("rebase", "u-sem", "--auto-resolve", "--resolve-max-files", "1", "--resolve-cmd", "true")
	if res.Code == 0 || !strings.Contains(res.Stderr, "exceed max_files limit") {
		t.Fatalf("expected max_files refusal, got code=%d stderr=%q", res.Code, res.Stderr)
	}
	if got := s.r.GitIn(wtSem, "rev-parse", "HEAD"); got != origSemHead {
		t.Fatalf("worktree HEAD changed after max_files abort")
	}

	// 3. Mechanical mode refuses semantic conflict cleanly.
	res = s.run("rebase", "u-sem", "--resolve-mode", "mechanical")
	if res.Code == 0 || !strings.Contains(res.Stderr, "mechanical auto-resolve could not resolve") {
		t.Fatalf("expected mechanical refusal, got code=%d stderr=%q", res.Code, res.Stderr)
	}

	// 4. Agent that leaves conflict markers behind is rejected and aborted.
	res = s.run("rebase", "u-sem", "--auto-resolve", "--resolve-cmd", `echo "forgot markers" > "$TRAIN_REPORT"`)
	if res.Code == 0 || !strings.Contains(res.Stderr, "conflict markers remain") {
		t.Fatalf("expected leftover-marker rejection, got code=%d stderr=%q", res.Code, res.Stderr)
	}

	// 5. Agent that cleanly resolves both files succeeds, receives full context
	// in its prompt, and updates fork_point.
	var gotPrompt string
	s.runner.Respond = func(req runner.Request) (runner.Result, error) {
		gotPrompt = req.Prompt
		if err := os.WriteFile(filepath.Join(req.Dir, "pkg/calc.go"), []byte("package pkg\n\nfunc Calc() int { return 30 }\n"), 0o644); err != nil {
			return runner.Result{Code: 1}, err
		}
		if err := os.WriteFile(filepath.Join(req.Dir, "pkg/extra.go"), []byte("package pkg\n\nfunc Extra() int { return 30 }\n"), 0o644); err != nil {
			return runner.Result{Code: 1}, err
		}
		s.r.GitIn(req.Dir, "add", "pkg/calc.go", "pkg/extra.go")
		_ = os.WriteFile(req.ReportPath, []byte("merged both sides\n"), 0o644)
		return runner.Result{Code: 0}, nil
	}
	res = s.must("rebase", "u-sem", "--auto-resolve", "--resolve-cmd", "fake-resolver")
	if !strings.Contains(res.Stdout, "Auto-resolved rebase conflicts for unit 'u-sem' (tier=agent") {
		t.Fatalf("expected agent resolution output, got:\n%s", res.Stdout)
	}
	if !strings.Contains(gotPrompt, "add calc and extra") || !strings.Contains(gotPrompt, "pkg/calc.go") || !strings.Contains(gotPrompt, "Preserve the intent") {
		t.Fatalf("agent prompt missing expected context:\n%s", gotPrompt)
	}
	if st := s.state(); st.Units["u-sem"].ForkPoint != contractSHA {
		t.Fatalf("u-sem fork_point = %s, want %s", st.Units["u-sem"].ForkPoint, contractSHA)
	}
	calcBytes, _ := os.ReadFile(filepath.Join(wtSem, "pkg/calc.go"))
	if !strings.Contains(string(calcBytes), "return 30") {
		t.Fatalf("unexpected resolved calc.go:\n%s", calcBytes)
	}
}
