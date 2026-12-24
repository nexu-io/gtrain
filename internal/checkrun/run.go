package checkrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/proc"
)

// Env is what a check run takes from the invocation.
type Env struct {
	Context  context.Context
	Env      []string // child environment (tool PATH already in front)
	Home     string   // for the PATH export inside the login shell
	Out      io.Writer
	LogsDir  string
	Receipts *ledger.Receipts
	Actor    string
	Now      func() time.Time
	// SlotDir holds the machine-wide slot locks; "" is the user's cache
	// directory (defaultSlotDir).
	SlotDir string
	// OnStart gets the process group of every step it starts.
	OnStart func(pgid int)
}

// Run is one check run.
type Run struct {
	Label   string // log label: "unit-<name>", "train-<slug>"
	Dir     string // checkout the steps run in
	Git     *gitx.Git
	Steps   []plan.Step
	Subject model.Subject
	Level   string
	Commit  string // HEAD the content came from
	Content string // tree hash of what runs (the worktree tree when dirty)
	// AllowDirty is a --allow-dirty run: local iteration that is never
	// evidence. Nothing is reused and no receipt is written.
	AllowDirty bool
	Reuse      bool // carry passing receipts forward when the inputs are equal
	Timeout    time.Duration
	// KeepGoing runs every step to its end although another one failed, so
	// one run names all the failing steps and leaves a receipt for each
	// step. Without it the first failure stops the run.
	KeepGoing bool
	// OnBeforeShared, when non-nil, runs once after leading exclusive
	// preflight steps succeed (or before the first phase when there are none)
	// and before any parallel lane phase begins. Used by `check` to avoid
	// launching background L1 review when a fast preflight step fails.
	OnBeforeShared func()
	// ContentMatches checks a mutable checkout against Content. When set, it
	// is asked as each step's turn comes, before its earlier pass is reused,
	// and once more before receipts are written: a pass is reused only on the
	// content it was made for, and a run that saw other content keeps none.
	// Steps sharing a lane phase still run side by side; one that rewrites
	// what another reads while both run is the policy's to keep apart
	// (`exclusive`), as in `check`.
	ContentMatches func() bool
}

// StepResult is one step of a finished run, in plan order.
type StepResult struct {
	Step     plan.Step
	Status   string // model.Step*
	Code     int
	Elapsed  float64 // seconds
	InputKey string
	Receipt  string         // the receipt this run wrote for the step
	Reused   *model.Receipt // StepReused: the receipt carried forward
	Output   string
}

// Result of a run.
type Result struct {
	OK          bool
	Log         string
	Steps       []StepResult
	Excerpt     string
	Interrupted bool // the invocation was canceled: nothing is recorded
}

// excerptLines is how many output lines a failure excerpt keeps.
const excerptLines = 35

// excerptSteps is how many failed steps a failure excerpt shows in full;
// the rest are named (the log has them all).
const excerptSteps = 4

// joinExcerpts is the failure excerpt of a run: the excerpt of each failed
// step, in plan order.
func joinExcerpts(parts []string) string {
	if len(parts) <= 1 {
		return strings.Join(parts, "")
	}
	shown := parts
	if len(shown) > excerptSteps {
		shown = shown[:excerptSteps]
	}
	out := fmt.Sprintf("%d steps failed.\n\n", len(parts)) + strings.Join(shown, "\n\n")
	if rest := parts[len(shown):]; len(rest) > 0 {
		var names []string
		for _, p := range rest {
			first, _, _ := strings.Cut(p, "\n")
			names = append(names, strings.TrimPrefix(first, "Failed step: "))
		}
		out += fmt.Sprintf("\n\nAlso failed (see the log): %s", strings.Join(names, ", "))
	}
	return out
}

type outcome struct {
	status       string
	code         int
	elapsed      time.Duration
	started      time.Time
	finished     time.Time
	timeout      time.Duration
	innerTimeout bool
	err          error
}

// HasInnerTimeout reports whether command output contains an internal test
// runner timeout panic (such as Go's `go test -timeout` firing before the
// outer step timeout). Treating these as timeouts rather than deterministic
// failures prevents bisect from blaming an innocent unit under CPU contention.
func HasInnerTimeout(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "panic: test timed out after ") {
			return true
		}
	}
	return false
}

// Execute runs the check plan. Reusable steps are
// printed as [SKIP] and not run. The others run in phases: steps without a
// lane (or exclusive) one at a time; every step with a lane in one shared
// phase, placed where the first of them stands, lanes side by side and the
// steps of one lane in order; the remaining lane-less steps after it.
// The first failing or timed-out step stops the run: running steps get
// SIGTERM (their process groups), unstarted ones are skipped. A KeepGoing
// run stops for nothing but an interrupt: every step runs, each failure is
// reported and the run fails at the end. An advisory
// step is the exception: its failure is printed as a note, stops nothing
// and leaves the run passing. A step with a slot first waits for one of the
// slot's machine-wide places; the wait is not part of its elapsed time.
// Every step has a timeout (the run's, else the step's). Each step that ran to an
// outcome and each reused step gets a write-once receipt bound to Content;
// an interrupted or --allow-dirty run records nothing.
func Execute(e Env, r Run) (*Result, error) {
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.SlotDir == "" {
		e.SlotDir = defaultSlotDir()
	}
	n := len(r.Steps)
	res := &Result{Steps: make([]StepResult, n)}
	in, err := LoadInputs(r.Git, r.Dir, r.Content)
	if err != nil {
		return nil, err
	}
	candidates := make([]*model.Receipt, n)
	for i, s := range r.Steps {
		key, reusable, err := in.Key(s)
		if err != nil {
			return nil, fmt.Errorf("step %q: input key: %w", s.Name, err)
		}
		res.Steps[i] = StepResult{Step: s, InputKey: key}
		if !r.Reuse || r.AllowDirty || !reusable {
			continue
		}
		prev, err := e.Receipts.LatestByInput(s.Name, s.DefHash, key)
		if err != nil {
			return nil, err
		}
		if prev != nil && prev.Result == model.PASS {
			candidates[i] = prev
		}
	}
	reused := candidates
	if r.ContentMatches != nil {
		// Schedule every candidate. Mark it reused only when its turn arrives.
		reused = make([]*model.Receipt, n)
	}
	keepReceipts := !r.AllowDirty
	var contentMu sync.Mutex // guards keepReceipts and the calls of ContentMatches
	var outMu sync.Mutex
	say := func(format string, args ...any) {
		outMu.Lock()
		defer outMu.Unlock()
		fmt.Fprintf(e.Out, format, args...)
	}
	for i, s := range r.Steps {
		if reused[i] != nil {
			say("  [SKIP] %s — passed at %s, nothing it reads changed since\n", s.Name, Short(reused[i].Commit))
		}
	}

	logPath, err := newLogPath(e.LogsDir, r.Label, e.Now())
	if err != nil {
		return nil, err
	}
	res.Log = logPath
	stem := strings.TrimSuffix(filepath.Base(logPath), ".log")
	part := func(i int) string { return strings.TrimSuffix(logPath, ".log") + fmt.Sprintf(".%d.part", i) }
	if err := os.WriteFile(logPath, []byte(fmt.Sprintf("running; per-step output is in %s.<n>.part until the run ends\n", stem)), 0o644); err != nil {
		return nil, err
	}

	pathExport := ""
	if preferred := proc.ToolPath(e.Home, ""); preferred != "" {
		pathExport = "export PATH=" + shellQuote(preferred) + `:"$PATH"; `
	}
	runCtx, cancel := context.WithCancel(e.Context)
	defer cancel()
	var mu sync.Mutex
	stopped := false
	outcomes := make([]*outcome, n)
	halt := func() {
		mu.Lock()
		stopped = true
		mu.Unlock()
		cancel()
	}
	runOne := func(i int) {
		s := r.Steps[i]
		var hold []*os.File
		var slotErr error
		if s.Slot != nil {
			held, err := holdSlot(runCtx, e.SlotDir, s.Slot, func() {
				say("  [WAIT] %s — all %d '%s' slot(s) on this machine are busy\n", s.Name, s.Slot.Max, s.Slot.Name)
			})
			switch {
			case err == nil:
				defer dropSlot(held)
				hold = []*os.File{held}
			case runCtx.Err() != nil:
				return // stopped while waiting: the step did not run
			default: // the cap cannot be kept, so the step does not start
				slotErr = fmt.Errorf("take a '%s' slot: %w", s.Slot.Name, err)
			}
		}
		mu.Lock()
		if stopped || e.Context.Err() != nil {
			mu.Unlock()
			return
		}
		o := &outcome{started: e.Now(), timeout: s.Timeout}
		mu.Unlock()
		if r.ContentMatches != nil {
			// Steps of a lane phase get here side by side: one looks at a time.
			contentMu.Lock()
			same := r.ContentMatches()
			if !same {
				keepReceipts = false // even a later restore cannot validate this run's receipts
			}
			contentMu.Unlock()
			if same && candidates[i] != nil && slotErr == nil {
				reused[i] = candidates[i]
				return
			}
		}
		if r.Timeout > 0 {
			o.timeout = r.Timeout
		}
		var pr proc.Result
		err := slotErr
		if err == nil {
			pr, err = proc.Run(runCtx, proc.Cmd{
				Shell: pathExport + s.Run, Dir: r.Dir, Env: stepEnv(e.Env, s.Env), LogPath: part(i), Timeout: o.timeout, Hold: hold, OnStart: e.OnStart,
			})
		}
		o.finished, o.code, o.elapsed = e.Now(), pr.Code, pr.Elapsed
		switch {
		case err != nil:
			o.status, o.err, o.code = model.StepFail, err, -1
		case pr.Canceled:
			o.status = model.StepCancelled
		case pr.TimedOut:
			o.status = model.StepTimeout
		case pr.Code == 0:
			o.status = model.StepOK
		default:
			o.status = model.StepFail
		}
		mu.Lock()
		outcomes[i] = o
		mu.Unlock()
		switch o.status {
		case model.StepOK:
			say("  [OK] %s (%.1fs)\n", s.Name, o.elapsed.Seconds())
		case model.StepFail, model.StepTimeout:
			how := ""
			if o.status == model.StepTimeout {
				how = fmt.Sprintf(", timed out after %s", o.timeout)
			}
			if s.Advisory {
				say("  [NOTE] %s did not pass (%.1fs%s) and gates nothing: it has never passed on this unit, so either the repro is unsound or the fix is incomplete\n", s.Name, o.elapsed.Seconds(), how)
			} else {
				say("  [FAIL] %s (%.1fs%s)\n", s.Name, o.elapsed.Seconds(), how)
				if !r.KeepGoing {
					halt()
				}
			}
		}
	}

	shared := func(i int) bool { return r.Steps[i].Lane != "" && !r.Steps[i].Exclusive }
	var todo, sharedSteps []int
	for i := range r.Steps {
		if reused[i] == nil {
			todo = append(todo, i)
			if shared(i) {
				sharedSteps = append(sharedSteps, i)
			}
		}
	}
	first := n
	if len(sharedSteps) > 0 {
		first = sharedSteps[0]
	}
	var phases [][]int
	sharedIdx := -1
	for _, i := range todo {
		if !shared(i) && i < first {
			phases = append(phases, []int{i})
		}
	}
	if len(sharedSteps) > 0 {
		sharedIdx = len(phases)
		phases = append(phases, sharedSteps)
	}
	for _, i := range todo {
		if !shared(i) && i > first {
			phases = append(phases, []int{i})
		}
	}

	firedBeforeShared := false
	fireBeforeShared := func() {
		if firedBeforeShared || r.OnBeforeShared == nil {
			return
		}
		mu.Lock()
		stop := stopped
		mu.Unlock()
		if stop || e.Context.Err() != nil {
			return
		}
		firedBeforeShared = true
		r.OnBeforeShared()
	}
	if len(phases) == 0 {
		fireBeforeShared()
	}

	start := time.Now()
	for pIdx, phase := range phases {
		mu.Lock()
		stop := stopped
		mu.Unlock()
		if stop || e.Context.Err() != nil {
			break
		}
		if pIdx == sharedIdx || (sharedIdx < 0 && pIdx == 1) {
			fireBeforeShared()
		}
		if len(phase) == 1 {
			runOne(phase[0])
			continue
		}
		var lanes [][]int
		laneOf := map[string]int{}
		for _, i := range phase {
			l, ok := laneOf[r.Steps[i].Lane]
			if !ok {
				l = len(lanes)
				laneOf[r.Steps[i].Lane] = l
				lanes = append(lanes, nil)
			}
			lanes[l] = append(lanes[l], i)
		}
		var wg sync.WaitGroup
		for _, lane := range lanes {
			wg.Add(1)
			go func(lane []int) {
				defer wg.Done()
				for _, i := range lane {
					runOne(i)
				}
			}(lane)
		}
		wg.Wait()
	}
	if sharedIdx < 0 && len(phases) > 0 {
		fireBeforeShared()
	}
	wall := time.Since(start)
	res.Interrupted = e.Context.Err() != nil

	var log strings.Builder
	ok := !res.Interrupted
	var ran []float64
	var excerpts []string
	for i, s := range r.Steps {
		sr := &res.Steps[i]
		if prev := reused[i]; prev != nil {
			sr.Status, sr.Reused = model.StepReused, prev
			fmt.Fprintf(&log, "=== %s ===\n$ %s\n[reused: passed at %s; nothing it reads changed since]\n\n", s.Name, s.Run, prev.Commit)
			continue
		}
		o := outcomes[i]
		output := ""
		if data, err := os.ReadFile(part(i)); err == nil {
			output = strings.ToValidUTF8(string(data), "�")
		}
		_ = os.Remove(part(i))
		if o == nil {
			sr.Status = model.StepSkipped
			ok = false
			why := "another step failed first"
			if res.Interrupted {
				why = "interrupted"
			}
			fmt.Fprintf(&log, "=== %s ===\n$ %s\n[not run: %s]\n\n", s.Name, s.Run, why)
			continue
		}
		if o.err != nil {
			output += o.err.Error() + "\n"
		}
		if o.status == model.StepFail && HasInnerTimeout(output) {
			o.status = model.StepTimeout
			o.innerTimeout = true
		}
		if o.status == model.StepTimeout && !o.innerTimeout {
			output += fmt.Sprintf("\n[timed out after %s]", o.timeout)
		}
		sr.Status, sr.Code, sr.Elapsed, sr.Output = o.status, o.code, o.elapsed.Seconds(), output
		var tail string
		switch o.status {
		case model.StepCancelled:
			tail = "stopped: another step failed first"
			if res.Interrupted {
				tail = "stopped: interrupted"
			}
		case model.StepTimeout:
			if o.innerTimeout {
				tail = fmt.Sprintf("inner test runner timed out; exit=%d elapsed=%.1fs", o.code, sr.Elapsed)
			} else {
				tail = fmt.Sprintf("timed out after %s; exit=%d elapsed=%.1fs", o.timeout, o.code, sr.Elapsed)
			}
		default:
			tail = fmt.Sprintf("exit=%d elapsed=%.1fs", o.code, sr.Elapsed)
		}
		fmt.Fprintf(&log, "=== [%s] %s ===\n$ %s\n%s\n[%s]\n\n", pyTime(o.started), s.Name, s.Run, output, tail)
		failed := o.status == model.StepFail || o.status == model.StepTimeout
		if o.status != model.StepOK && !(s.Advisory && failed) {
			ok = false
		}
		if o.status == model.StepOK || o.status == model.StepFail || o.status == model.StepTimeout {
			ran = append(ran, sr.Elapsed)
		}
		if failed && !s.Advisory {
			excerpts = append(excerpts, fmt.Sprintf("Failed step: %s\nCommand: %s\n", s.Name, s.Run)+lastLines(output, excerptLines))
		}
	}
	res.Excerpt = joinExcerpts(excerpts)
	if err := os.WriteFile(logPath, []byte(log.String()), 0o644); err != nil {
		return nil, err
	}
	if len(sharedSteps) > 1 && len(ran) > 0 {
		sum := 0.0
		for _, x := range ran {
			sum += x
		}
		say("  %.0fs wall for %.0fs of steps (%d ran side by side)\n", wall.Seconds(), sum, len(sharedSteps))
	}
	res.OK = ok
	if !keepReceipts || (r.ContentMatches != nil && (res.Interrupted || !r.ContentMatches())) {
		return res, nil
	}
	for i := range res.Steps {
		if res.Interrupted && res.Steps[i].Status != model.StepOK {
			continue
		}
		if err := writeReceipt(e, r, &res.Steps[i], outcomes[i], logPath); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func writeReceipt(e Env, r Run, sr *StepResult, o *outcome, logPath string) error {
	rc := &model.Receipt{
		Kind: model.ReceiptCheck, Check: sr.Step.Name, DefHash: sr.Step.DefHash, Content: r.Content,
		InputKey: sr.InputKey, Commit: r.Commit, Subject: r.Subject, Level: r.Level, Origin: "local",
		Actor: e.Actor, Log: logPath,
	}
	switch {
	case sr.Status == model.StepReused:
		now := rfc3339(e.Now())
		rc.Result, rc.Started, rc.Finished = model.PASS, now, now
		rc.ReusedFrom = sr.Reused.ReusedFrom
		if rc.ReusedFrom == "" {
			rc.ReusedFrom = sr.Reused.ID
		}
		rc.Log, rc.Tail = sr.Reused.Log, sr.Reused.Tail
	case o == nil || sr.Status == model.StepCancelled:
		return nil
	default:
		rc.Started, rc.Finished, rc.Elapsed = rfc3339(o.started), rfc3339(o.finished), sr.Elapsed
		rc.ExitCode, rc.Tail = o.code, tail(sr.Output)
		switch {
		case o.err != nil:
			rc.Result, rc.Problems = model.UNKNOWN, []string{"could not start: " + o.err.Error()}
		case sr.Status == model.StepTimeout:
			rc.Result, rc.TimedOut = model.UNKNOWN, true
			if o.innerTimeout {
				rc.Problems = []string{"inner test runner timed out"}
			} else {
				rc.Problems = []string{fmt.Sprintf("timed out after %s", o.timeout)}
			}
		case sr.Status == model.StepOK:
			rc.Result = model.PASS
		default:
			rc.Result = model.FAIL
		}
	}
	if err := e.Receipts.Put(rc); err != nil {
		return err
	}
	sr.Receipt = rc.ID
	return nil
}

// CheckSteps converts the results for a check.finished event.
func (r *Result) CheckSteps() []model.CheckStep {
	out := make([]model.CheckStep, 0, len(r.Steps))
	for _, s := range r.Steps {
		cs := model.CheckStep{Name: s.Step.Name, Cmd: s.Step.Run, Status: s.Status, Elapsed: s.Elapsed, Receipt: s.Receipt, DefHash: s.Step.DefHash}
		if s.Reused != nil {
			cs.Receipt, cs.ReusedSHA = s.Reused.ID, s.Reused.Commit
		}
		out = append(out, cs)
	}
	return out
}

func stepEnv(base []string, extra map[string]string) []string {
	env := append([]string(nil), base...)
	if env == nil {
		env = os.Environ()
	}
	for k, v := range extra {
		env = proc.Setenv(env, k, v)
	}
	return env
}

var labelRE = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// newLogPath is <logs>/<label>-<local yyyymmdd-hhmmss>.log, with a
// counter when a run with the same label started in the same second.
func newLogPath(dir, label string, now time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	base := filepath.Join(dir, labelRE.ReplaceAllString(label, "_")+"-"+now.Local().Format("20060102-150405"))
	p := base + ".log"
	for k := 2; ; k++ {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return p, f.Close()
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		p = fmt.Sprintf("%s-%d.log", base, k)
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// tail is the short output summary kept in a receipt.
func tail(s string) string {
	t := lastLines(s, 10)
	if len(t) > 1000 {
		t = strings.ToValidUTF8(t[len(t)-1000:], "")
	}
	return t
}

func pyTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

var shellSafeRE = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellQuote is Python's shlex.quote.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if shellSafeRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
