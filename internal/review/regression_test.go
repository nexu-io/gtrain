package review

import (
	"os/exec"
	"slices"
	"testing"

	"github.com/nexu-io/gtrain/internal/state"
)

// A repro that is prose, or names a tool this machine lacks, is left out of
// the plan with its first word; a command runs, after `!` and VAR=value.
// When the shell cannot be asked, every repro runs.
func TestRegressionsLeaveOutReprosThatCannotRun(t *testing.T) {
	checks := []state.RegressionCheck{
		{Name: "regression: a.go:1", Run: "missing regression test; source-level reproduction described above"},
		{Name: "regression: b.go:2", Run: "! rg -n 'x' b.go"},
		{Name: "regression: c.go:3", Run: "go test ./c -run TestC"},
		{Name: "regression: d.go:4", Run: "`GOFLAGS=-count=1 go test ./d`"},
	}
	known := func(words []string) map[string]bool { return map[string]bool{"go": true} }
	steps, left := splitRegressions(checks, known)
	if len(steps) != 2 || steps[0].Name != "regression: c.go:3" || steps[1].Name != "regression: d.go:4" || steps[0].Origin != OriginRegression || steps[0].DefHash == "" {
		t.Fatalf("steps = %+v", steps)
	}
	if len(left) != 2 || left[0].Word != "missing" || left[1].Word != "rg" || left[1].Run != checks[1].Run {
		t.Fatalf("left = %+v", left)
	}
	steps, left = splitRegressions(checks, func([]string) map[string]bool { return nil })
	if len(steps) != 4 || len(left) != 0 {
		t.Fatalf("shell not asked: steps %d, left %+v", len(steps), left)
	}
}

// The shell knows its builtins and the commands spelled as on disk; prose
// and a capitalised command name (found on a case-insensitive disk) are
// not commands, and a path is left to run.
func TestKnownCommandsAsksTheShell(t *testing.T) {
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Skip("no zsh")
	}
	got := knownCommands([]string{"print", "sh", "SH", "missing", "deploy/ci.sh"})
	want := map[string]bool{"print": true, "sh": true, "SH": false, "missing": false, "deploy/ci.sh": true}
	for w, ok := range want {
		if got[w] != ok {
			t.Errorf("%s: known %v, want %v (all: %v)", w, got[w], ok, got)
		}
	}
}

// A repro gates only once its command has passed under its name on the
// unit; a rewritten repro under the same name starts unproved again, and
// two repros at one place (one name) are each proved by their own pass.
func TestRegressionStepsAreAdvisoryUntilProved(t *testing.T) {
	steps, _ := splitRegressions([]state.RegressionCheck{
		{Name: "regression: a.go:1", Run: "go test ./a"},
		{Name: "regression: b.go:2", Run: "go test ./b"},
		{Name: "regression: c.go:3", Run: "go test ./c -run New"},
		{Name: "regression: b.go:2", Run: "go test ./b -run Other"},
		{Name: "regression: b.go:2", Run: "go test ./b -run Unproved"},
	}, func([]string) map[string]bool { return nil })
	markUnproved(steps, map[string][]string{
		"regression: b.go:2": {"go test ./b", "go test ./b -run Other"},
		"regression: c.go:3": {"go test ./c -run Old"},
	})
	var got []bool
	for _, s := range steps {
		got = append(got, s.Advisory)
	}
	if want := []bool{true, false, true, false, true}; !slices.Equal(got, want) {
		t.Fatalf("advisory = %v, want %v", got, want)
	}
	hash := steps[0].DefHash
	if steps[0].Advisory = false; steps[0].Hash() != hash {
		t.Fatal("advisory changed the step's definition hash")
	}
}
