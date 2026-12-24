package assembly

import (
	"context"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/checkrun"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/state"
)

// Outcome is what one bisect probe says.
type Outcome int

const (
	Pass      Outcome = iota
	Fail              // the check failed
	Undecided         // the check could not decide (timeout, canceled, could not run)
)

// RoundLimit is the bisection bound from the integration workflow:
// ceil(log2 n) + 1 rounds for n units.
func RoundLimit(n int) int {
	if n <= 1 {
		return 1
	}
	return bits.Len(uint(n-1)) + 1
}

// SearchResult is where a bisection stopped.
type SearchResult struct {
	Culprit   int // index of the first failing unit; -1 when the base itself fails
	Good      int // last passing index; -1 for the base
	Rounds    int
	Undecided bool // a probe could not decide, or the round bound ran out
}

// Search bisects n boarded units by unit boundary; the caller has already
// seen the train fail at its head. probe(i, rerun) checks the train up to
// unit i (-1: the base). A failing probe is rerun exactly once and a
// recovered one counts as passing; the rerun is not a new round. The base
// is probed only when the first unit fails. At most RoundLimit(n) rounds;
// running out, or an undecided probe, stops without blaming a unit.
func Search(n int, probe func(i int, rerun bool) Outcome) SearchResult {
	return SearchWide(n, 1, probe)
}

// SearchWide is Search with up to jobs probes of a round running side by
// side, which cuts the interval into jobs+1 parts instead of two. probe is
// then called from several goroutines at once; the reruns are still made
// one at a time, lowest boundary first, and only up to the first failure
// that holds. A probe of the round that could not decide stops the search
// without blaming a unit wherever it sits, as it does one at a time: the
// check is not answering reliably. With jobs 1 it probes exactly what
// Search always did.
func SearchWide(n, jobs int, probe func(i int, rerun bool) Outcome) SearchResult {
	if jobs < 1 {
		jobs = 1
	}
	limit := RoundLimit(n)
	res := SearchResult{Good: -1}
	bad := n - 1
	for bad-res.Good > 1 {
		if res.Rounds >= limit {
			res.Undecided = true
			return res
		}
		res.Rounds++
		width := bad - res.Good
		q := min(jobs, width-1)
		at := make([]int, q)
		outs := make([]Outcome, q)
		for j := range at {
			at[j] = res.Good + (j+1)*width/(q+1)
		}
		if q == 1 {
			outs[0] = probe(at[0], false)
		} else {
			var wg sync.WaitGroup
			for j := range at {
				wg.Add(1)
				go func(j int) {
					defer wg.Done()
					outs[j] = probe(at[j], false)
				}(j)
			}
			wg.Wait()
		}
		if slices.Contains(outs, Undecided) {
			res.Undecided = true
			return res
		}
	wave:
		for j, i := range at {
			out := outs[j]
			if out == Fail {
				out = probe(i, true)
			}
			switch out {
			case Pass:
				res.Good = i
			case Fail:
				bad = i
				break wave
			default:
				res.Undecided = true
				return res
			}
		}
	}
	if bad == 0 {
		if res.Rounds >= limit {
			res.Undecided = true
			return res
		}
		res.Rounds++
		out := probe(-1, false)
		if out == Fail {
			out = probe(-1, true)
		}
		switch out {
		case Fail:
			res.Culprit = -1
			return res
		case Undecided:
			res.Undecided = true
			return res
		}
	}
	res.Culprit = bad
	return res
}

// DefaultBisectJobs is how many probes of a round run side by side unless
// --jobs says otherwise.
const DefaultBisectJobs = 2

// BisectOptions are the arguments of `bisect`.
type BisectOptions struct {
	Train    string   // resolved train branch
	Explicit bool     // --train was given: remedies name it
	Cmd      string   // reproduces the failure; default the train check plan
	Steps    []string // only these steps of the train check plan (by name)
	Timeout  time.Duration
	Jobs     int // probes of a round side by side; 0 is DefaultBisectJobs
}

// Bisect searches with a bounded number of rounds: find the first boarded
// unit at whose last commit the train check starts failing. It records a
// bisect.finished event. Exit 0 with a culprit or when the head passes, 1
// when the base already fails, 2 when it stops undecided.
//
// Three things keep it short without changing whom it blames:
//   - The failing head is confirmed by one rerun, unless the latest plan
//     check of this train at that very commit already ran the step and
//     saw it fail, the step is not slotted (load-sensitive), and the same
//     tree/inputs have not already passed on record: then the bisect's own
//     failing probe is the confirmation.
//   - With the train check plan (no --cmd), a unit boundary is a candidate
//     only when something the selected steps read changes there: the plan
//     steps, their definitions, timeouts and reuse input keys are compared
//     with the boundary before. A step that is never reusable may read
//     anything, so every unit stays a candidate for it. A boundary between
//     base and head whose inputs last passed on record, in a run shorter
//     than the step's timeout here, is answered by that receipt, unless
//     --timeout asks for runs of its own.
//   - Up to Jobs probes of a round run side by side (SearchWide), each in
//     a throwaway checkout of its own.
func (e *Env) Bisect(o BisectOptions) (model.BisectFinished, error) {
	var out model.BisectFinished
	st, err := e.State()
	if err != nil {
		return out, err
	}
	t, err := e.train(st, o.Train)
	if err != nil {
		return out, err
	}
	var units []model.TrainUnit
	for _, u := range t.Units {
		if len(u.TrainSHAs) > 0 {
			units = append(units, u)
		}
	}
	if len(units) == 0 {
		return out, Failf("%s has no boarded units to bisect", t.Branch)
	}
	if o.Cmd != "" && len(o.Steps) > 0 {
		return out, Failf("--cmd and --step cannot be combined: --step picks steps of the train check plan")
	}
	jobs := o.Jobs
	if jobs <= 0 {
		jobs = DefaultBisectJobs
	}
	out.Cmd, out.Steps = o.Cmd, o.Steps
	n := len(units)
	jobs = min(jobs, n) // a round never has more probes than units
	at := func(i int) (sha, name string) {
		if i < 0 {
			return Floor(t), "base"
		}
		return units[i].TrainSHAs[len(units[i].TrainSHAs)-1], units[i].Name
	}
	// The head this run is about: the train may move before it is recorded.
	out.SHA, _ = at(n - 1)
	// The check this bisect explains is the one on record as it starts: a
	// check that finishes while it runs is not answered by it.
	if c := st.PlanCheckAt(t.Branch, out.SHA); c != nil {
		out.Check = c.Seq
	}

	// facts[i+1] is what the selected steps read at boundary i; without
	// them (--cmd, or the plan could not be read) every unit is a candidate.
	var facts []boundaryFacts
	candidates := make([]int, n)
	for i := range candidates {
		candidates[i] = i
	}
	if o.Cmd == "" {
		shas := make([]string, 0, n+1)
		for i := -1; i < n; i++ {
			sha, _ := at(i)
			shas = append(shas, sha)
		}
		if facts, err = e.boundaryFacts(t, shas, o.Steps, o.Timeout); err != nil {
			facts = nil // the probes report what is wrong with the plan
		} else {
			candidates = candidates[:0]
			for i := 0; i < n; i++ {
				if facts[i+1].sig != facts[i].sig {
					candidates = append(candidates, i)
				}
			}
			if len(candidates) < n {
				var names []string
				for _, i := range candidates {
					names = append(names, units[i].Name)
				}
				list := strings.Join(names, ", ")
				if list == "" {
					list = "none"
				}
				e.printf("%d of %d units change what the checked steps read: %s\n", len(candidates), n, list)
			}
		}
	}

	var mu sync.Mutex // the probes of a round share everything below
	logs := map[int]string{}
	failedAt := map[int]*plan.Step{} // the step that failed at a boundary
	why := ""
	var fatal error // the check could not be set up at all: no plan, no checkout
	lanes := make(chan int, jobs)
	for l := 0; l < jobs; l++ {
		lanes <- l
	}
	probe := func(i int, rerun bool) Outcome {
		sha, name := at(i)
		// A boundary between base and head may be answered by what is on
		// record. The head never is: the caller saw it fail, and whether it
		// fails now is the question. Nor is any probe under an explicit
		// --timeout, which the recorded runs did not have.
		if facts != nil && !rerun && i < n-1 && o.Timeout <= 0 {
			if f := facts[i+1]; f.passed != "" {
				mu.Lock()
				e.printf("  [SKIP] train up to '%s' — %s\n", name, f.passed)
				mu.Unlock()
				return Pass
			}
		}
		lane := <-lanes
		defer func() { lanes <- lane }()
		stable := "_check-" + slug(t.Branch)
		tag := ""
		if lane > 0 {
			stable += fmt.Sprintf(".%d", lane+1)
		}
		if jobs > 1 {
			tag = " ['" + name + "']"
		}
		mu.Lock()
		if rerun {
			e.printf("  '%s' failed; running it once more to rule out a flake...\n", name)
		}
		mu.Unlock()
		res, err := e.trainCheck(t, sha, stable, "bisect-"+slug(t.Branch)+"-"+name, "train up to '"+name+"'", tag, o.Cmd, o.Steps, o.Timeout, i == n-1, &mu)
		if err == nil && e.ctx().Err() != nil {
			// Cut off, not answered: an undecided result on record would be
			// read later as "this step gave the bisect no answer".
			err = Failf("bisect of %s was canceled; nothing is recorded", t.Branch)
		}
		mu.Lock()
		defer mu.Unlock()
		if res.log != "" {
			logs[i] = res.log
			out.Logs = append(out.Logs, res.log)
		}
		if err != nil {
			fatal = err
			return Undecided
		}
		if res.outcome == Undecided {
			why = res.why
		}
		failedAt[i] = res.failed
		return res.outcome
	}
	record := func(result, culprit string, rounds int) error {
		out.Result, out.Culprit, out.Rounds = result, culprit, rounds
		_, err := e.Commit(model.MustNew(model.TrainSubject(t.Branch), out))
		return err
	}
	undecided := func(rounds int, reason string) (model.BisectFinished, error) {
		e.printf("\nBisect stopped without blaming a unit after %d round(s): %s.\n", rounds, reason)
		if err := record("undecided", "", rounds); err != nil {
			return out, err
		}
		return out, exit(model.ExitUnknown)
	}
	baseFails := func(rounds int) (model.BisectFinished, error) {
		e.printf("The check already fails on the train base, before any unit. Log: %s\n", logs[-1])
		if err := record("base-fails", "", rounds); err != nil {
			return out, err
		}
		return out, exit(model.ExitFail)
	}

	inputKeyAt := func(i int, stepName string) string {
		if facts == nil || i+1 < 0 || i+1 >= len(facts) {
			return ""
		}
		return facts[i+1].inputKeys[stepName]
	}

	// The head is the search's failing bound: a failure there is confirmed
	// once too, so a flake at the head blames nobody. A plan check of this
	// train that already failed on this step at this commit is the first
	// sighting, and the probe just made the second — except for slotted
	// (load-sensitive) steps or trees/inputs that already passed on record,
	// which must be confirmed independently inside bisect.
	head := probe(n-1, false)
	if head == Fail && fatal == nil {
		sha, _ := at(n - 1)
		step := failedAt[n-1]
		if o.Cmd == "" && step != nil && step.Slot == nil &&
			e.failedOnRecord(st, t, sha, step) && !e.passedOnRecord(sha, step, inputKeyAt(n-1, step.Name), o.Timeout) {
			e.printf("  '%s' also failed in the recorded train check of this head: confirmed.\n", step.Name)
		} else {
			head = probe(n-1, true)
		}
	}
	if fatal != nil {
		return out, fatal
	}
	switch head {
	case Pass:
		e.printf("%s passes at its head; nothing to bisect (the failure does not reproduce with this command).\n", t.Branch)
		return out, record("passes", "", 0)
	case Undecided:
		e.printf("Bisect stopped before it started: the check could not decide at the head (%s).\n", why)
		if err := record("undecided", "", 0); err != nil {
			return out, err
		}
		return out, exit(model.ExitUnknown)
	}
	if len(candidates) == 0 {
		// Nothing the steps read differs from the base, so the base must
		// fail as the head does.
		base := probe(-1, false)
		if base == Fail {
			base = probe(-1, true)
		}
		switch {
		case fatal != nil:
			return out, fatal
		case base == Fail:
			return baseFails(1)
		case base == Pass:
			return undecided(1, "no unit changes what the failing steps read, yet the base passes and the head fails: flaky or order-dependent")
		}
		return undecided(1, why)
	}
	res := SearchWide(len(candidates), jobs, func(j int, rerun bool) Outcome {
		if j < 0 {
			return probe(-1, rerun)
		}
		return probe(candidates[j], rerun)
	})
	if fatal != nil {
		return out, fatal
	}
	switch {
	case res.Undecided:
		reason := why
		if reason == "" {
			reason = fmt.Sprintf("the bound of %d rounds ran out", RoundLimit(len(candidates)))
		}
		return undecided(res.Rounds, reason)
	case res.Culprit < 0:
		return baseFails(res.Rounds)
	}
	at0 := candidates[res.Culprit]
	culprit := units[at0]
	// For steps whose inputs are captured by git content (Reuse != none), if
	// the blamed boundary or the train head already passed this exact step
	// definition on identical tree/inputs, the failure is proven
	// non-deterministic: stop undecided rather than blaming an innocent unit.
	// Steps with reuse=none may depend on state outside the tree, so an
	// earlier pass on the same tree does not prove identical inputs.
	if o.Cmd == "" {
		culpritSHA, _ := at(at0)
		step := failedAt[at0]
		if step == nil {
			step = failedAt[n-1]
		}
		if step != nil && step.Reuse != policy.ReuseNone {
			if e.passedOnRecord(culpritSHA, step, inputKeyAt(at0, step.Name), o.Timeout) {
				return undecided(res.Rounds, fmt.Sprintf("step '%s' already passed on this exact tree/inputs (%s): flaky or environment-dependent, refusing to blame unit `%s`", step.Name, short(culpritSHA), culprit.Name))
			}
			headSHA, _ := at(n - 1)
			if headSHA != culpritSHA && e.passedOnRecord(headSHA, step, inputKeyAt(n-1, step.Name), o.Timeout) {
				return undecided(res.Rounds, fmt.Sprintf("step '%s' already passed at the train head (%s): flaky or environment-dependent, refusing to blame unit `%s`", step.Name, short(headSHA), culprit.Name))
			}
		}
	}
	prev := "base"
	if at0 > 0 {
		prev = units[at0-1].Name
	}
	args := []string{"drop", culprit.Name, "--restore-worktree"}
	if o.Explicit {
		args = append(args, "--train", shortTrain(t.Branch))
	}
	e.printf("\nFirst failing unit: `%s` (%s)\n", culprit.Name, shorts(culprit.TrainSHAs))
	e.printf("  passes up to : %s\n", prev)
	log := logs[at0]
	if log == "" {
		// Nothing the steps read changes after this unit, so the failing
		// probe of the head is its probe.
		log = logs[n-1]
	}
	e.printf("  failure log  : %s\n", log)
	e.printf("  evict & fix  : %s\n", e.Remedy(args...))
	return out, record("culprit", culprit.Name, res.Rounds)
}

// failedOnRecord reports whether the latest plan check of t at the commit
// sha ran this very step and saw it fail: the check's event names the
// step with this definition, and the receipt it points to is a failure. A
// step that could not start (no slot) is on the event as failed too, but
// its receipt says nothing was observed.
func (e *Env) failedOnRecord(st *state.State, t *state.Train, sha string, step *plan.Step) bool {
	if e.Receipts == nil || step == nil || step.DefHash == "" {
		return false
	}
	f := st.FailedInCheck(t.Branch, sha, step.Name, step.DefHash)
	if f == nil || f.Receipt == "" {
		return false
	}
	content, err := e.git().Tree(sha)
	if err != nil {
		return false
	}
	rc, err := e.Receipts.Get(content, step.Name, f.Receipt)
	return err == nil && rc != nil && rc.Result == model.FAIL && rc.DefHash == step.DefHash
}

// passedOnRecord reports whether step (with this exact DefHash) already
// passed on record for sha's tree — or, for reusable steps, for the same
// inputKey — within the step timeout. A passing receipt alongside a
// failure on identical inputs proves the failure is non-deterministic.
func (e *Env) passedOnRecord(sha string, step *plan.Step, inputKey string, timeout time.Duration) bool {
	if e.Receipts == nil || step == nil || step.DefHash == "" {
		return false
	}
	limit := e.stepTimeout(*step, timeout)
	if content, err := e.git().Tree(sha); err == nil {
		if rcs, err := e.Receipts.List(content); err == nil {
			for i := len(rcs) - 1; i >= 0; i-- {
				rc := &rcs[i]
				if rc.Kind == model.ReceiptCheck && rc.Check == step.Name && rc.DefHash == step.DefHash &&
					rc.Result == model.PASS && e.ranWithin(rc, limit) {
					return true
				}
			}
		}
	}
	if inputKey != "" {
		if rcs, err := e.Receipts.ListByInput(step.Name, step.DefHash, inputKey); err == nil {
			for i := len(rcs) - 1; i >= 0; i-- {
				rc := &rcs[i]
				if rc.Kind == model.ReceiptCheck && rc.Result == model.PASS && e.ranWithin(rc, limit) {
					return true
				}
			}
		}
	}
	return false
}

// boundaryFacts is what the selected steps of the train check plan read at
// one boundary of the train.
type boundaryFacts struct {
	// sig names the steps that run there with their definition, timeout
	// and input key. Two boundaries with one sig run the same commands over
	// the same inputs under the same limits, so the check cannot tell them
	// apart.
	sig string
	// passed says why the boundary passes without a run: the steps are not
	// in the plan there, or every one last passed on these inputs within
	// its timeout here. "" when it has to run.
	passed string
	// inputKeys records the reusable input key per step name at this boundary.
	inputKeys map[string]string
}

// boundaryFacts reads the facts at each of shas (the base and every unit
// boundary, in train order) from one throwaway checkout moved along them.
func (e *Env) boundaryFacts(t *state.Train, shas []string, only []string, timeout time.Duration) ([]boundaryFacts, error) {
	wt, cleanup, err := e.throwaway(shas[0], "_check-"+slug(t.Branch))
	if err != nil {
		return nil, err
	}
	defer cleanup()
	g := e.Git(wt)
	out := make([]boundaryFacts, len(shas))
	for k, sha := range shas {
		if k > 0 {
			if _, err := g.Run("checkout", "-q", "--detach", sha); err != nil {
				return nil, err
			}
		}
		steps, _, err := e.stepsAt(wt, t, sha, "", only)
		if err != nil {
			return nil, err
		}
		if len(steps) == 0 {
			out[k].passed = "the checked steps are not in the train check plan up to here"
			continue
		}
		tree, err := g.Tree(sha)
		if err != nil {
			return nil, err
		}
		in, err := checkrun.LoadInputs(g, wt, tree)
		if err != nil {
			return nil, err
		}
		var sig strings.Builder
		passedAt := ""
		answered := e.Receipts != nil
		out[k].inputKeys = map[string]string{}
		for _, s := range steps {
			key, reusable, err := in.Key(s)
			if err != nil {
				return nil, err
			}
			if !reusable {
				// It may read anything, the history included: no two
				// boundaries are the same to it, whatever their trees.
				key, answered = sha, false
			} else {
				out[k].inputKeys[s.Name] = key
			}
			// The definition hash leaves the timeout out, but a probe is
			// cut off by it: a shorter one is a change like any other.
			limit := e.stepTimeout(s, timeout)
			fmt.Fprintf(&sig, "%s\x1f%s\x1f%s\x1f%s\n", s.Name, s.DefHash, key, limit)
			if answered {
				rc, err := e.Receipts.LatestByInput(s.Name, s.DefHash, key)
				if err != nil || rc == nil || rc.Result != model.PASS || !e.ranWithin(rc, limit) {
					answered = false
				} else {
					passedAt = rc.Commit
				}
			}
		}
		out[k].sig = sig.String()
		if answered {
			out[k].passed = fmt.Sprintf("passed at %s, nothing the checked steps read changed since", short(passedAt))
		}
	}
	return out, nil
}

// ranWithin reports whether the run behind the passing receipt rc is known
// to have taken less than limit: only then does it prove a pass under
// limit (the run may have had a longer timeout than the step has here).
func (e *Env) ranWithin(rc *model.Receipt, limit time.Duration) bool {
	ran, err := e.Receipts.Source(rc)
	return err == nil && ran != nil && ran.Result == model.PASS && ran.Elapsed > 0 &&
		time.Duration(ran.Elapsed*float64(time.Second)) < limit
}

type checkResult struct {
	outcome Outcome
	log     string
	why     string
	failed  *plan.Step // the step that failed
}

// stepsAt is what a bisect probe runs in the checkout wt of sha: the --cmd
// step, or the train-level plan for the changes up to sha (the planner
// leaves out the steps whose paths they do not reach), narrowed to only.
// An empty list means the train check would run none of them here.
func (e *Env) stepsAt(wt string, t *state.Train, sha, cmd string, only []string) ([]plan.Step, []string, error) {
	files, err := e.Git(wt).DiffNames(t.BaseSHA, sha, true)
	if err != nil {
		return nil, nil, err
	}
	if cmd != "" {
		return []plan.Step{{Name: "custom override check", Run: cmd, Level: plan.LevelTrain}}, files, nil
	}
	steps, err := e.Plan(wt, files, plan.LevelTrain)
	if err != nil {
		return nil, nil, err
	}
	if len(only) == 0 {
		return steps, files, nil
	}
	exact := slices.ContainsFunc(steps, func(s plan.Step) bool { return slices.Contains(only, s.Name) })
	steps = slices.DeleteFunc(steps, func(s plan.Step) bool {
		if exact {
			return !slices.Contains(only, s.Name)
		}
		return !namedIn(only, s.Name)
	})
	return steps, files, nil
}

// trainCheck runs the train-level plan
// (or --cmd) on a throwaway checkout of sha at stable, steps one at a
// time, stopping at the first failure. It runs beside other probes: mu
// guards the output, and tag (when set) marks its step lines. head says
// sha is the train's head: with no --step, a plan that has nothing to run
// there is a repository without a check plan.
func (e *Env) trainCheck(t *state.Train, sha, stable, label, desc, tag, cmd string, only []string, timeout time.Duration, head bool, mu *sync.Mutex) (checkResult, error) {
	say := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		e.printf(format, args...)
	}
	mu.Lock()
	wt, cleanup, err := e.throwaway(sha, stable)
	mu.Unlock()
	if err != nil {
		return checkResult{}, err
	}
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		cleanup()
	}()
	steps, files, err := e.stepsAt(wt, t, sha, cmd, only)
	if err != nil {
		return checkResult{}, err
	}
	if len(steps) == 0 {
		if head && len(only) == 0 {
			return checkResult{}, Failf("no check plan for this repository; pass `--cmd '<command>'`")
		}
		// The plan does not run these steps for the changes up to here
		// (their paths or conditions do not match: every step may be
		// scoped to paths), so the train check would not fail on them
		// here either.
		what := strings.Join(only, ", ")
		if what == "" {
			what = "every step"
		}
		say("  [SKIP] %s — not in the train check plan up to here%s\n", what, tag)
		return checkResult{outcome: Pass}, nil
	}
	if e.Policy != nil {
		for _, p := range e.Policy.Checks.Prepare {
			res, err := proc.Run(e.ctx(), proc.Cmd{Shell: p, Dir: wt, Env: e.Env, Timeout: e.Policy.Checks.Timeout.D()})
			if err != nil {
				say("  warning: prepare `%s`: %v\n", p, err)
			} else if !res.OK() {
				say("  warning: prepare `%s` failed (exit %d)\n", p, res.Code)
			}
		}
	}
	say("Checking %s @ %s (%d changed files, %d steps)...\n", desc, short(sha), len(files), len(steps))
	if err := os.MkdirAll(e.LogsDir, 0o755); err != nil {
		return checkResult{}, err
	}
	logPath := filepath.Join(e.LogsDir, logName(label, e.Now()))
	res := checkResult{outcome: Pass, log: logPath}
	var headTree string
	var headInputs *checkrun.Inputs
	if head && cmd == "" && e.Receipts != nil {
		if tree, terr := e.Git(wt).Tree(sha); terr == nil && model.IsHash(tree) {
			headTree = tree
			if in, ierr := checkrun.LoadInputs(e.Git(wt), wt, tree); ierr == nil {
				headInputs = in
			}
		}
	}
	for _, s := range steps {
		started := e.Now()
		appendLog(logPath, fmt.Sprintf("=== [%s] %s ===\n$ %s\n", model.PyTime(model.FormatTime(started)), s.Name, s.Run))
		env := append([]string(nil), e.Env...)
		env = proc.Setenv(env, "GTRAIN_BISECT", "1")
		env = proc.Setenv(env, "GTRAIN_FAIL_FAST", "1")
		if t.BaseSHA != "" {
			env = proc.Setenv(env, "GTRAIN_BASE_SHA", t.BaseSHA)
		}
		if e.Policy != nil {
			for k, v := range e.Policy.Checks.Env {
				env = proc.Setenv(env, k, v)
			}
		}
		for k, v := range s.Env {
			env = proc.Setenv(env, k, v)
		}
		startOff := fileSize(logPath)
		r, err := e.runStep(s, proc.Cmd{Shell: s.Run, Dir: wt, Env: env, LogPath: logPath, Timeout: e.stepTimeout(s, timeout)}, say, tag)
		switch {
		case err != nil:
			appendLog(logPath, fmt.Sprintf("[could not run: %v]\n\n", err))
			return checkResult{outcome: Undecided, log: logPath, why: fmt.Sprintf("step %s could not run: %v", s.Name, err)}, nil
		case r.TimedOut || r.Canceled:
			say("  [FAIL] %s (%.1fs, %s)%s\n", s.Name, r.Elapsed.Seconds(), stopped(r), tag)
			appendLog(logPath, fmt.Sprintf("[%s after %.1fs]\n\n", stopped(r), r.Elapsed.Seconds()))
			return checkResult{outcome: Undecided, log: logPath, why: fmt.Sprintf("step %s %s", s.Name, stopped(r))}, nil
		case r.Code != 0:
			if checkrun.HasInnerTimeout(readLogSince(logPath, startOff)) {
				say("  [FAIL] %s (%.1fs, inner test timeout)%s\n", s.Name, r.Elapsed.Seconds(), tag)
				appendLog(logPath, fmt.Sprintf("[inner test timeout after %.1fs; exit=%d]\n\n", r.Elapsed.Seconds(), r.Code))
				return checkResult{outcome: Undecided, log: logPath, why: fmt.Sprintf("step %s hit inner test timeout", s.Name)}, nil
			}
			say("  [FAIL] %s (%.1fs)%s\n", s.Name, r.Elapsed.Seconds(), tag)
			appendLog(logPath, fmt.Sprintf("[exit=%d elapsed=%.1fs]\n\n", r.Code, r.Elapsed.Seconds()))
			failed := s
			res.outcome, res.failed = Fail, &failed
			return res, nil
		}
		say("  [OK] %s (%.1fs)%s\n", s.Name, r.Elapsed.Seconds(), tag)
		appendLog(logPath, fmt.Sprintf("[exit=0 elapsed=%.1fs]\n\n", r.Elapsed.Seconds()))
		if head && cmd == "" && e.Receipts != nil && headTree != "" && timeout <= 0 {
			inputKey := ""
			if headInputs != nil {
				if k, reusable, kerr := headInputs.Key(s); kerr == nil && reusable {
					inputKey = k
				}
			}
			actor := model.ActorSystem
			if a, _ := proc.Getenv(e.Env, "TRAIN_AS"); strings.TrimSpace(a) != "" {
				actor = strings.TrimSpace(a)
			}
			finished := e.Now()
			rc := &model.Receipt{
				Kind:     model.ReceiptCheck,
				Check:    s.Name,
				DefHash:  s.DefHash,
				Content:  headTree,
				InputKey: inputKey,
				Commit:   sha,
				Subject:  model.TrainSubject(t.Branch),
				Level:    model.LevelTrain,
				Result:   model.PASS,
				ExitCode: 0,
				Origin:   "local",
				Actor:    actor,
				Started:  started.UTC().Format(time.RFC3339Nano),
				Finished: finished.UTC().Format(time.RFC3339Nano),
				Elapsed:  r.Elapsed.Seconds(),
				Log:      logPath,
			}
			_ = e.Receipts.Put(rc)
		}
	}
	return res, nil
}

// runStep runs one step's command under the step's machine-wide slot, as
// `check` does: a bisect probe of a load-sensitive step counts against the
// same cap, waits while every place is busy, and does not start when the
// slot cannot be taken.
func (e *Env) runStep(s plan.Step, c proc.Cmd, say func(format string, args ...any), tag string) (proc.Result, error) {
	if s.Slot != nil {
		held, err := checkrun.HoldSlot(e.ctx(), e.SlotDir, s.Slot, func() {
			say("  [WAIT] %s — all %d '%s' slot(s) on this machine are busy%s\n", s.Name, s.Slot.Max, s.Slot.Name, tag)
		})
		if err != nil {
			return proc.Result{}, fmt.Errorf("take a '%s' slot: %w", s.Slot.Name, err)
		}
		defer checkrun.DropSlot(held)
		c.Hold = []*os.File{held}
	}
	return proc.Run(e.ctx(), c)
}

func stopped(r proc.Result) string {
	if r.TimedOut {
		return "timed out"
	}
	return "canceled"
}

func (e *Env) stepTimeout(s plan.Step, flag time.Duration) time.Duration {
	switch {
	case flag > 0:
		return flag
	case s.Timeout > 0:
		return s.Timeout
	case e.Policy != nil && e.Policy.Checks.Timeout > 0:
		return e.Policy.Checks.Timeout.D()
	}
	return policy.DefaultCheckTimeout
}

var unsafeLabel = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

func logName(label string, now time.Time) string {
	return unsafeLabel.ReplaceAllString(label, "_") + "-" + now.Format("20060102-150405.000") + ".log"
}

func appendLog(path, text string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(text)
}

func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
}

func readLogSince(path string, offset int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return ""
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return string(data)
}

// throwaway: a locked, detached checkout of sha at
// the stable path (Go keys its build cache on the path) unless a live
// process holds it, then a one-off path; removed by cleanup.
func (e *Env) throwaway(sha, stable string) (string, func(), error) {
	g := e.git()
	if err := os.MkdirAll(e.WorktreeBase, 0o755); err != nil {
		return "", nil, err
	}
	checkrun.SweepOrphans(g, e.WorktreeBase)
	var candidates []string
	sp := filepath.Join(e.WorktreeBase, stable)
	if exists(sp) && e.liveOwner(sp) == 0 && lockedByTrain(g, sp) {
		_ = g.WorktreeRemove(sp, 2)
		_ = g.WorktreePrune()
	}
	if !exists(sp) {
		candidates = append(candidates, sp)
	}
	oneOff := ""
	for ms := e.Now().UnixMilli(); ; ms++ { // two probes of one round may ask in the same millisecond
		if oneOff = filepath.Join(e.WorktreeBase, fmt.Sprintf(".train-ops-%d-%d", os.Getpid(), ms)); !exists(oneOff) {
			break
		}
	}
	candidates = append(candidates, oneOff)
	// A canceled bisect still takes its checkouts away: the removal runs
	// under git's own timeout, not the context that was just canceled.
	rm := *g
	rm.Ctx = context.Background()
	discard := func(wt string) {
		if err := rm.WorktreeRemove(wt, 2); err != nil && exists(wt) {
			e.printf("  warning: could not remove the throwaway worktree %s: %s\n", wt, gitMsg(err))
		}
		_ = rm.WorktreePrune()
	}
	var lastErr error
	for _, wt := range candidates {
		lastErr = g.WorktreeAdd(wt, sha, gitx.WorktreeAddOptions{Detach: true, LockReason: lockReason()})
		if lastErr == nil {
			return wt, func() { discard(wt) }, nil
		}
		// git may have made the checkout before the add was cut off (a
		// cancel). The path was free when this call asked for it, so a
		// worktree there under this process's lock is this call's.
		if lockedByMe(&rm, wt) {
			discard(wt)
		}
		if e.ctx().Err() != nil {
			break
		}
	}
	return "", nil, Failf("could not create a throwaway worktree for %s: %s", sha, gitMsg(lastErr))
}

// lockedByMe reports whether wt is a worktree locked by this process.
func lockedByMe(g *gitx.Git, wt string) bool {
	list, err := g.WorktreeList()
	if err != nil {
		return false
	}
	for _, w := range list {
		if samePath(w.Path, wt) {
			return w.Locked && w.Reason == lockReason()
		}
	}
	return false
}

// lockedByTrain reports whether wt is a worktree locked by train (a
// running process, or a paused replay).
func lockedByTrain(g *gitx.Git, wt string) bool {
	list, err := g.WorktreeList()
	if err != nil {
		return false
	}
	for _, w := range list {
		if samePath(w.Path, wt) {
			return w.Locked && strings.HasPrefix(w.Reason, "train ")
		}
	}
	return false
}

var digits = regexp.MustCompile(`[0-9]+`)

// namedIn reports whether a plan step's name is one of names up to the
// numbers in it. It is the fallback when no step matches exactly: a name
// with a count ({n} in the policy, e.g. "targeted packages (3)") changes
// with the changes up to each bisect probe.
func namedIn(names []string, name string) bool {
	norm := digits.ReplaceAllString(name, "#")
	for _, n := range names {
		if n == name || digits.ReplaceAllString(n, "#") == norm {
			return true
		}
	}
	return false
}
