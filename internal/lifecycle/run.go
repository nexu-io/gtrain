package lifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/modelcfg"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/state"
)

// RunOptions are the flags of `run`.
type RunOptions struct {
	Unit       string
	Model      string
	Runner     string // "" or auto: worker.runner, else picked from the model / PATH
	Cmd        string // one-off launch command; replaces the runner's
	Prompt     string
	PromptFile string
	Timeout    time.Duration // 0: the policy's worker.timeout
	// Reap records the end of a run whose supervisor died without
	// recording it, instead of starting a worker; Force reaps even when the
	// worker's process group was not recorded.
	Reap, Force bool
	// Check runs the unit check of head after a worker round that
	// committed and left the tree clean, failing when the unit is no longer
	// at head; onStart gets each check step's process group. nil skips it,
	// and the run is one round whose worker checks its own commits.
	Check func(unit, head string, onStart func(pgid int)) error
	// Rounds bounds the worker rounds of a checked run; 0: DefaultRounds.
	Rounds int
}

// BriefOptions are the flags of `brief`.
type BriefOptions struct {
	Unit       string
	Prompt     string
	PromptFile string
}

// Brief prints the worker prompt of a unit, so any agent can be given the
// task `run` would give its worker. It records nothing.
func Brief(e *Env, o BriefOptions) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	u, err := e.unit(st, o.Unit)
	if err != nil {
		return err
	}
	wt := u.Worktree
	if wt == "" || !exists(wt) {
		return fail("unit '%s' has no active worktree", u.Name)
	}
	spec, extra, err := e.workerTask(u, o.Prompt, o.PromptFile)
	if err != nil {
		return err
	}
	if spec == "" {
		spec = extra
	}
	e.printf("%s", e.workerPrompt(u, wt, spec, extra, true, ""))
	return nil
}

// workerTask is the unit spec and the extra prompt of --prompt or
// --prompt-file; one of them must be set.
func (e *Env) workerTask(u *state.Unit, prompt, promptFile string) (spec, extra string, err error) {
	extra = strings.TrimSpace(prompt)
	if promptFile != "" {
		data, err := os.ReadFile(e.expand(promptFile))
		if err != nil {
			return "", "", fail("prompt file not found: %s", promptFile)
		}
		extra = strings.TrimSpace(string(data))
	}
	spec = strings.TrimSpace(u.Spec)
	if spec == "" && extra == "" {
		return "", "", fail("unit '%s' has no --spec and no --prompt; attach a task spec first", u.Name)
	}
	return spec, extra, nil
}

// workerLaunch is the resolved launch of one worker run.
type workerLaunch struct {
	Runner string // runner name, or "cmd" for --cmd
	Model  string // verbatim; "" is the CLI's default
	Cmd    string
}

func (l workerLaunch) label() string {
	m := l.Model
	if m == "" {
		m = "default"
	}
	return l.Runner + ":" + m
}

// pickWorker resolves the runner, model and command of a run: --cmd, else
// --runner, worker.runner, the runner of the model's family (the model
// configuration's families; codex when none matches or the family's
// runner is not a worker runner), or the model configuration's execution
// entry. The model is --model, TRAIN_WORKER_MODEL, worker.model,
// worker.runners.<name>.model, else the execution entry of that runner,
// passed through as given. A built-in runner with no model anywhere is an
// error naming the execution key; a policy runner may go without one.
func (e *Env) pickWorker(pol *policy.Policy, o RunOptions, has func(string) bool) (workerLaunch, error) {
	modelName := strings.TrimSpace(o.Model)
	if modelName == "" {
		v, _ := proc.Getenv(e.ProcEnv, "TRAIN_WORKER_MODEL")
		modelName = strings.TrimSpace(v)
	}
	if modelName == "" {
		modelName = pol.Worker.Model
	}
	if cmd := strings.TrimSpace(o.Cmd); cmd != "" {
		return workerLaunch{Runner: runner.Cmd, Model: modelName, Cmd: cmd}, nil
	}
	mc, err := e.models()
	if err != nil {
		return workerLaunch{}, fail("%v", err)
	}
	usable := func(name string) bool {
		if _, ok := pol.Worker.Runners[name]; !ok {
			return false
		}
		_, builtin := policy.BuiltinWorkerRunners[name]
		return !builtin || has(name)
	}
	name := strings.TrimSpace(o.Runner)
	if name == runner.Auto {
		name = ""
	}
	if name == "" {
		name = pol.Worker.Runner
	}
	if name == "" && modelName != "" {
		name = runner.Codex
		if b, err := runner.Resolve(mc, modelName, ""); err == nil {
			if _, ok := pol.Worker.Runners[b.Runner]; ok {
				name = b.Runner
			}
		}
	}
	if name == "" {
		b, err := runner.Pick(mc, modelcfg.KeyExecution, "", usable)
		if err != nil {
			return workerLaunch{}, fail("%v; pass --runner or --cmd", err)
		}
		name, modelName = b.Runner, b.Model
	}
	r, ok := pol.Worker.Runners[name]
	if !ok {
		return workerLaunch{}, refuse("unknown worker runner '%s' (configured: %s; add one under worker.runners in %s)",
			name, strings.Join(pol.Worker.WorkerRunnerNames(), ", "), policy.Path)
	}
	if modelName == "" {
		modelName = r.Model
	}
	// A built-in command names its CLI first; a policy command may be any
	// shell (exec, env, a function), so it is not looked up.
	b, ok := policy.BuiltinWorkerRunners[name]
	builtin := ok && b.Cmd == r.Cmd
	if builtin && !has(name) {
		return workerLaunch{Runner: name, Model: modelName, Cmd: r.Cmd}, fail("`%s` CLI is not on PATH; cannot run worker", name)
	}
	if modelName == "" {
		// A built-in command needs a configured choice (a model, or
		// cli_default); a policy command may go without one.
		m, ok, err := executionModel(mc, name)
		if err != nil && (builtin || !modelcfg.IsMissing(err)) {
			return workerLaunch{}, fail("no model for worker runner '%s': %v", name, err)
		}
		if !ok && builtin {
			return workerLaunch{}, fail("no model for worker runner '%s': `%s` (%s) has no %s entry; add one (a model, or cli_default: true)",
				name, modelcfg.KeyExecution, mc.Path, name)
		}
		modelName = m
	}
	return workerLaunch{Runner: name, Model: modelName, Cmd: r.Cmd}, nil
}

// executionModel is the model of the first execution entry on runner
// name (any worker runner, built-in or the policy's); ok is false when
// there is none. A cli_default entry is ok with no model.
func executionModel(mc *modelcfg.Config, name string) (model string, ok bool, err error) {
	cands, err := mc.Candidates(modelcfg.KeyExecution)
	if err != nil {
		return "", false, err
	}
	for _, ch := range cands {
		if strings.EqualFold(strings.TrimSpace(ch.Runner), name) {
			return runner.FromChoice(ch).Model, true, nil
		}
	}
	return "", false, nil
}

// workerEnv is the environment of a launch command.
func (e *Env) workerEnv(l workerLaunch, u *state.Unit, wt, report string) []string {
	env := e.ProcEnv
	if env == nil {
		env = os.Environ()
	}
	base, effort := l.Model, "high"
	if base != "" {
		base, effort = runner.SplitEffort(base)
	}
	return append(append([]string(nil), env...),
		"TRAIN_UNIT="+u.Name, "TRAIN_WORKTREE="+wt, "TRAIN_REPORT="+report,
		"TRAIN_MODEL="+l.Model, "TRAIN_MODEL_BASE="+base, "TRAIN_EFFORT="+effort,
		"TRAIN_CODEX_ADD_DIRS="+strings.Join(e.codexAddDirs(wt), "\n"))
}

// codexAddDirs are the `--add-dir <dir>` words a sandboxed codex needs to
// commit in the worktree wt. `-s workspace-write` lets it write wt only,
// and a worktree's index, HEAD and the objects and refs of its commits are
// in the repository's git directory. Named are the worktree's own git
// directory and the common one's objects, refs and logs: codex keeps a
// directory called .git read-only even when it is added, its parts it does
// not. A checkout that holds its own .git gets none.
func (e *Env) codexAddDirs(wt string) []string {
	g := e.detachedGit(wt)
	own, err := g.Out("rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return nil
	}
	common, err := g.Out("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || own == common {
		return nil
	}
	var words []string
	for _, d := range []string{own, filepath.Join(common, "objects"), filepath.Join(common, "refs"), filepath.Join(common, "logs")} {
		if exists(d) {
			words = append(words, "--add-dir", d)
		}
	}
	return words
}

// Run: run a worker in the unit worktree
// until its commits pass the unit check and the L1 review. Each run is recorded (unit.run_started / unit.run_finished), each
// worker round has a timeout, a unit runs at most one `run` at a time, a
// run that never recorded its end freezes `run` for the unit until `run
// --reap` records it, and after budgets.attempts_per_unit runs the unit
// waits for a person.
//
// With a check, one run is up to o.Rounds worker rounds: the worker only
// implements and commits; the run then checks the commits and waits for
// their L1 review, and a timed-out or unfinished round, a failed check or
// a blocking review starts the next round with that result in its prompt.
// The worker timeout bounds one round, not the check or the review.
func Run(e *Env, o RunOptions) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	u, err := e.unit(st, o.Unit)
	if err != nil {
		return err
	}
	if err := e.RequireGo(model.UnitSubject(u.Name), u.Owner); err != nil {
		return err
	}
	if o.Reap {
		return e.reap(u, o.Force)
	}
	wt := u.Worktree
	if wt == "" || !exists(wt) {
		return fail("unit '%s' has no active worktree", u.Name)
	}
	pol, err := e.Policy()
	if err != nil {
		return err
	}
	if err := e.exhaustAttempts(u, pol.Budgets.AttemptsPerUnit); err != nil {
		return err
	}
	if err := e.runnable(u, pol.Budgets.AttemptsPerUnit); err != nil {
		return err
	}

	spec, extra, err := e.workerTask(u, o.Prompt, o.PromptFile)
	if err != nil {
		return err
	}
	has := func(cli string) bool { _, err := proc.LookPath(cli, e.ProcEnv); return err == nil }
	launch, err := e.pickWorker(pol, o, has)
	if err != nil {
		return err
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = pol.Worker.Timeout.D()
	}
	rounds := o.Rounds
	if rounds <= 0 {
		rounds = DefaultRounds
	}
	if o.Check == nil {
		rounds = 1
	}

	if extra != "" && spec == "" {
		ev, err := unitEvent(u.Name, model.UnitUpdated{Reason: "spec", Spec: &extra})
		if err != nil {
			return err
		}
		if _, err := e.Commit(ev); err != nil {
			return err
		}
		spec = extra
	}

	logPath, err := e.logPath("run-"+u.Name, ".log")
	if err != nil {
		return err
	}
	outPath, err := e.logPath("worker-"+u.Name, ".md")
	if err != nil {
		return err
	}
	startHead, err := e.resolveSHA(wt, "HEAD")
	if err != nil {
		return err
	}

	attempt := 0
	started, err := e.Update(func(st *state.State) (*model.Event, error) {
		cur := st.Units[u.Name]
		if cur == nil {
			return nil, fail("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", u.Name, e.Prog, e.Prog)
		}
		if err := e.sameRegistration(u, cur); err != nil {
			return nil, err
		}
		if err := e.runnable(cur, pol.Budgets.AttemptsPerUnit); err != nil {
			return nil, err
		}
		attempt = cur.Attempts + 1
		ev, err := unitEvent(u.Name, model.UnitRunStarted{
			Runner: launch.Runner, Model: launch.Model, PID: os.Getpid(),
			Log: logPath, Output: outPath, Timeout: timeout.Seconds(), Attempt: attempt,
		})
		return &ev, err
	})
	if err != nil {
		return err
	}

	e.printf("Dispatching worker (%s) in %s for unit '%s' ...\n", launch.label(), wt, u.Name)
	for _, d := range started.Events[0].Derived {
		if d.Type == model.TypeBudgetExhausted {
			e.printf("This is the last worker attempt for '%s' (%d of %d, budgets.attempts_per_unit); after it the unit waits for a person.\n",
				u.Name, attempt, pol.Budgets.AttemptsPerUnit)
		}
	}

	rs := &runState{e: e, o: o, u: u, wt: wt, launch: launch, spec: spec, extra: extra,
		logPath: logPath, outPath: outPath, timeout: timeout, rounds: rounds, g: e.detachedGit(wt)}
	runErr := rs.loop(started.State)

	// The bookkeeping runs even when the invocation was canceled: an open
	// run_started would freeze the unit.
	head, _ := rs.g.RevParse("HEAD")
	dirty, _ := rs.g.Dirty()
	commits := 0
	if head != "" && head != startHead {
		commits, _ = rs.g.RevListCount(startHead + ".." + head)
	}
	fin := model.UnitRunFinished{
		ExitCode: rs.code, Elapsed: rs.elapsed.Seconds(), TimedOut: rs.timedOut,
		Head: head, Commits: commits, Dirty: dirty, Log: logPath, Rounds: rs.round,
	}
	ev, err := unitEvent(u.Name, fin)
	if err != nil {
		return err
	}
	if commits > 0 {
		ev.Content, _ = rs.g.Tree(head)
	}
	if _, err := e.Commit(ev); err != nil {
		return err
	}
	return runErr
}

// DefaultRounds is how many worker rounds a checked `run` takes at most.
const DefaultRounds = 3

// reviewPoll is how often a run looks for its L1 verdict.
var reviewPoll = 10 * time.Second

// runState is one `run` across its worker rounds.
type runState struct {
	e                *Env
	o                RunOptions
	u                *state.Unit
	wt, spec, extra  string
	logPath, outPath string
	timeout          time.Duration
	rounds           int
	launch           workerLaunch
	g                *gitx.Git
	round, code      int // the last round and its worker's exit code
	timedOut         bool
	elapsed          time.Duration // worker time over all rounds

	groupsMu sync.Mutex
	groupErr error // a process group of this round could not be recorded
}

// loop runs the worker rounds and returns the run's outcome.
func (r *runState) loop(started *state.State) error {
	e, u := r.e, r.u
	feedback := ""
	for r.round = 1; ; r.round++ {
		if r.rounds > 1 && r.round > 1 {
			e.printf("\n== Worker round %d of %d ==\n", r.round, r.rounds)
		}
		roundStart, err := r.g.RevParse("HEAD")
		if err != nil {
			return fail("cannot read HEAD of %s: %v", r.wt, err)
		}
		if r.round == 1 {
			content, err := r.g.Tree(roundStart)
			if err != nil {
				return fail("cannot read the tree of %s: %v", shortSHA(roundStart), err)
			}
			if l1 := decidedL1(started, u.Name, content, e.scouting()); len(l1.blockers) > 0 {
				feedback = r.reviewFeedback(roundStart, l1)
			}
		}
		res, err := r.worker(e.workerPrompt(u, r.wt, r.spec, r.extra, r.o.Check == nil, feedback))
		secs := res.Elapsed.Seconds()
		head, _ := r.g.RevParse("HEAD")
		status, _ := r.g.StatusPorcelain()
		status = strings.TrimRight(status, "\n")
		last := r.round >= r.rounds
		switch {
		case err != nil:
			return fail("worker failed after %.1fs: %v (full log: %s)", secs, err, r.logPath)
		case res.TimedOut:
			if last || e.Context.Err() != nil {
				left := ""
				if status != "" {
					left = fmt.Sprintf("; it left uncommitted changes in %s", r.wt)
				}
				return fail("worker timed out after %.1fs (worker.timeout %s%s; full log: %s)", secs, r.timeout, left, r.logPath)
			}
			e.printf("Worker timed out after %.1fs (worker.timeout %s); the next round picks up where it stopped.\n", secs, r.timeout)
			feedback = r.timedOutFeedback(status)
			continue
		case res.Code != 0:
			return fail("worker exited with code %d after %.1fs (full log: %s)", res.Code, secs, r.logPath)
		}
		e.printf("Worker finished in %.1fs (HEAD=%s, log=%s)\n", secs, shortSHA(head), r.logPath)
		e.println(lastRunes(r.summary(), 1200))
		if status != "" {
			if last {
				return fail("worker left uncommitted changes in %s; inspect %s", r.wt, r.logPath)
			}
			e.printf("Worker left uncommitted changes; the next round finishes them.\n")
			feedback = fmt.Sprintf("上一轮结束时工作区还有未提交的改动：\n%s\n检查这些改动：需要的做完并提交，不需要的丢弃。", indent(status))
			continue
		}
		commits := 0
		if head != "" && head != roundStart {
			n, err := r.g.RevListCount(roundStart + ".." + head)
			if err != nil {
				return fail("cannot count the worker's commits on %s: %v", u.Branch, err)
			}
			commits = n
		}
		if commits == 0 {
			if r.round == 1 {
				return fail("worker made no commits on %s; inspect %s", u.Branch, r.logPath)
			}
			return fail("worker made no new commits in round %d on %s; inspect %s and the unit's notes (`%s status %s`)",
				r.round, u.Branch, r.logPath, e.Prog, u.Name)
		}
		if r.o.Check == nil {
			return nil
		}
		// The check runs on the unit's current HEAD: it verifies this round
		// only while that is still the head the worker left.
		if now, _ := r.g.RevParse("HEAD"); now != head {
			return fail("unit '%s' moved from %s to %s after the worker finished; check it with `%s check %s`",
				u.Name, shortSHA(head), shortSHA(now), e.Prog, u.Name)
		}
		e.printf("\nVerifying the worker's commits: `%s check %s` ...\n", e.Prog, u.Name)
		err = r.o.Check(u.Name, head, r.onStart)
		if r.groupErr != nil {
			return fail("could not record a check step's process group, so it was stopped: %v", r.groupErr)
		}
		if err != nil {
			// A *Failure is a refusal a worker cannot fix (e.g. the unit
			// shares files with an earlier one): stop instead of retrying.
			if f := (*Failure)(nil); last || e.Context.Err() != nil || errors.As(err, &f) {
				return err
			}
			e.printf("The check failed; the next round fixes it.\n")
			feedback = r.checkFeedback(head, err)
			continue
		}
		l1, err := r.awaitReview(head)
		switch {
		case err != nil:
			return err
		case l1.entry == nil && l1.ran:
			return fail("the L1 review of %s ended without a verdict; run it again with `%s review %s`", shortSHA(head), e.Prog, u.Name)
		case l1.entry == nil:
			e.printf("No L1 review of %s is running; board once it has one.\n", shortSHA(head))
			return nil
		case len(l1.blockers) == 0:
			e.printf("L1 review of %s: PASS. Ready to board: `%s board %s`\n", shortSHA(head), e.Prog, u.Name)
			return nil
		case last:
			return fail("the L1 review of %s still blocks after %d worker round(s) (report: %s); fix it in %s or run again",
				shortSHA(head), r.round, l1.entry.ReportPath, r.wt)
		}
		e.printf("The L1 review blocks; the next round fixes it.\n")
		feedback = r.reviewFeedback(head, l1)
	}
}

// worker runs one worker round.
func (r *runState) worker(prompt string) (runner.Result, error) {
	e := r.e
	t0 := time.Now()
	// The record holds this round's groups only: a group of an earlier
	// round must not stand for this round's worker.
	if err := os.Remove(workerPgidFile(r.logPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return runner.Result{Code: -1}, fmt.Errorf("could not reset the process group record %s: %w", workerPgidFile(r.logPath), err)
	}
	r.groupErr = nil
	res, err := e.Runner.Run(e.Context, runner.Request{
		Backend: runner.Backend{Runner: r.launch.Runner, Model: r.launch.Model},
		Cmd:     r.launch.Cmd, CmdWritesReport: true,
		Dir: r.wt, Prompt: prompt, ReportPath: r.outPath, LogPath: r.logPath, Timeout: r.timeout,
		Env:     e.workerEnv(r.launch, r.u, r.wt, r.outPath),
		OnStart: r.onStart,
	})
	if r.groupErr != nil && err == nil {
		err = fmt.Errorf("could not record the worker's process group, so it was stopped: %w", r.groupErr)
	}
	if res.Elapsed <= 0 {
		res.Elapsed = time.Since(t0)
	}
	if err != nil && res.Code == 0 {
		res.Code = -1
	}
	r.code, r.timedOut = res.Code, res.TimedOut
	r.elapsed += res.Elapsed
	return res, err
}

// onStart records a process group the run started in the worktree (its
// worker, then its check steps). `run --reap` reads the record to tell
// whether one outlived this process; a group that cannot be recorded is
// stopped.
func (r *runState) onStart(pgid int) {
	r.groupsMu.Lock()
	defer r.groupsMu.Unlock()
	f, err := os.OpenFile(workerPgidFile(r.logPath), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		_, err = fmt.Fprintf(f, "%d\n", pgid)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		if r.groupErr == nil {
			r.groupErr = err
		}
	}
}

// summary is the worker's report, else the tail of the run log.
func (r *runState) summary() string {
	for _, p := range []string{r.outPath, r.logPath} {
		if data, err := os.ReadFile(p); err == nil {
			if s := strings.TrimSpace(string(data)); s != "" {
				return s
			}
		}
	}
	return "(no worker output)"
}

func (r *runState) timedOutFeedback(status string) string {
	left := "工作区是干净的。"
	if status != "" {
		left = "工作区里上一轮没提交的改动：\n" + indent(status)
	}
	return fmt.Sprintf("上一轮在 %s 后超时被停止，可能停在一半。%s\n先看这些改动和已有提交（`git log %s..HEAD`），再接着把任务做完并提交。",
		r.timeout, left, shortSHA(r.u.ForkPoint))
}

func (r *runState) checkFeedback(head string, err error) string {
	log := ""
	if st, serr := r.e.State(); serr == nil {
		if cur := st.Units[r.u.Name]; cur != nil && cur.Check != nil && cur.Check.SHA == head && cur.Check.LogPath != "" {
			log = "\n完整日志：" + cur.Check.LogPath
		}
	}
	return fmt.Sprintf("上一轮的提交 %s 没通过 `%s check %s`（%v）。%s\n先读日志找到原因，修好后提交。",
		shortSHA(head), r.e.Prog, r.u.Name, err, log)
}

func (r *runState) reviewFeedback(head string, l1 l1Result) string {
	var lines []string
	for _, f := range l1.blockers {
		line := fmt.Sprintf("  - %s %s — %s", f.P, f.Where, f.Title)
		if f.Trigger != "" {
			line += "（触发条件：" + f.Trigger + "）"
		}
		lines = append(lines, line)
	}
	return fmt.Sprintf("上一轮的提交 %s 没通过 L1 审查，阻塞项：\n%s\n完整报告：%s\n"+
		"逐条修复并提交。认为某条不成立的，不要为它改代码，用 `%s note %s \"<理由>\"` 写明理由。",
		shortSHA(head), strings.Join(lines, "\n"), l1.entry.ReportPath, r.e.Prog, r.u.Name)
}

// l1Result is the L1 outcome of a round's head.
type l1Result struct {
	entry    *state.ReviewEntry // the decided review of head's tree; nil: none
	blockers []*state.Finding   // open blockers under the review rules
	ran      bool               // a review of head was running
}

func decidedL1(st *state.State, unit, content string, scouting func(string) bool) l1Result {
	res := l1Result{entry: st.DecidedReview(unit, content, scouting)}
	if res.entry != nil && st.L1Status(unit, content, scouting) != model.PASS {
		res.blockers = st.OpenBlockers(unit)
	}
	return res
}

// awaitReview waits for the decided L1 review of head's tree and reads its
// outcome under the review rules (a BLOCK verdict of suggestions only does
// not block). entry is nil when no review of head is running.
func (r *runState) awaitReview(head string) (l1Result, error) {
	e := r.e
	var res l1Result
	content, err := r.g.Tree(head)
	if err != nil {
		return res, fail("cannot read the tree of %s: %v", shortSHA(head), err)
	}
	for {
		st, err := e.State()
		if err != nil {
			return res, err
		}
		cur := st.Units[r.u.Name]
		if cur == nil {
			return res, fail("unit '%s' is no longer registered", r.u.Name)
		}
		if decided := decidedL1(st, r.u.Name, content, e.scouting()); decided.entry != nil {
			decided.ran = res.ran
			return decided, nil
		}
		if !review.InFlight(cur.ReviewRunning, head, e.now()) {
			return res, nil
		}
		if !res.ran {
			e.printf("Waiting for the L1 review of %s (log: %s) ...\n", shortSHA(head), cur.ReviewRunning.Log)
			res.ran = true
		}
		select {
		case <-e.Context.Done():
			return res, e.Context.Err()
		case <-time.After(reviewPoll):
		}
	}
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(s, "\n", "\n  ")
}

// workerPgidFile holds the process groups a run started in the unit
// worktree in its current round (the worker, then the check steps), one
// per line, next to its log.
func workerPgidFile(logPath string) string { return logPath + ".pgid" }

// workerGroup reads the process groups recorded for a run and reports one
// that still has a member; known is false when no usable record exists
// (the run died before its worker started, a run of an older version, or
// a lost file), so nothing tells whether a worker lives.
func workerGroup(logPath string) (pgid int, known, alive bool) {
	data, err := os.ReadFile(workerPgidFile(logPath))
	if err != nil {
		return 0, false, false
	}
	for _, f := range strings.Fields(string(data)) {
		n, err := strconv.Atoi(f)
		if err != nil || n <= 1 {
			continue
		}
		if pgid == 0 {
			pgid = n
		}
		known = true
		if err := syscall.Kill(-n, 0); err == nil || errors.Is(err, syscall.EPERM) {
			return n, true, true
		}
	}
	return pgid, known, false
}

// reap records the end of a worker run whose supervising `run` died
// without recording it (killed, machine restart), so the unit can take
// another attempt. The outcome is unknown: exit code -1, reaped.
func (e *Env) reap(u *state.Unit, force bool) error {
	r := u.Run
	if r == nil {
		return fail("unit '%s' has no worker run without a recorded end; nothing to reap", u.Name)
	}
	if alive(r.PID) {
		return refuse("the worker run %d on unit '%s' is still supervised (pid %d, since %s; log %s); wait for it or stop that process first",
			r.Attempt, u.Name, r.PID, r.At, r.Log)
	}
	switch pgid, known, live := workerGroup(r.Log); {
	case live:
		return refuse("a process of run %d on unit '%s' (its worker or a check step) outlived its supervisor and is still running (process group %d; log %s); "+
			"stop it (kill -TERM -%d) before reaping", r.Attempt, u.Name, pgid, r.Log, pgid)
	case !known && !force:
		return refuse("the worker process group of run %d on unit '%s' was not recorded (%s), so whether a worker still writes to %s is unknown; "+
			"make sure none does, then reap with `%s run %s --reap --force`", r.Attempt, u.Name, workerPgidFile(r.Log), u.Worktree, e.Prog, u.Name)
	}
	head, dirty := "", false
	if u.Worktree != "" && exists(u.Worktree) {
		g := e.detachedGit(u.Worktree)
		head, _ = g.RevParse("HEAD")
		dirty, _ = g.Dirty()
	}
	_, err := e.Update(func(st *state.State) (*model.Event, error) {
		cur := st.Units[u.Name]
		if cur == nil || cur.Run == nil || cur.Run.Event != r.Event {
			return nil, refuse("the worker run %d on unit '%s' changed while it was being reaped; check it with `%s who %s`", r.Attempt, u.Name, e.Prog, u.Name)
		}
		ev, err := unitEvent(u.Name, model.UnitRunFinished{ExitCode: -1, Head: head, Dirty: dirty, Log: r.Log, Reaped: true})
		return &ev, err
	})
	if err != nil {
		return err
	}
	tree := "clean"
	if dirty {
		tree = "uncommitted changes"
	}
	e.printf("Recorded worker run %d on '%s' as ended with an unknown outcome (HEAD=%s, %s; log %s).\n",
		r.Attempt, u.Name, shortSHA(head), tree, r.Log)
	e.printf("Make sure no worker process still writes to %s, then verify it with `%s check %s` or start the next attempt with `%s run %s`.\n",
		u.Worktree, e.Prog, u.Name, e.Prog, u.Name)
	return nil
}

// sameRegistration refuses to record a run whose unit was re-registered
// (adopt, or a re-spawn) after `run` read it: the worker would work in the
// worktree read before the lock while the run is recorded on the new one.
func (e *Env) sameRegistration(before, cur *state.Unit) error {
	var changed []string
	if before.Worktree != cur.Worktree {
		changed = append(changed, fmt.Sprintf("worktree %s -> %s", before.Worktree, cur.Worktree))
	}
	if before.Branch != cur.Branch {
		changed = append(changed, fmt.Sprintf("branch %s -> %s", before.Branch, cur.Branch))
	}
	if before.ForkPoint != cur.ForkPoint {
		changed = append(changed, fmt.Sprintf("fork point %s -> %s", shortSHA(before.ForkPoint), shortSHA(cur.ForkPoint)))
	}
	if len(changed) == 0 {
		return nil
	}
	return refuse("unit '%s' was re-registered while this run was being prepared (%s); no worker was started and nothing was recorded. "+
		"Check the unit with `%s who %s`, then run `%s run %s` again", before.Name, strings.Join(changed, ", "), e.Prog, before.Name, e.Prog, before.Name)
}

// runnable refuses a worker run the unit cannot take: one is still in
// flight, one never recorded its end, or the attempts are used up.
func (e *Env) runnable(u *state.Unit, limit int) error {
	if r := u.Run; r != nil {
		if alive(r.PID) {
			return refuse("unit '%s' already has a worker running (attempt %d, pid %d, since %s; log %s)", u.Name, r.Attempt, r.PID, r.At, r.Log)
		}
		return refuse("the worker run %d on unit '%s' (pid %d, since %s) never recorded its end, so its outcome is unknown and its worker "+
			"may still be running. Inspect %s and the worktree %s; once no worker is left, record its end with `%s run %s --reap`",
			r.Attempt, u.Name, r.PID, r.At, r.Log, u.Worktree, e.Prog, u.Name)
	}
	if u.Exhausted[model.BudgetAttempts] != "" || (limit > 0 && u.Attempts >= limit) {
		return refuse("unit '%s' used its %d worker attempt(s) (budgets.attempts_per_unit: %d); it waits for a person to finish it in %s",
			u.Name, u.Attempts, limit, u.Worktree)
	}
	return nil
}

// exhaustAttempts records that a unit asking for one more worker run has
// used up budgets.attempts_per_unit without the event: the attempts-budget
// rule derives it when the last allowed run starts, so this covers a policy
// that lowered the budget after the runs.
func (e *Env) exhaustAttempts(u *state.Unit, limit int) error {
	if limit <= 0 || u.Run != nil || u.Attempts < limit || u.Exhausted[model.BudgetAttempts] != "" {
		return nil
	}
	content, _ := e.git(u.Worktree).Tree("HEAD")
	owner := ""
	if e.Identity.Known() {
		owner = e.Identity.Label
	}
	_, err := e.Update(func(st *state.State) (*model.Event, error) {
		cur := st.Units[u.Name]
		if cur == nil || cur.Run != nil || cur.Attempts < limit || cur.Exhausted[model.BudgetAttempts] != "" {
			return nil, nil
		}
		ev, err := unitEvent(u.Name, model.BudgetExhausted{
			Kind: model.BudgetAttempts, Limit: limit, Used: cur.Attempts, Owner: owner,
			Note: fmt.Sprintf("%d worker attempt(s) used and another run was asked for; the unit waits for a person", cur.Attempts),
		})
		ev.Content = content
		return &ev, err
	})
	return err
}

// alive reports whether process pid still exists.
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// workerPrompt builds instructions for the worker. selfCheck: the worker runs the unit
// check itself (`brief`, or a run without a check); otherwise `run` checks
// and reviews its commits and feedback is what the last round left.
func (e *Env) workerPrompt(u *state.Unit, wt, spec, extra string, selfCheck bool, feedback string) string {
	scopes := strings.Join(u.Scopes, ", ")
	if scopes == "" {
		scopes = "(unspecified)"
	}
	extraSection := ""
	if extra != "" && extra != spec {
		extraSection = "\n补充说明：\n" + extra
	}
	if feedback != "" {
		extraSection += "\n\n上一轮的结果：\n" + feedback
	}
	verify := fmt.Sprintf("运行 `%s check %s` 验证通过；若失败请直接在本地修复并重新提交、重跑 check。", e.Prog, u.Name)
	if !selfCheck {
		verify = fmt.Sprintf("可以跑与改动相关的快速测试，但不要运行 `%s check`，也不要等 L1 审查：提交后直接结束并回报。"+
			"`%s run` 会接着跑 check 和 L1 审查，有问题会交给下一轮。", e.Prog, e.Prog)
	}
	return fmt.Sprintf(`你是被派生的，用户不会看这个会话。

目标单元：`+"`%s`"+`（分支 `+"`%s`"+`，代码域 `+"`%s`"+`）
工作目录：`+"`%s`"+`

任务与验收要求：
%s%s

执行硬规则：
1. 只在本 worktree（`+"`%s`"+`）内修改与本单元相关的文件，不做无关重构。
2. 完成后提交英文原子 commit（严禁包含任何 AI 工具生成署名或 Co-Authored-By 字样）。
3. %s
4. 严禁执行 `+"`git push`"+`、严禁自行创建 PR、严禁触碰生产环境。
5. 最终简短回报：结论、commit SHA、已验证项、未验证项。
`, u.Name, u.Branch, scopes, wt, spec, extraSection, wt, verify)
}
