package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/checkrun"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/state"
)

// Unit and train checks share the same command.

const checkActiveTrain = "__ACTIVE__"

// checkReviewRunningMax is the age limit for a running review: a background review
// older than this is not "still running".
const checkReviewRunningMax = 30 * time.Minute

// Integration seams: services of other units the check command calls. Each
// stays nil until its owner sets it from an init() in its own cmd_*.go;
// nil skips that step.
var (
	// checkStartReview starts the L1 review of head alongside a unit check
	// and returns the line to print ("" when it did not start).
	// It applies TRAIN_AUTO_REVIEW and the skip rules itself. Not called with
	// --no-review or for a dirty tree.
	checkStartReview func(c *Ctx, u *state.Unit, worktree, head string) (string, error)
	// checkRestackStale replays a stale stacked train onto its parent before
	// its check and prints what it does. Called when the train has a
	// stale_reason, unless --no-restack or TRAIN_AUTO_RESTACK=0.
	checkRestackStale func(c *Ctx, t *state.Train) error
	// checkNarrowDeps narrows a unit's positional dependencies after a clean
	// unit check against its target train and returns the kept and dropped
	// units, or errCheckUnitMoved when the unit is no longer u at head.

	checkNarrowDeps func(c *Ctx, u *state.Unit, head string) (kept, dropped []string, err error)
)

// errCheckUnitMoved: the unit's registration, target train or branch head
// changed while its check ran, so the check's result must not narrow it.
var errCheckUnitMoved = errors.New("unit moved while the check ran")

func init() {
	register(Command{
		Name:    "check",
		Group:   GroupGate,
		Summary: "run the unit or train check plan and record receipts",
		Spec: Spec{
			Flags: []Flag{
				{Name: "train", Kind: Optional, Const: checkActiveTrain, Metavar: "NAME", Help: "Run integration checks on the active (or named) train"},
				{Name: "cmd", Kind: Value, Metavar: "CMD", Help: "Override check shell command"},
				{Name: "allow-dirty", Kind: Bool, Help: "Allow uncommitted files during local unit iteration (the run is never recorded as passing)"},
				{Name: "fresh", Kind: Bool, Help: "Run every step, including ones that already passed and whose inputs did not change"},
				{Name: "allow-overlap", Kind: Bool, Help: "Check the unit even though it changes files an earlier open unit also changes"},
				{Name: "fail-fast", Kind: Bool, Help: "With --train: stop at the first failing step instead of running them all and reporting every failure"},
				{Name: "no-review", Kind: Bool, Help: "Do not start the L1 review alongside this check (or set TRAIN_AUTO_REVIEW=0)"},
				{Name: "wait", Kind: Bool, Help: "Wait for the alongside background L1 review to finish before returning"},
				{Name: "no-restack", Kind: Bool, Help: "With --train: check a stale stacked train as it is instead of replaying it onto its parent first (or set TRAIN_AUTO_RESTACK=0)"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "Time limit of every step, e.g. 20m (default: the step's, else the policy's checks.timeout)"},
			},
			Positionals: []Positional{{Name: "unit", Nargs: Opt, Help: "Unit name (defaults to current worktree)"}},
		},
		Run: runCheck,
	})
}

func runCheck(c *Ctx) error {
	timeout, err := c.Args.Duration("timeout", 0)
	if err != nil {
		return err
	}
	if c.Args.Has("train") {
		return checkTrain(c, timeout)
	}
	return checkUnit(c, timeout)
}

// checkOut is where human-readable lines go: stdout, or stderr with --json.
func checkOut(c *Ctx) io.Writer {
	if c.JSON {
		return c.Stderr
	}
	return c.Stdout
}

func checkUnitArg(c *Ctx, st *state.State, name string) (*state.Unit, error) {
	if name != "" {
		u := st.Units[name]
		if u == nil {
			return nil, Failf("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", name, c.Prog, c.Prog)
		}
		return u, nil
	}
	if u := c.UnitHere(st); u != nil {
		return u, nil
	}
	return nil, Failf("specify <unit> or run inside a registered unit worktree")
}

// checkPolicy loads the policy of the checkout being checked (its own
// .train/policy, so a unit's policy change is what its check runs).
func checkPolicy(c *Ctx, dir string) (*policy.Policy, error) {
	pol, err := policy.Load(dir, c.Ledger.Dir, false)
	if err != nil {
		return nil, err
	}
	for _, w := range pol.Warnings {
		c.Eprintf("  warning: %s\n", w)
	}
	return pol, nil
}

// checkPlan is the merged, resolved plan of the checkout at dir, or the
// single `--cmd` step.
func checkPlan(c *Ctx, pol *policy.Policy, dir string, files []string, level, override string) ([]plan.Step, error) {
	if override != "" {
		s := plan.Step{Name: plan.NameOverride, Run: override, Level: level, Exclusive: true, Reuse: policy.ReuseNone,
			Timeout: pol.Checks.Timeout.D(), Env: pol.Checks.Env, Origin: plan.OriginOverride}
		s.DefHash = s.Hash()
		return []plan.Step{s}, nil
	}
	steps, err := c.Plan(dir, files, level)
	if err != nil {
		return nil, err
	}
	return plan.Resolve(steps, dir, files)
}

// unitCheckHook is how `run` checks its worker's commits: the check is of
// Head only, and OnStart gets each step's process group.
type unitCheckHook struct {
	Head    string
	OnStart func(pgid int)
}

func checkEnv(c *Ctx) checkrun.Env {
	return checkEnvWithBase(c, "")
}

func checkEnvWithBase(c *Ctx, baseSHA string) checkrun.Env {
	envSlice := c.Env
	if baseSHA != "" {
		envSlice = append(append([]string(nil), c.Env...), "GTRAIN_BASE_SHA="+baseSHA)
	}
	env := checkrun.Env{
		Context: c.Context, Env: envSlice, Home: c.Home, Out: checkOut(c), LogsDir: c.Ledger.LogsDir(),
		Receipts: c.Ledger.Receipts(), Actor: c.Identity.Actor(), Now: c.Now, SlotDir: c.opts.SlotDir,
	}
	if c.unitCheck != nil {
		env.OnStart = c.unitCheck.OnStart
	}
	return env
}

// checkJSON is the --json output: the recorded event's payload.
type checkJSON struct {
	Subject model.Subject `json:"subject"`
	Content string        `json:"content"`
	model.CheckFinished
	Excerpt string `json:"excerpt,omitempty"`
}

func checkUnit(c *Ctx, timeout time.Duration) error {
	out := checkOut(c)
	st, err := c.State()
	if err != nil {
		return err
	}
	u, err := checkUnitArg(c, st, c.Args.String("unit"))
	if err != nil {
		return err
	}
	subj := model.UnitSubject(u.Name)
	if err := c.RequireGo(subj, u.Owner); err != nil {
		return err
	}
	wt := u.Worktree
	if _, err := os.Stat(wt); wt == "" || err != nil {
		return Failf("unit worktree missing: %s", wt)
	}
	g := c.GitAt(wt)
	status, err := g.StatusPorcelain()
	if err != nil {
		return err
	}
	dirty, allowDirty := status != "", c.Args.Bool("allow-dirty")
	if dirty && !allowDirty {
		return Failf("worktree %s has uncommitted files; commit or clean before `%s check`:\n%s", wt, c.Prog, status)
	}
	head, err := g.RevParse("HEAD")
	if err != nil {
		return Failf("cannot resolve git commit ref: HEAD")
	}
	if h := c.unitCheck; h != nil && h.Head != "" && head != h.Head {
		return Failf("unit '%s' moved from %s to %s before its check; check it with `%s check %s`", u.Name, checkrun.Short(h.Head), checkrun.Short(head), c.Prog, u.Name)
	}
	issues, err := checkrun.Hygiene(g, u.ForkPoint, head)
	if err != nil {
		return err
	}
	if len(issues) > 0 {
		for _, e := range issues {
			c.Eprintf("  [FAIL] commit hygiene: %s\n", e)
		}
		return Failf("commit hygiene gate failed")
	}
	files, err := g.DiffNames(u.ForkPoint, head, true)
	if err != nil {
		return err
	}
	if shared := sharedWithEarlier(c, st, u, files); len(shared) > 0 && !c.Args.Bool("allow-overlap") {
		return &overlapError{Failf("unit '%s' changes files that earlier open unit(s) also change: %s\n"+
			"Board those first and then `%s rebase %s`, or make the change in their worktree; pass --allow-overlap when both edits are meant to land as they are.",
			u.Name, strings.Join(shared, "; "), c.Prog, u.Name)}
	}
	pol, err := checkPolicy(c, wt)
	if err != nil {
		return err
	}
	cmd := c.Args.String("cmd")
	steps, err := checkPlan(c, pol, wt, files, model.LevelUnit, cmd)
	if err != nil {
		return err
	}
	var left []review.Unrunnable
	if cmd == "" {
		// A blocker fixed with a repro case keeps running as a regression
		// check (the unit gate requires these receipts too).
		var regressions []plan.Step
		regressions, left = review.Regressions(st, u.Name)
		steps = append(steps, regressions...)
	}
	fmt.Fprintf(out, "Checking unit '%s' @ %s (%d changed files, %d steps)...\n", u.Name, checkrun.Short(head), len(files), len(steps))
	for _, l := range left {
		fmt.Fprintf(out, "  [NOTE] %s not run: %q is not a command here, so its repro cannot run: %s\n", l.Name, l.Word, l.Run)
	}
	var onBeforeShared func()
	if !c.Args.Bool("no-review") && !dirty && checkStartReview != nil {
		onBeforeShared = func() {
			line, rerr := checkStartReview(c, u, wt, head)
			if rerr != nil {
				c.Eprintf("  warning: L1 review not started: %v\n", rerr)
			} else if line != "" {
				fmt.Fprintln(out, line)
			}
		}
	}
	headTree, err := g.Tree(head)
	content := headTree
	if err == nil && dirty {
		content, err = checkrun.WorktreeTree(g)
	}
	if err != nil {
		return err
	}
	res, err := checkrun.Execute(checkEnvWithBase(c, u.ForkPoint), checkrun.Run{
		Label: "unit-" + u.Name, Dir: wt, Git: g, Steps: steps, Subject: subj, Level: model.LevelUnit,
		Commit: head, Content: content, AllowDirty: allowDirty, Reuse: !c.Args.Bool("fresh"), Timeout: timeout,
		OnBeforeShared: onBeforeShared,
	})
	if err != nil {
		return err
	}
	if res.Interrupted {
		return Failf("check interrupted; nothing recorded (log: %s)", res.Log)
	}
	payload := model.CheckFinished{
		Level: model.LevelUnit, SHA: head, OK: res.OK, Dirty: allowDirty, Custom: cmd != "", Fresh: c.Args.Bool("fresh"),
		Steps: res.CheckSteps(), LogPath: res.Log, AddScopes: pol.Scopes.Infer(files),
	}
	ev := model.MustNew(subj, payload)
	ev.Content = content
	cm, err := c.Commit(ev)
	if err != nil {
		return err
	}
	var kept, dropped []string
	moved := false
	if !dirty && checkNarrowDeps != nil && u.TargetTrain != "" && st.Train(u.TargetTrain) != nil {
		var nerr error
		kept, dropped, nerr = checkNarrowDeps(c, u, head)
		switch {
		case errors.Is(nerr, errCheckUnitMoved):
			moved = true
		case nerr != nil:
			c.Eprintf("  warning: dependencies not narrowed: %v\n", nerr)
		}
	}

	fmt.Fprintf(out, "Full log: %s\n", res.Log)
	if moved {
		fmt.Fprintf(out, "Dependencies: narrowing skipped because unit '%s' moved while this check ran.\n", u.Name)
	} else if len(dropped) > 0 {
		k := strings.Join(kept, ", ")
		if k == "" {
			k = "none"
		}
		fmt.Fprintf(out, "Dependencies: built on %s. Forked above %s without editing what they changed, so it no longer waits on them.\n", k, strings.Join(dropped, ", "))
	}
	if !res.OK {
		if cancelBackgroundReview(c, u.Name, head, "unit check failed") {
			c.Eprintf("  canceled alongside L1 review of %s because unit check failed.\n", checkrun.Short(head))
		}
	}
	reviewState := cm.State
	if res.OK && c.Args.Bool("wait") {
		if latest, werr := waitBackgroundReview(c, u.Name, head, timeout); werr != nil {
			c.Eprintf("  warning: %v\n", werr)
		} else {
			reviewState = latest
		}
	}
	checkReviewLines(c, out, reviewState, u.Name, head, headTree)
	if c.JSON {
		j := checkJSON{Subject: subj, Content: content, CheckFinished: payload}
		if !res.OK {
			j.Excerpt = res.Excerpt
		}
		if err := c.PrintJSON(j); err != nil {
			return err
		}
	}
	if !res.OK {
		c.Eprintf("\n--- Failure Excerpt ---\n%s\n-----------------------\n", res.Excerpt)
		return Exit(model.ExitFail)
	}
	fmt.Fprintf(out, "Unit '%s' check PASSED @ %s\n", u.Name, checkrun.Short(head))
	return nil
}

// checkReviewLines reports the gate result for head's tree or a review in flight.
func checkReviewLines(c *Ctx, out io.Writer, st *state.State, unit, head, content string) {
	u := st.Units[unit]
	if u == nil {
		return
	}
	short := checkrun.Short(head)
	scouting := rvScouting(c)
	if rev := st.DecidedReview(unit, content, scouting); rev != nil {
		if st.L1Status(unit, content, scouting) == model.PASS {
			if rev.Verdict == model.VerdictBlock {
				fmt.Fprintf(out, "L1 review of %s: PASS. Findings recorded as suggestions (%d) do not block the gate. Full report: %s\n", short, len(rev.Findings), rev.ReportPath)
			} else {
				fmt.Fprintf(out, "L1 review of %s: PASS (%s)\n", short, rev.Reviewer)
			}
			return
		}
		fmt.Fprintf(out, "L1 review of %s: BLOCK\n", short)
		for _, f := range st.OpenBlockers(unit) {
			fmt.Fprintf(out, "  %s %s — %s\n", f.P, f.Where, f.Title)
		}
		fmt.Fprintf(out, "  full report: %s\n  Run `%s` to fix the blockers and review again automatically.\n", rev.ReportPath, c.Remedy("run", unit))
		return
	}
	job := u.ReviewRunning
	if job == nil || job.SHA != head {
		return
	}
	at, err := time.Parse(time.RFC3339, job.At)
	if err != nil || c.Now().Sub(at) >= checkReviewRunningMax || !checkrun.PIDAlive(job.PID) {
		return
	}
	fmt.Fprintf(out, "L1 review of %s is still running; `%s status` shows the result (log: %s)\n", short, c.Prog, job.Log)
}

func checkTrain(c *Ctx, timeout time.Duration) error {
	out := checkOut(c)
	explicit := c.Args.String("train")
	if explicit == checkActiveTrain {
		explicit = ""
	}
	st, err := c.State()
	if err != nil {
		return err
	}
	t, err := c.ResolveTrain(st, explicit)
	if err != nil {
		return err
	}
	subj := model.TrainSubject(t.Branch)
	if err := c.RequireGo(subj, t.Owner); err != nil {
		return err
	}
	// A stacked train is replayed when the ledger marked it stale or its
	// parent moved underneath it (the seam re-reads git).
	if v, _ := proc.Getenv(c.Env, "TRAIN_AUTO_RESTACK"); (t.StaleReason != "" || t.ParentTrain != "") && !c.Args.Bool("no-restack") && v != "0" && checkRestackStale != nil {
		if err := checkRestackStale(c, t); err != nil {
			return err
		}
		if st, err = c.State(); err != nil {
			return err
		}
		if t, err = c.ResolveTrain(st, t.Branch); err != nil {
			return err
		}
	}
	sha, err := c.Git().RevParse(t.Branch)
	if err != nil {
		return Failf("cannot resolve git commit ref: %s", t.Branch)
	}
	slug := strings.ReplaceAll(t.Short(), "/", "-")
	wt, cleanup, err := checkrun.Ephemeral(c.Git(), c.WorktreeBase(), sha, "_check-"+slug, c.Now())
	if err != nil {
		return Failf("%v", err)
	}
	defer cleanup()
	g := c.GitAt(wt)
	pol, err := checkPolicy(c, wt)
	if err != nil {
		return err
	}
	for _, p := range pol.Checks.Prepare {
		res, err := proc.Run(c.Context, proc.Cmd{Shell: p, Dir: wt, Env: c.Env, Timeout: pol.Checks.Timeout.D()})
		if err != nil {
			c.Eprintf("  warning: prepare `%s`: %v\n", p, err)
		} else if !res.OK() {
			c.Eprintf("  warning: prepare `%s` failed (exit %d)\n", p, res.Code)
		}
	}
	files, err := g.DiffNames(t.BaseSHA, sha, true)
	if err != nil {
		return err
	}
	cmd := c.Args.String("cmd")
	steps, err := checkPlan(c, pol, wt, files, model.LevelTrain, cmd)
	if err != nil {
		return err
	}
	if len(steps) == 0 {
		return Failf("no check plan for this repository; pass `--cmd '<command>'`")
	}
	fmt.Fprintf(out, "Checking train '%s' @ %s (%d changed files, %d steps)...\n", t.Branch, checkrun.Short(sha), len(files), len(steps))
	content, err := g.Tree(sha)
	if err != nil {
		return err
	}
	res, err := checkrun.Execute(checkEnvWithBase(c, t.BaseSHA), checkrun.Run{
		Label: "train-" + t.Short(), Dir: wt, Git: g, Steps: steps, Subject: subj, Level: model.LevelTrain,
		Commit: sha, Content: content, Reuse: !c.Args.Bool("fresh") && cmd == "", Timeout: timeout,
		// The train check is the expensive one: a run names every failing
		// step, so they are fixed together instead of one per run.
		KeepGoing: !c.Args.Bool("fail-fast"),
	})
	if err != nil {
		return err
	}
	if res.Interrupted {
		return Failf("check interrupted; nothing recorded (log: %s)", res.Log)
	}
	payload := model.CheckFinished{
		Level: model.LevelTrain, SHA: sha, OK: res.OK, Custom: cmd != "", Fresh: c.Args.Bool("fresh"),
		Steps: res.CheckSteps(), LogPath: res.Log,
	}
	ev := model.MustNew(subj, payload)
	ev.Content = content
	if _, err := c.Commit(ev); err != nil {
		return err
	}
	fmt.Fprintf(out, "Full log: %s\n", res.Log)
	if c.JSON {
		j := checkJSON{Subject: subj, Content: content, CheckFinished: payload}
		if !res.OK {
			j.Excerpt = res.Excerpt
		}
		if err := c.PrintJSON(j); err != nil {
			return err
		}
	}
	if !res.OK {
		c.Eprintf("\n--- Failure Excerpt ---\n%s\n-----------------------\n", res.Excerpt)
		fmt.Fprintf(out, "Tip: `%s bisect` finds the unit that broke integration; evict it with `%s drop <unit> --restore-worktree`.\n", c.Prog, c.Prog)
		return Exit(model.ExitFail)
	}
	fmt.Fprintf(out, "Train '%s' integration check PASSED @ %s\n", t.Branch, checkrun.Short(sha))
	return nil
}

// sharedWithEarlier lists, as "unit (file, …)", the open units spawned
// before u whose committed changes touch any of files. Only the later unit
// is stopped, so two overlapping units never block each other; a unit built
// on the other (--on) is expected to share its files.
func sharedWithEarlier(c *Ctx, st *state.State, u *state.Unit, files []string) []string {
	if len(files) == 0 {
		return nil
	}
	mine := map[string]bool{}
	for _, f := range files {
		mine[f] = true
	}
	var out []string
	for _, name := range st.UnitNames() {
		o := st.Units[name]
		if o == nil || o.Name == u.Name || o.Status != state.UnitOpen || o.Worktree == "" || o.ForkPoint == "" {
			continue
		}
		if !(o.CreatedAt < u.CreatedAt || (o.CreatedAt == u.CreatedAt && o.Name < u.Name)) {
			continue
		}
		if builtOn(st, u.Name, o.Name) || builtOn(st, o.Name, u.Name) {
			continue
		}
		if _, err := os.Stat(o.Worktree); err != nil {
			continue
		}
		theirs, err := c.GitAt(o.Worktree).DiffNames(o.ForkPoint, "HEAD", true)
		if err != nil {
			continue
		}
		var hit []string
		for _, f := range theirs {
			if mine[f] {
				hit = append(hit, f)
			}
		}
		if len(hit) > 0 {
			sort.Strings(hit)
			if len(hit) > 5 {
				hit = append(hit[:5], fmt.Sprintf("+%d more", len(hit)-5))
			}
			out = append(out, fmt.Sprintf("%s (%s)", o.Name, strings.Join(hit, ", ")))
		}
	}
	return out
}

// overlapError is check's refusal of a unit that shares files with an
// earlier one. A worker round cannot fix it, so `run` stops on it.
type overlapError struct{ error }

func (e *overlapError) Unwrap() error { return e.error }

// builtOn reports whether unit was spawned on base, directly or through
// other units (--on).
func builtOn(st *state.State, unit, base string) bool {
	seen := map[string]bool{}
	var walk func(string) bool
	walk = func(name string) bool {
		if seen[name] {
			return false
		}
		seen[name] = true
		u := st.Units[name]
		if u == nil {
			return false
		}
		for _, d := range u.DepsNamed {
			if d == base || walk(d) {
				return true
			}
		}
		return false
	}
	return walk(unit)
}
