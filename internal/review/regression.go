package review

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/state"
)

// OriginRegression marks plan steps that re-run a fixed blocker's repro.
const OriginRegression = "regression"

// RegressionSteps are the unit-level check steps for the blockers of unit
// that were fixed with a repro (a blocker with a
// repro case becomes a regression check after the fix). `check` appends
// them to the unit's plan so a recurrence fails the later head, and the
// unit gate requires their receipts. A repro that cannot run here is left
// out (Regressions). A repro gates only once it has passed on the unit:
// until then nothing shows it can tell the fixed code from the broken, so
// its step is advisory (it runs and is reported, and gates nothing).
func RegressionSteps(st *state.State, unit string) []plan.Step {
	steps, _ := Regressions(st, unit)
	return steps
}

// Unrunnable is a fixed blocker's repro that no step re-runs: its first
// word is not a command the check's shell knows.
type Unrunnable struct {
	Name string // "regression: <where>"
	Run  string // the repro as recorded
	Word string // its first word
}

// Regressions splits the unit's regression checks into the steps that run
// and the repros left out. A repro runs only when its first word (after
// `!` and VAR=value) is a builtin, reserved word, function, alias or
// command of the check's shell (zsh -l, as steps run), or a path. Prose a
// reviewer wrote in place of a command ("missing regression test; ...")
// or a tool this machine lacks exits 127 on every later check and says
// nothing about whether the problem came back. When the shell cannot be
// asked, every repro runs, as before.
func Regressions(st *state.State, unit string) ([]plan.Step, []Unrunnable) {
	steps, left := splitRegressions(st.RegressionChecks(unit), knownCommands)
	var proved map[string][]string
	if u := st.Units[unit]; u != nil {
		proved = u.Proved
	}
	markUnproved(steps, proved)
	return steps, left
}

// markUnproved makes advisory every step whose command has not passed under
// its name on the unit (proved: step name → the commands that passed).
func markUnproved(steps []plan.Step, proved map[string][]string) {
	for i := range steps {
		steps[i].Advisory = !slices.Contains(proved[steps[i].Name], steps[i].Run)
	}
}

func splitRegressions(checks []state.RegressionCheck, known func([]string) map[string]bool) ([]plan.Step, []Unrunnable) {
	if len(checks) == 0 {
		return nil, nil
	}
	words := make([]string, len(checks))
	for i, rc := range checks {
		words[i] = firstWord(rc.Run)
	}
	found := known(words)
	var steps []plan.Step
	var left []Unrunnable
	for i, rc := range checks {
		if found != nil && !found[words[i]] {
			left = append(left, Unrunnable{Name: rc.Name, Run: rc.Run, Word: words[i]})
			continue
		}
		s := plan.Step{Name: rc.Name, Run: rc.Run, Level: plan.LevelUnit, Origin: OriginRegression}
		s.DefHash = s.Hash()
		steps = append(steps, s)
	}
	return steps, left
}

var assignRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// firstWord is the command word a shell would run first in run.
func firstWord(run string) string {
	for _, f := range strings.Fields(strings.Trim(run, "` \t")) {
		f = strings.TrimLeft(f, "({")
		if f == "" || f == "!" || assignRe.MatchString(f) {
			continue
		}
		return f
	}
	return ""
}

// lookupScript prints, for each word, the word, zsh's kind for it and the
// command's path.
const lookupScript = `for w; do print -r -- "$w"$'\t'"${$(whence -w -- "$w")##*: }"$'\t'"$(whence -p -- "$w")"; done`

// knownCommands asks the check's shell which words it can run; nil when it
// cannot be asked. A path (a word with a slash) counts as known: it is the
// reviewer's own script and a missing one is a real failure.
func knownCommands(words []string) map[string]bool {
	out := map[string]bool{}
	var ask []string
	for _, w := range words {
		if strings.Contains(w, "/") {
			out[w] = true
		} else if w != "" {
			ask = append(ask, w)
		}
	}
	if len(ask) == 0 {
		return out
	}
	text, err := exec.Command("zsh", append([]string{"-lc", lookupScript, "zsh"}, ask...)...).Output()
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(text), "\n") {
		word, rest, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		kind, path, _ := strings.Cut(rest, "\t")
		switch kind {
		case "builtin", "reserved", "function", "alias":
			out[word] = true
		case "command", "hashed":
			out[word] = namedExactly(path, word)
		}
	}
	return out
}

// namedExactly reports whether path's directory holds an entry spelled
// exactly name: on a case-insensitive disk zsh finds /bin/TEST for "TEST",
// and prose that begins with "Test" must not run /bin/test.
func namedExactly(path, name string) bool {
	if path == "" {
		return false
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() == name {
			return true
		}
	}
	return false
}
