package policy

import (
	"maps"
	"sort"
	"strings"
	"time"
)

// Worker section: `run` defaults.
type Worker struct {
	// Model is the worker model when neither --model nor TRAIN_WORKER_MODEL
	// is set (legacy worker_model); empty: the runner's model, else the
	// model configuration's execution entry (modelcfg).
	// It is passed to the runner verbatim.
	Model string `yaml:"model" json:"model,omitempty"`
	// Runner is the runner `run` uses when --runner is not given; empty:
	// picked from the model name, else from the CLIs on PATH.
	Runner string `yaml:"runner" json:"runner,omitempty"`
	// Runners are the worker launch commands by name. The built-in claude
	// and codex entries can be replaced; any other name adds a runner.
	Runners map[string]WorkerRunner `yaml:"runners" json:"runners,omitempty"`
	// Timeout bounds one worker run; `run --timeout` overrides it.
	Timeout Duration `yaml:"timeout" json:"timeout"`
}

// WorkerRunner is one way to start a worker: a shell command (zsh -lc)
// run in the unit worktree with the task prompt on stdin. Its stdout and
// stderr go to the run log; it writes its final report to $TRAIN_REPORT.
// The environment carries TRAIN_UNIT, TRAIN_WORKTREE, TRAIN_REPORT,
// TRAIN_MODEL (the model as given; empty only for a policy command with no
// model configured), and for
// CLIs that take the reasoning level apart TRAIN_MODEL_BASE and
// TRAIN_EFFORT (TRAIN_MODEL split at a trailing -low/-medium/-high/-xhigh/
// -max/-ultra; effort default high). TRAIN_CODEX_ADD_DIRS holds, one word a
// line, the `--add-dir <dir>` arguments that let a sandboxed codex commit in
// a unit worktree, whose git directory lies outside it (zsh: ${(f)VAR}).
type WorkerRunner struct {
	Cmd string `yaml:"cmd" json:"cmd"`
	// Model is this runner's model when no other is given.
	Model string `yaml:"model" json:"model,omitempty"`
}

// BuiltinWorkerRunners are the runners every repository has.
var BuiltinWorkerRunners = map[string]WorkerRunner{
	"claude": {Cmd: `claude -p ${TRAIN_MODEL:+--model} ${TRAIN_MODEL:+"$TRAIN_MODEL"} --permission-mode bypassPermissions > "$TRAIN_REPORT"`},
	"codex": {Cmd: `codex exec ${TRAIN_MODEL_BASE:+-m} ${TRAIN_MODEL_BASE:+"$TRAIN_MODEL_BASE"} -c model_reasoning_effort=\""$TRAIN_EFFORT"\" ` +
		`-s workspace-write ${(f)TRAIN_CODEX_ADD_DIRS} -C "$TRAIN_WORKTREE" -o "$TRAIN_REPORT" -`},
}

// WorkerRunnerNames lists the configured runners, sorted.
func (w *Worker) WorkerRunnerNames() []string {
	names := make([]string, 0, len(w.Runners))
	for n := range w.Runners {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (w *Worker) setDefaults() {
	if w.Timeout == 0 {
		w.Timeout = Duration(2 * time.Hour)
	}
	merged := maps.Clone(BuiltinWorkerRunners)
	for n, r := range w.Runners {
		if strings.TrimSpace(r.Cmd) == "" {
			// Only a model: keep the built-in command.
			r.Cmd = BuiltinWorkerRunners[n].Cmd
		}
		merged[n] = r
	}
	w.Runners = merged
}

func (w *Worker) validate(pr *problems) {
	if w.Timeout < 0 {
		pr.add("worker.timeout", "negative timeout")
	}
	for _, n := range w.WorkerRunnerNames() {
		if strings.TrimSpace(w.Runners[n].Cmd) == "" {
			pr.add("worker.runners."+n+".cmd", "missing command")
		}
	}
	if w.Runner != "" {
		if _, ok := w.Runners[w.Runner]; !ok {
			pr.add("worker.runner", "unknown runner '%s' (configured: %s)", w.Runner, strings.Join(w.WorkerRunnerNames(), ", "))
		}
	}
}
