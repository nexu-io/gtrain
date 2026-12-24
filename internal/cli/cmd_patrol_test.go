package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

type patrolEnv struct {
	t        *testing.T
	r        *testutil.Repo
	forge    *forge.Fake
	runner   runner.Runner
	extraEnv []string
	now      time.Time
}

func newPatrolEnv(t *testing.T, at time.Time) *patrolEnv {
	t.Helper()
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): add policy")
	r.Git("push", "-q", "origin", "main")
	return &patrolEnv{t: t, r: r, forge: forge.NewFake(forge.Forgejo), now: at}
}

func (p *patrolEnv) run(args ...string) (int, string, string) {
	p.t.Helper()
	var stdout, stderr bytes.Buffer
	envArgs := append([]string{"TRAIN_AS=agent:patrol-cron0001", "TRAIN_AUTO_REVIEW=0"}, p.extraEnv...)
	code := Main(Options{
		Prog:   "gtrain",
		Dir:    p.r.Root,
		Env:    p.r.Env(envArgs...),
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
		Now:    func() time.Time { return p.now },
		Forge:  p.forge,
		Runner: p.runner,
		Sink:   &sink.Fake{},
	}, args)
	return code, stdout.String(), stderr.String()
}

func (p *patrolEnv) must(args ...string) string {
	p.t.Helper()
	code, out, errOut := p.run(args...)
	if code != 0 {
		p.t.Fatalf("%v: exit %d\nstdout:\n%s\nstderr:\n%s", args, code, out, errOut)
	}
	return out
}

func (p *patrolEnv) state() *state.State {
	p.t.Helper()
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		p.t.Fatal(err)
	}
	st, err := l.State()
	if err != nil {
		p.t.Fatal(err)
	}
	return st
}

// makeReadyUnit spawns a unit, adds one commit, passes check and records L1 pass.
func (p *patrolEnv) makeReadyUnit(name, file string) {
	p.t.Helper()
	p.must("spawn", name, "--scope", name)
	wt := filepath.Join(p.r.WorktreeBase(), name)
	head := p.r.Commit(wt, map[string]string{file: name + "\n"}, "feat("+name+"): add "+name)
	p.must("check", name, "--no-review")
	p.must("review", name, "--record", "pass", "--reviewer", "opus", "--reviewed-sha", head, "--summary", "ok")
}

func TestPatrolCutoffRetiresExpiredEmptyTrain(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.must("start")
	// Before 12:00: reports collecting with countdown.
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "collecting train/main-1119-08") || !strings.Contains(out, "closes 12:00") {
		t.Fatalf("before cutoff:\n%s", out)
	}

	// Past 12:00 with --dry-run: does not retire.
	p.now = time.Date(2026, 11, 19, 12, 1, 0, 0, time.Local)
	out = p.must("patrol", "--cutoff", "--dry-run")
	if !strings.Contains(out, "expired-empty train/main-1119-08") {
		t.Fatalf("dry-run expired empty:\n%s", out)
	}
	if st := p.state(); st.Trains["train/main-1119-08"].Status != state.TrainAssembling {
		t.Fatalf("dry-run mutated status: %s", st.Trains["train/main-1119-08"].Status)
	}

	// Past 12:00 with --cutoff: retires the empty train.
	out = p.must("patrol", "--cutoff")
	if !strings.Contains(out, "retired-empty train/main-1119-08") {
		t.Fatalf("cutoff expired empty:\n%s", out)
	}
	if st := p.state(); st.Trains["train/main-1119-08"].Status != state.TrainRetired {
		t.Fatalf("status = %s, want retired", st.Trains["train/main-1119-08"].Status)
	}
}

func TestPatrolCutoffSealsChecksCouplesAndDispatches(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")

	// Advance past 12:00 cutoff -> patrol --cutoff seals, runs check --train,
	// single-unit coupling auto-passes, and dispatches PR #1.
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "sealed train/main-1119-08") || !strings.Contains(out, "dispatched train/main-1119-08 (PR #1)") {
		t.Fatalf("patrol cutoff:\n%s", out)
	}
	tr := p.state().Trains["train/main-1119-08"]
	if tr.Status != state.TrainDispatched || tr.PR.Number != 1 || tr.SealReason != "schedule" {
		t.Fatalf("train after cutoff: status=%s pr=%+v seal_reason=%q", tr.Status, tr.PR, tr.SealReason)
	}
}

// An L2 review that blocked the head of a sealed train is not run again on
// the same content: patrol says what blocks until the train changes.
func TestPatrolDoesNotReviewABlockedHeadAgain(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin") // no reviewer CLI: a regression must not reach a real one
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")
	p.makeReadyUnit("u2", "b.txt")
	p.must("board", "u2")
	const train = "train/main-1119-08"
	if code, _, errOut := p.run("coupling", "--train", train, "--record", "block", "--reviewer", "opus", "--summary", "u1 and u2 race"); code != 1 {
		t.Fatalf("record block: exit %d\n%s", code, errOut)
	}
	reviews := func() (n int) {
		l, err := ledger.Open(p.r.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		evs, err := l.Read()
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			if strings.HasPrefix(ev.Type, "review.") && ev.Subject.Name == train {
				n++
			}
		}
		return n
	}
	before := reviews()

	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	for i := 0; i < 2; i++ {
		out := p.must("patrol", "--cutoff")
		if !strings.Contains(out, "cutoff-blocked "+train+": L2 coupling blocked at this head: u1 and u2 race; fix or drop a unit (report: ") ||
			strings.Contains(out, "L2 coupling failed") || strings.Contains(out, "dispatched") {
			t.Fatalf("patrol %d:\n%s", i, out)
		}
	}
	if after := reviews(); after != before {
		t.Fatalf("patrol reviewed the blocked head again: %d review events, was %d", after, before)
	}

	// Once the block is answered the train goes out.
	p.must("coupling", "--train", train, "--record", "pass", "--reviewer", "opus", "--reviewed-sha", train)
	if out := p.must("patrol", "--cutoff"); !strings.Contains(out, "dispatched "+train+" (PR #1)") {
		t.Fatalf("patrol after the pass:\n%s", out)
	}
}

func TestBoardAutoRolloverAndStackedPatrolDispatchAfterParentLands(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")
	p.makeReadyUnit("u2", "b.txt")

	// Advance past 12:00 without running patrol first: boarding u2 auto-seals
	// train/main-1119-08 (schedule), stacks train/main-1119-12, and boards u2.
	p.now = time.Date(2026, 11, 19, 12, 10, 0, 0, time.Local)
	p.must("board", "u2")
	st := p.state()
	t1 := st.Trains["train/main-1119-08"]
	t2 := st.Trains["train/main-1119-12"]
	if !t1.Sealed() || t1.SealReason != "schedule" {
		t.Fatalf("t1 not schedule-sealed: %+v", t1)
	}
	if t2 == nil || t2.ParentTrain != "train/main-1119-08" || !t2.HasUnit("u2") {
		t.Fatalf("t2 not stacked with u2: %+v", t2)
	}

	// Advance past 16:00: patrol --cutoff dispatches t1 (PR #1) and seals t2
	// while keeping t2 waiting on unlanded t1.
	p.now = time.Date(2026, 11, 19, 16, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08 (PR #1)") ||
		!strings.Contains(out, "sealed train/main-1119-12") ||
		!strings.Contains(out, "waiting-parent train/main-1119-12") {
		t.Fatalf("second cutoff:\n%s", out)
	}

	// Simulate t1 landing on origin/main, then patrol --cutoff advances t2
	// automatically (restack -> check --train -> coupling -> dispatch PR #2).
	p.r.Git("checkout", "-q", "main")
	p.r.Git("merge", "-q", "--ff-only", "train/main-1119-08")
	p.r.Git("push", "-q", "origin", "main")
	p.must("land", "--train", "main-1119-08")

	out = p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-12 (PR #2)") {
		t.Fatalf("after parent landed:\n%s", out)
	}
	if tr2 := p.state().Trains["train/main-1119-12"]; tr2.Status != state.TrainDispatched || tr2.PR.Number != 2 {
		t.Fatalf("t2 after parent landed: %+v", tr2)
	}
}

func TestPatrolDoesNotAutoDispatchManuallySealedTrain(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")
	p.must("seal")

	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	p.must("patrol", "--cutoff")
	tr := p.state().Trains["train/main-1119-08"]
	if tr.Status != state.TrainAssembling || tr.PR.Number != 0 || tr.SealReason != "manual" {
		t.Fatalf("manual seal was auto-dispatched: %+v", tr)
	}
}

func TestPatrolSkipsWhenLockHeld(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	if err := os.MkdirAll(p.r.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(filepath.Join(p.r.StateDir, "patrol.lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "already running") {
		t.Fatalf("expected busy skip, got %q", out)
	}
}

func TestPatrolAutoBoardsReadyUnitsBeforeCutoff(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	// Existing collecting train (e.g. manually started for contract/sync) with an unboarded ready unit.
	p.must("start")
	p.makeReadyUnit("u1", "a.txt")
	if len(p.state().Trains["train/main-1119-08"].Units) != 0 {
		t.Fatal("fixture: u1 should not be boarded yet")
	}

	// At 12:05, patrol --cutoff auto-boards u1, seals, checks, couples, and dispatches PR #1
	// instead of retiring train/main-1119-08 as empty.
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "auto-boarded u1 onto train/main-1119-08 before cutoff") ||
		!strings.Contains(out, "dispatched train/main-1119-08 (PR #1)") {
		t.Fatalf("auto-board before cutoff:\n%s", out)
	}
	tr := p.state().Trains["train/main-1119-08"]
	if tr.Status != state.TrainDispatched || !tr.HasUnit("u1") || tr.PR.Number != 1 {
		t.Fatalf("train state after auto-board cutoff: %+v", tr)
	}
}

func TestClockTrainCreatedOnlyWhenUnitBoards(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))

	// 1. No units at all: patrol --cutoff and board --ready must NOT create a train.
	p.must("patrol", "--cutoff")
	if len(p.state().Trains) != 0 {
		t.Fatalf("patrol with no units created train(s): %v", p.state().TrainNames())
	}
	out := p.must("board", "--ready")
	if !strings.Contains(out, "No ready units to board.") || len(p.state().Trains) != 0 {
		t.Fatalf("board --ready with no units created train(s): out=%q trains=%v", out, p.state().TrainNames())
	}

	// 2. Spawning and checking an unready unit (no L1 yet) must NOT create a train.
	p.must("spawn", "u1", "--scope", "u1")
	wt1 := filepath.Join(p.r.WorktreeBase(), "u1")
	head1 := p.r.Commit(wt1, map[string]string{"a.txt": "u1\n"}, "feat(u1): a")
	p.must("check", "u1", "--no-review")
	if len(p.state().Trains) != 0 {
		t.Fatalf("spawn+check created empty train(s): %v", p.state().TrainNames())
	}

	// 3. Failed explicit `board u1` (missing L1) must NOT create any train at all.
	if code, _, _ := p.run("board", "u1"); code == 0 {
		t.Fatal("expected board u1 without L1 to fail")
	}
	if len(p.state().Trains) != 0 {
		t.Fatalf("failed board created train(s): %v", p.state().TrainNames())
	}

	// 4. Once u1 passes L1, explicit `board --ready` opens the clock train AND
	// immediately boards u1 onto it (never leaving a 0-unit clock train).
	p.must("review", "u1", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", head1, "--summary", "ok")
	out = p.must("board", "--ready")
	if !strings.Contains(out, "Boarded 'u1'") {
		t.Fatalf("expected board --ready to open and board u1:\n%s", out)
	}
	tr := p.state().Trains["train/main-1119-08"]
	if tr == nil || !tr.HasUnit("u1") || len(tr.Units) != 1 {
		t.Fatalf("expected train/main-1119-08 to hold u1 immediately: %+v", tr)
	}

	// 5. With auto_open_for_ready enabled, patrol --cutoff opens the next clock
	// train AND immediately boards ready units instead of leaving a 0-unit train.
	p2 := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p2.r.Commit(p2.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_open_for_ready: true\n",
	}, "chore(train): enable auto_open_for_ready")
	p2.r.Git("push", "-q", "origin", "main")
	p2.must("patrol", "--cutoff")
	if len(p2.state().Trains) != 0 {
		t.Fatalf("auto_open_for_ready patrol with 0 ready units created train(s): %v", p2.state().TrainNames())
	}
	p2.makeReadyUnit("u2", "b.txt")
	if len(p2.state().Trains) != 0 {
		t.Fatalf("makeReadyUnit created train before board/patrol: %v", p2.state().TrainNames())
	}
	out = p2.must("patrol", "--cutoff")
	if !strings.Contains(out, "auto-boarded u2 onto train/main-1119-08") {
		t.Fatalf("expected patrol to open and board u2 immediately:\n%s", out)
	}
	tr2 := p2.state().Trains["train/main-1119-08"]
	if tr2 == nil || !tr2.HasUnit("u2") || len(tr2.Units) != 1 {
		t.Fatalf("expected train/main-1119-08 to hold u2 immediately: %+v", tr2)
	}
}

func TestBoardReadyTopologicalOrderAndCountdown(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 30, 0, 0, time.Local))
	p.makeReadyUnit("u1", "a.txt")
	// Spawn u2 depending on u1.
	p.must("spawn", "u2", "--scope", "u2", "--on", "u1", "--spec", "depends on u1")
	wt2 := filepath.Join(p.r.WorktreeBase(), "u2")
	h2 := p.r.Commit(wt2, map[string]string{"b.txt": "u2\n"}, "feat(u2): b")
	p.must("check", "u2", "--no-review")
	p.must("review", "u2", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", h2, "--summary", "ok")

	out := p.must("board", "--ready")
	if !strings.Contains(out, "Boarded 'u1'") || !strings.Contains(out, "Boarded 'u2'") || !strings.Contains(out, "closes 12:00 in 2h30m") {
		t.Fatalf("board --ready output:\n%s", out)
	}
	tr := p.state().Trains["train/main-1119-08"]
	if len(tr.Units) != 2 || tr.Units[0].Name != "u1" || tr.Units[1].Name != "u2" {
		t.Fatalf("boarded order: %+v", tr.Units)
	}
}

func TestPatrolAlertDeduplication(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	// Configure an alert_cmd that appends a line per alert firing.
	logFile := filepath.Join(t.TempDir(), "alerts.log")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: fail, run: 'false'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  alert_cmd: 'cat >> " + logFile + "; echo --- >> " + logFile + "'\n",
	}, "chore(train): failing train check with alert_cmd")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")

	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	p.must("patrol", "--cutoff")
	b1, err := os.ReadFile(logFile)
	if err != nil || strings.Count(string(b1), "---") != 1 {
		t.Fatalf("first alert should fire once: err=%v content=%q", err, string(b1))
	}

	// 20m later, identical blocker: deduplicated (still 1 alert).
	p.now = time.Date(2026, 11, 19, 12, 25, 0, 0, time.Local)
	p.must("patrol", "--cutoff")
	b2, _ := os.ReadFile(logFile)
	if strings.Count(string(b2), "---") != 1 {
		t.Fatalf("duplicate alert fired within 1h: %q", string(b2))
	}

	// 65m later, still blocked: re-alerts.
	p.now = time.Date(2026, 11, 19, 13, 10, 0, 0, time.Local)
	p.must("patrol", "--cutoff")
	b3, _ := os.ReadFile(logFile)
	if strings.Count(string(b3), "---") != 2 {
		t.Fatalf("expected second alert after 1h: %q", string(b3))
	}
}

// A schedule-sealed train whose check fails is bisected on the failing
// step, the alert names the unit to evict, and the next patrol does not
// check the same tip again.
func TestPatrolBisectsAFailingTrainCheck(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\n    - {name: no b, run: '! test -f b.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_evict_failed_check: false\n",
	}, "chore(train): fail the train check on b.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}, {"u3", "c.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}

	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	want := "cutoff-blocked train/main-1119-08: train check failed at 'no b'; bisect blames unit `u2`; evict it with `gtrain drop u2 --restore-worktree`"
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, want) {
		t.Fatalf("first patrol:\n%s", out)
	}
	checks := len(p.state().TrainChecks)

	out = p.must("patrol", "--cutoff")
	if !strings.Contains(out, want) {
		t.Fatalf("second patrol:\n%s", out)
	}
	if got := len(p.state().TrainChecks); got != checks {
		t.Fatalf("the diagnosed tip was checked again: %d train checks, want %d", got, checks)
	}
}

// A failing step that runs only for some paths is skipped, as passing, at
// the bisect probes whose changes do not reach those paths; a single-unit
// train is bisected too.
func TestPatrolBisectsAPathScopedStep(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\n    - {name: no b, run: '! test -f b.txt', paths: [b.txt]}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_evict_failed_check: false\n",
	}, "chore(train): fail the train check on b.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}, {"u3", "c.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	if out := p.must("patrol", "--cutoff"); !strings.Contains(out, "train check failed at 'no b'; bisect blames unit `u2`") {
		t.Fatalf("multi-unit patrol:\n%s", out)
	}

	q := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	q.r.Commit(q.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): fail the train check on b.txt")
	q.r.Git("push", "-q", "origin", "main")
	q.makeReadyUnit("u2", "b.txt")
	q.must("board", "u2")
	q.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	if out := q.must("patrol", "--cutoff"); !strings.Contains(out, "train check failed at 'no b'; bisect blames unit `u2`") {
		t.Fatalf("single-unit patrol:\n%s", out)
	}
}

// A step that fails in the train check but passes when bisected is a
// flake: the check runs again once; failing that way a second time at the
// same tip is reported instead of re-run every tick.
func TestPatrolReportsARepeatedFlake(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "runs")
	// Fails on its 1st, 3rd, ... run and passes on the others.
	step := "n=$(cat " + counter + " 2>/dev/null || echo 0); echo $((n+1)) > " + counter + "; [ $((n % 2)) -eq 1 ]"
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: flaky\n      run: '" + step + "'\n      reuse: none\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a flaky train step")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	// check fails (run 1), bisect's head passes (run 2): a flake, to be
	// checked once more.
	if out := p.must("patrol", "--cutoff"); !strings.Contains(out, "train check failed at 'flaky'; the failing steps pass when bisected alone: flaky or order-dependent, so the train is checked once more") {
		t.Fatalf("first patrol:\n%s", out)
	}
	// checked again: fails (run 3), bisect passes (run 4): reported.
	want := "train check failed at 'flaky'; the failing steps pass when bisected alone after a re-check at this tip"
	if out := p.must("patrol", "--cutoff"); !strings.Contains(out, want) {
		t.Fatalf("second patrol:\n%s", out)
	}
	checks := len(p.state().TrainChecks)
	if out := p.must("patrol", "--cutoff"); !strings.Contains(out, want) || len(p.state().TrainChecks) != checks {
		t.Fatalf("third patrol re-checked (%d -> %d):\n%s", checks, len(p.state().TrainChecks), out)
	}
}

// A train check names every failing step, and patrol bisects each one on
// its own: two failures with different culprits are both attributed in
// one patrol.
func TestPatrolBisectsEveryFailedStep(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\n    - {name: ok, run: 'true'}\n    - {name: no c, run: '! test -f c.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_evict_failed_check: false\n",
	}, "chore(train): fail the train check on b.txt and on c.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}, {"u3", "c.txt"}, {"u4", "d.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	want := "cutoff-blocked train/main-1119-08: train check failed at 'no b', 'no c'; " +
		"'no b': bisect blames unit `u2`; evict it with `gtrain drop u2 --restore-worktree`; " +
		"'no c': bisect blames unit `u3`; evict it with `gtrain drop u3 --restore-worktree`"
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, want) {
		t.Fatalf("first patrol:\n%s", out)
	}
	st := p.state()
	checks := len(st.TrainChecks)
	if out = p.must("patrol", "--cutoff"); !strings.Contains(out, want) || len(p.state().TrainChecks) != checks {
		t.Fatalf("second patrol re-checked or lost a culprit (%d -> %d):\n%s", checks, len(p.state().TrainChecks), out)
	}
}

// While one patrol process advances a sealed train, the next one still
// seals and reports, starts no second advance, and leaves the alert state
// of the first alone.
func TestPatrolSealsWhileAnotherAdvances(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")
	lf, err := os.OpenFile(filepath.Join(p.r.StateDir, "patrol-advance.lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	// What the advancing process last alerted about its train.
	alertState := filepath.Join(p.r.StateDir, "patrol-advance-alert.last")
	if err := os.WriteFile(alertState, []byte("sig 2026-11-19T20:00:00Z\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff", "--merge")
	if !strings.Contains(out, "sealed train/main-1119-08") || !strings.Contains(out, "advancing: another patrol process") {
		t.Fatalf("patrol beside a running advance:\n%s", out)
	}
	st := p.state()
	if tr := st.Trains["train/main-1119-08"]; !tr.Sealed() || tr.Status != state.TrainAssembling || tr.PR.Number != 0 || len(st.TrainChecks) != 0 {
		t.Fatalf("the train was advanced a second time: %+v (%d train checks)", tr, len(st.TrainChecks))
	}
	// Nor does a patrol that was not asked to advance anything.
	p.must("patrol", "--merge")
	if data, err := os.ReadFile(alertState); err != nil || string(data) != "sig 2026-11-19T20:00:00Z\n" {
		t.Fatalf("the advancing process's alert state was touched: %q, %v", data, err)
	}

	// The advance is over: the next patrol takes the train on.
	_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
	p.must("patrol", "--cutoff", "--merge")
	if tr := p.state().Trains["train/main-1119-08"]; tr.PR.Number == 0 {
		t.Fatalf("the train was not dispatched once the advance lock was free: %+v", tr)
	}
}

// The patrol lock is free while a sealed train is advanced, so a second
// patrol is not turned away for the length of a check or a bisect.
func TestPatrolGivesItsLockBackBeforeAdvancing(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe")
	// The train check itself tries the patrol lock: free means patrol let go.
	script := filepath.Join(dir, "probe.sh")
	body := "python3 -c \"import fcntl,sys; f=open(sys.argv[1],'a'); fcntl.flock(f, fcntl.LOCK_EX|fcntl.LOCK_NB)\" " +
		filepath.Join(p.r.StateDir, "patrol.lock") + " && touch " + probe + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: lock is free, run: sh " + script + "}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): probe the patrol lock from the train check")
	p.r.Git("push", "-q", "origin", "main")
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if _, err := os.Stat(probe); err != nil {
		t.Fatalf("patrol still held patrol.lock during the train check:\n%s", out)
	}
}

// The quick part and the advance keep separate alert records: an alert of
// one is not sent again because the other's set changed or emptied.
func TestPatrolKeepsAlertRecordsPerPhase(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	logFile := filepath.Join(t.TempDir(), "alerts.log")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: fail, run: 'false'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  alert_cmd: 'cat >> " + logFile + "; echo --- >> " + logFile + "'\n",
	}, "chore(train): failing train check with alert_cmd")
	p.r.Git("push", "-q", "origin", "main")
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")

	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	p.must("patrol", "--cutoff", "--merge") // seals, checks, alerts once
	fired := func() int {
		data, _ := os.ReadFile(logFile)
		return strings.Count(string(data), "---")
	}
	if fired() != 1 {
		t.Fatalf("the blocked train should alert once, got %d", fired())
	}
	// Quick-only patrols in between (their alert set is empty) and the
	// next full one, all within the hour: nothing is sent again.
	p.now = time.Date(2026, 11, 19, 12, 10, 0, 0, time.Local)
	p.must("patrol", "--merge")
	p.now = time.Date(2026, 11, 19, 12, 15, 0, 0, time.Local)
	p.must("patrol", "--cutoff", "--merge")
	if fired() != 1 {
		t.Fatalf("an unchanged alert was sent again after a quick-only patrol: %d", fired())
	}
}

// A patrol that waited for the advance lock sees what the process before it
// did: a train that one dispatched is not checked and dispatched again.
func TestPatrolReadsTheStateAfterTakingTheAdvanceLock(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	// The other process finishes its advance between this patrol's look at
	// the trains and its taking of the lock.
	patrolBeforeAdvanceLock = func() {
		patrolBeforeAdvanceLock = nil
		p.must("check", "--train")
		p.must("coupling")
		p.must("dispatch")
	}
	defer func() { patrolBeforeAdvanceLock = nil }()
	out := p.must("patrol", "--cutoff")
	if n := len(p.forge.Pushed); n != 1 {
		t.Fatalf("the train was pushed %d times, want 1:\n%s", n, out)
	}
	if n := len(p.state().TrainChecks); n != 1 {
		t.Fatalf("the dispatched train was checked again (%d train checks):\n%s", n, out)
	}
}

// One bisect of several steps names the first unit at which any of them
// fails; patrol does not take it for the verdict of each step.
func TestPatrolIgnoresABisectOfSeveralSteps(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\n    - {name: no c, run: '! test -f c.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_evict_failed_check: false\n",
	}, "chore(train): fail the train check on b.txt and on c.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}, {"u3", "c.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("check --train: exit %d, want 1", code)
	}
	p.must("bisect", "--train", "main-1119-08", "--step", "no b", "--step", "no c")

	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	for _, want := range []string{"'no b': bisect blames unit `u2`", "'no c': bisect blames unit `u3`"} {
		if !strings.Contains(out, want) {
			t.Fatalf("patrol lacks %q:\n%s", want, out)
		}
	}
}

// A flaky step beside one that really fails still gets its one re-check at
// the tip, and the unit blamed for the real failure is not bisected again.
func TestPatrolRechecksAFlakeBesideARealFailure(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "runs")
	// Fails on its 1st, 3rd, ... run and passes on the others.
	step := "n=$(cat " + counter + " 2>/dev/null || echo 0); echo $((n+1)) > " + counter + "; [ $((n % 2)) -eq 1 ]"
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: flaky\n      run: '" + step + "'\n      reuse: none\n    - {name: no b, run: '! test -f b.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a flaky train step beside a failing one")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	// The check fails on both; 'flaky' passes alone: the train is to be
	// checked again, and the alert already names the unit behind 'no b'.
	first := p.must("patrol", "--cutoff")
	for _, want := range []string{"train check failed at 'flaky', 'no b'; ", "'flaky': passes when bisected alone: flaky or order-dependent, so the train is checked once more", "'no b': bisect blames unit `u2`"} {
		if !strings.Contains(first, want) {
			t.Fatalf("first patrol lacks %q:\n%s", want, first)
		}
	}
	// The one re-check: 'flaky' fails in it again and passes alone again.
	out := p.must("patrol", "--cutoff")
	for _, want := range []string{"train check failed at 'flaky', 'no b'; ", "'flaky': passes when bisected alone after a re-check at this tip", "'no b': bisect blames unit `u2`"} {
		if !strings.Contains(out, want) {
			t.Fatalf("second patrol lacks %q:\n%s", want, out)
		}
	}
	st := p.state()
	if n := len(st.TrainChecks); n != 2 {
		t.Fatalf("%d train checks, want the check and one re-check", n)
	}
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	bisects := 0
	for _, ev := range evs {
		if ev.Type == "bisect.finished" && strings.Contains(string(ev.Data), "no b") {
			bisects++
		}
	}
	if bisects != 1 {
		t.Fatalf("'no b' was bisected %d times, want once", bisects)
	}
	if again := p.must("patrol", "--cutoff"); len(p.state().TrainChecks) != 2 || !strings.Contains(again, "'no b': bisect blames unit `u2`") {
		t.Fatalf("third patrol re-checked or lost the verdict:\n%s", again)
	}
}

// A step that timed out beside a failed one is named in the alert; it is
// not bisected, since every probe would wait for the same timeout.
func TestPatrolNamesATimedOutStepBesideAFailure(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\n    - {name: hangs, run: sleep 20, timeout: 300ms}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a failing and a hanging train step")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	for _, want := range []string{"train check failed at 'no b', 'hangs'; ", "'no b': bisect blames unit `u2`", "'hangs': timed out, and alone it gave the bisect no answer either; see "} {
		if !strings.Contains(out, want) {
			t.Fatalf("patrol lacks %q:\n%s", want, out)
		}
	}
	if n := patrolBisectsOf(t, p, "hangs"); n != 1 {
		t.Fatalf("'hangs' was bisected %d times, want once", n)
	}
	// Both answers stand: nothing runs again at this tip.
	again := p.must("patrol", "--cutoff")
	if len(p.state().TrainChecks) != 1 || patrolBisectsOf(t, p, "hangs") != 1 || !strings.Contains(again, "'hangs': timed out, and alone it gave the bisect no answer either") {
		t.Fatalf("second patrol ran the check or the bisect again:\n%s", again)
	}
}

// patrolBisectsOf counts the recorded bisects of step alone.
func patrolBisectsOf(t *testing.T, p *patrolEnv, step string) (n int) {
	t.Helper()
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Type != "bisect.finished" {
			continue
		}
		var b struct {
			Steps []string `json:"steps"`
		}
		if err := json.Unmarshal(ev.Data, &b); err != nil {
			t.Fatal(err)
		}
		if len(b.Steps) == 1 && b.Steps[0] == step {
			n++
		}
	}
	return n
}

// A train check whose only failure is a timeout is diagnosed too: the step
// is bisected alone, and what that says ends the re-checking of the tip.
func TestPatrolBisectsAStepThatOnlyTimedOut(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: hangs, run: 'if test -f b.txt; then sleep 20; fi', timeout: 300ms}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a train step that hangs once b.txt is aboard")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "train check failed at 'hangs'; timed out, and alone it gave the bisect no answer either; see ") {
		t.Fatalf("first patrol:\n%s", out)
	}
	again := p.must("patrol", "--cutoff")
	if len(p.state().TrainChecks) != 1 || patrolBisectsOf(t, p, "hangs") != 1 || !strings.Contains(again, "train check failed at 'hangs'; timed out") {
		t.Fatalf("second patrol ran the check or the bisect again (%d checks, %d bisects):\n%s", len(p.state().TrainChecks), patrolBisectsOf(t, p, "hangs"), again)
	}
}

// A bisect of other steps that passed says nothing of a flake: the step
// still gets its one re-check of the train.
func TestPatrolRecheckIsPerStep(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "runs")
	// Fails on its 1st, 3rd, ... run and passes on the others.
	step := "n=$(cat " + counter + " 2>/dev/null || echo 0); echo $((n+1)) > " + counter + "; [ $((n % 2)) -eq 1 ]"
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: flaky\n      run: '" + step + "'\n      reuse: none\n    - {name: aux-a, run: 'true'}\n    - {name: aux-b, run: 'true'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a flaky train step beside two that pass")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	// A failed check, then someone bisects other steps (alone and together):
	// they pass, which is no re-check of 'flaky'.
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("first check: exit %d", code)
	}
	p.must("bisect", "--step", "aux-a", "--step", "aux-b")
	p.must("bisect", "--step", "aux-a")
	if err := os.WriteFile(counter, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("second check: exit %d", code)
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	// 'flaky' passes alone for the first time, so the train is checked once
	// more; it fails there again and passes alone again: now it is reported.
	out := p.must("patrol", "--cutoff")
	if n := len(p.state().TrainChecks); n != 3 || patrolBisectsOf(t, p, "flaky") != 2 ||
		!strings.Contains(out, "train check failed at 'flaky'; the failing steps pass when bisected alone after a re-check at this tip") {
		t.Fatalf("%d train checks and %d bisects of 'flaky', want the one re-check of the flake:\n%s", n, patrolBisectsOf(t, p, "flaky"), out)
	}
}

// A tip is re-checked once, whichever step turns out flaky: a second step
// that first fails in the re-check and passes alone is reported with it.
func TestPatrolRechecksATipOnce(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "runs")
	// 'flaky' fails on its 1st, 3rd, ... run; 'other' on its 2nd, 4th, ...
	step := func(file, parity string) string {
		return "n=$(cat " + file + " 2>/dev/null || echo 0); echo $((n+1)) > " + file + "; [ $((n % 2)) -eq " + parity + " ]"
	}
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: flaky\n      run: '" + step(counter, "1") + "'\n      reuse: none\n    - name: other\n      run: '" + step(counter+"-other", "0") + "'\n      reuse: none\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): two flaky train steps")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	// 1st patrol: only 'flaky' fails, and passes alone. 2nd: the re-check
	// fails on both, 'other' for the first time; both pass alone. 3rd: no
	// further check.
	var out string
	for i := 0; i < 3; i++ {
		out = p.must("patrol", "--cutoff")
	}
	if n := len(p.state().TrainChecks); n != 2 || !strings.Contains(out, "train check failed at 'flaky', 'other'; the failing steps pass when bisected alone after a re-check at this tip") {
		t.Fatalf("%d train checks, want the check and its one re-check:\n%s", n, out)
	}
}

// A check that had already finished when the bisect of the one before it
// returned "passes" is no re-check of that flake: the tip still gets one.
func TestPatrolRecheckIsACheckAfterTheBisect(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "runs")
	// Fails on an even count of earlier runs and passes on an odd one.
	step := "n=$(cat " + counter + " 2>/dev/null || echo 0); echo $((n+1)) > " + counter + "; [ $((n % 2)) -eq 1 ]"
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: flaky\n      run: '" + step + "'\n      reuse: none\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a flaky train step")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	const train = "train/main-1119-08"
	seed := func(n string) {
		t.Helper()
		if err := os.WriteFile(counter, []byte(n+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Check A fails; before its bisect is on record, check B fails too.
	seed("0")
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("first check: exit %d", code)
	}
	first := p.state().TrainChecks[0].Seq
	seed("0")
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("second check: exit %d", code)
	}
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	late := model.MustNew(model.TrainSubject(train), model.BisectFinished{
		Steps: []string{"flaky"}, Result: "passes", Rounds: 1, SHA: p.r.RevParse(train), Check: first,
	})
	late.Actor = "agent:patrol-cron0001"
	if _, err := rules.Commit(l, late, policy.Default()); err != nil {
		t.Fatal(err)
	}
	// The step passes alone after B as well (odd count): the first time a
	// check can follow that answer, so the train is checked once more, and
	// then reported.
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if n := len(p.state().TrainChecks); n != 3 || !strings.Contains(out, "pass when bisected alone after a re-check at this tip") {
		t.Fatalf("%d train checks, want the two and the one re-check:\n%s", n, out)
	}
	out = p.must("patrol", "--cutoff")
	if n := len(p.state().TrainChecks); n != 3 {
		t.Fatalf("%d train checks after another tick, want no further one:\n%s", n, out)
	}
}

// A second bisect of the first check that is recorded after the re-check
// does not undo it: the re-check followed the first one.
func TestPatrolKeepsARecheckWhenALaterBisectOfTheFirstCheckLands(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "runs")
	step := "n=$(cat " + counter + " 2>/dev/null || echo 0); echo $((n+1)) > " + counter + "; [ $((n % 2)) -eq 1 ]"
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: flaky\n      run: '" + step + "'\n      reuse: none\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a flaky train step")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	const train = "train/main-1119-08"
	seed := func(n string) {
		t.Helper()
		if err := os.WriteFile(counter, []byte(n+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The check fails, the step passes alone, and the re-check fails.
	seed("0")
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("first check: exit %d", code)
	}
	first := p.state().TrainChecks[0].Seq
	p.must("bisect", "--step", "flaky")
	seed("0")
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("re-check: exit %d", code)
	}
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	late := model.MustNew(model.TrainSubject(train), model.BisectFinished{
		Steps: []string{"flaky"}, Result: "passes", Rounds: 1, SHA: p.r.RevParse(train), Check: first,
	})
	late.Actor = "agent:patrol-cron0001"
	if _, err := rules.Commit(l, late, policy.Default()); err != nil {
		t.Fatal(err)
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if n := len(p.state().TrainChecks); n != 2 || !strings.Contains(out, "pass when bisected alone after a re-check at this tip") {
		t.Fatalf("%d train checks, want no third one:\n%s", n, out)
	}
}

// A check that someone else finished while patrol bisected the last one
// may have passed: patrol runs no check on what it read before, and reads
// the train again on its next tick.
func TestPatrolLeavesATrainCheckedMeanwhileToTheNextTick(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\n    - {name: no a, run: '! test -f a.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): fail the train check on b.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("check: exit %d", code)
	}
	meanwhile := 0
	patrolAfterBisect = func() {
		patrolAfterBisect = nil
		meanwhile++
		if code, _, _ := p.run("check", "--train"); code != 1 {
			t.Errorf("check during the bisect: exit %d", code)
		}
	}
	defer func() { patrolAfterBisect = nil }()
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	bisects := func() int {
		l, err := ledger.Open(p.r.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		evs, err := l.Read()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, ev := range evs {
			if ev.Type == model.TypeBisectFinished {
				n++
			}
		}
		return n
	}
	// The check finished during the bisect of the first failed step: the
	// second is not bisected for the older check, and no check is run.
	if n := len(p.state().TrainChecks); meanwhile != 1 || n != 2 || bisects() != 1 || !strings.Contains(out, "the train was checked or changed while a failure was bisected") {
		t.Fatalf("seam ran %d time(s), %d train checks, %d bisect(s); want patrol to stop after the first bisect:\n%s", meanwhile, n, bisects(), out)
	}
	// The next tick explains the newer check: it keeps the blame already
	// found and bisects the step that is left.
	out = p.must("patrol", "--cutoff")
	if n := len(p.state().TrainChecks); n != 2 || bisects() != 2 || !strings.Contains(out, "bisect blames unit `u2`") || !strings.Contains(out, "bisect blames unit `u1`") {
		t.Fatalf("%d train checks, %d bisect(s) on the next tick:\n%s", n, bisects(), out)
	}
}

// A head that moves while patrol bisects (a fix boarded) is not the one
// that failed: the step left is not bisected there, and no eviction is
// advised from the older head.
func TestPatrolStopsBisectingWhenTheTrainHeadMoves(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\n    - {name: no a, run: '! test -f a.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_evict_failed_check: false\n",
	}, "chore(train): fail the train check on a.txt and b.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	const train = "train/main-1119-08"
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("check: exit %d", code)
	}
	failedAt := p.r.RevParse(train)
	var moved string
	patrolAfterBisect = func() {
		patrolAfterBisect = nil
		// A fix boards onto the sealed train.
		p.must("spawn", "u3", "--scope", "u3", "--train", train, "--on", "u1,u2")
		head := p.r.Commit(filepath.Join(p.r.WorktreeBase(), "u3"), map[string]string{"c.txt": "u3\n"}, "fix(u3): add u3")
		p.must("check", "u3", "--no-review")
		p.must("review", "u3", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", head, "--summary", "ok")
		p.must("board", "u3", "--fix", "--train", train)
		moved = p.r.RevParse(train)
	}
	defer func() { patrolAfterBisect = nil }()
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	// bisects counts the bisect records of the head sha.
	bisects := func(sha string) int {
		t.Helper()
		evs, err := l.Read()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, ev := range evs {
			if b, err := model.Decode[model.BisectFinished](ev); ev.Type == model.TypeBisectFinished && err == nil && b.SHA == sha {
				n++
			}
		}
		return n
	}
	if n := bisects(failedAt); n != 1 || bisects(moved) != 0 || strings.Contains(out, "cutoff-blocked") || !strings.Contains(out, "the train was checked or changed while a failure was bisected") {
		t.Fatalf("%d bisect(s) of the old head, %d of the new; want patrol to stop after the first and advise nothing:\n%s", n, bisects(moved), out)
	}
	// The next tick reads the new head: it has no check yet, so it is
	// checked, and both failed steps are bisected there. The bisect of the
	// old head answers for neither.
	out = p.must("patrol", "--cutoff")
	checks := p.state().TrainChecks
	if last := checks[len(checks)-1]; len(checks) != 2 || last.SHA != moved || bisects(moved) != 2 || bisects(failedAt) != 1 ||
		!strings.Contains(out, "bisect blames unit `u2`") || !strings.Contains(out, "bisect blames unit `u1`") {
		t.Fatalf("%d train checks, the last at %s (new head %s), %d bisect(s) there:\n%s", len(checks), last.SHA, moved, bisects(moved), out)
	}
}

// The same when the failed check was patrol's own: a check that finished
// during its bisect may have passed, so no alert is sent for the older one.
func TestPatrolSendsNoAlertForACheckOvertakenDuringItsBisect(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): fail the train check on b.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	patrolAfterBisect = func() {
		patrolAfterBisect = nil
		if code, _, _ := p.run("check", "--train"); code != 1 {
			t.Errorf("check during the bisect: exit %d", code)
		}
	}
	defer func() { patrolAfterBisect = nil }()
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if n := len(p.state().TrainChecks); n != 2 || strings.Contains(out, "cutoff-blocked") || !strings.Contains(out, "the train was checked or changed while a failure was bisected") {
		t.Fatalf("%d train checks; want patrol's check, the one that overtook it, and no alert:\n%s", n, out)
	}
}

// A bisect of a step that was passing in the failed check is no sighting
// of a flake: when that step first fails later, it still gets the re-check.
func TestPatrolRecheckNeedsTheStepToHaveFailed(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "runs")
	// Fails on its 1st, 3rd, ... run and passes on the others.
	step := "n=$(cat " + counter + " 2>/dev/null || echo 0); echo $((n+1)) > " + counter + "; [ $((n % 2)) -eq 1 ]"
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: flaky\n      run: '" + step + "'\n      reuse: none\n    - {name: broken, run: 'false'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a flaky train step beside a broken one")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	seed := func(n string) {
		t.Helper()
		if err := os.WriteFile(counter, []byte(n+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The first check fails on 'broken' only. Someone bisects 'flaky', which
	// passed in it and passes again, then 'broken'.
	seed("1")
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("first check: exit %d", code)
	}
	seed("1")
	p.must("bisect", "--step", "flaky")
	if code, _, _ := p.run("bisect", "--step", "broken"); code != 1 {
		t.Fatalf("bisect of 'broken': exit %d", code)
	}
	// The second check fails on 'flaky' too, for the first time.
	seed("0")
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("second check: exit %d", code)
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	// 'flaky' passes alone: its first sighting as a flake, so the train is
	// checked once more before it is reported.
	out := p.must("patrol", "--cutoff")
	if n := len(p.state().TrainChecks); n != 3 || !strings.Contains(out, "'flaky': passes when bisected alone after a re-check at this tip") ||
		!strings.Contains(out, "'broken': it fails on the train base already") {
		t.Fatalf("%d train checks, want the re-check of the flake:\n%s", n, out)
	}
}

// The quick alerts are sent and recorded before the patrol lock is given
// back, so a patrol that runs meanwhile does not send the same one.
func TestPatrolRecordsQuickAlertsUnderItsLock(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")
	p.makeReadyUnit("u2", "b.txt")
	p.now = time.Date(2026, 11, 19, 12, 10, 0, 0, time.Local)
	p.must("board", "u2")
	// train/main-1119-08 is dispatched (PR #1); train/main-1119-12 is sealed
	// and waits for it, so the next patrol goes for the advance lock.
	p.now = time.Date(2026, 11, 19, 16, 5, 0, 0, time.Local)
	p.must("patrol", "--cutoff")
	const branch = "train/main-1119-08"
	p.forge.Err = map[string]error{"rerun": forge.ErrUnsupported}
	p.forge.Snapshots[1] = forge.Snapshot{Number: 1, State: "OPEN", HeadRef: branch, HeadSHA: p.r.Git("rev-parse", branch),
		Checks: []forge.Check{{Name: "test", Bucket: forge.BucketFail, State: "failure"}}}
	sent := filepath.Join(t.TempDir(), "alerts")
	t.Setenv("TRAIN_PATROL_ALERT_CMD", "cat >> "+sent)
	alerts := func() int {
		data, _ := os.ReadFile(sent)
		return strings.Count(string(data), "ci-failed ")
	}
	handover := 0
	patrolBeforeAdvanceLock = func() {
		patrolBeforeAdvanceLock = nil
		handover++
		if alerts() != 1 {
			t.Errorf("%d CI alert(s) sent before the patrol lock is given back, want 1", alerts())
		}
		if out := p.must("patrol", "--merge"); !strings.Contains(out, "patrol already running in another process") {
			t.Errorf("the patrol lock was given back before the quick alerts were recorded:\n%s", out)
		}
	}
	defer func() { patrolBeforeAdvanceLock = nil }()
	p.must("patrol", "--cutoff", "--merge")
	// Within the dedup hour no later patrol sends it again.
	p.must("patrol", "--merge")
	if handover != 1 || alerts() != 1 {
		t.Fatalf("handover reached %d time(s), %d CI alert(s) sent; want 1 and 1", handover, alerts())
	}
}

// A --fail-fast check stops at its first failure; patrol does not take it
// for the whole answer: it runs the full check and names every failure.
func TestPatrolRunsAFullCheckAfterAFailFastOne(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no a, run: '! test -f a.txt'}\n    - {name: no b, run: '! test -f b.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): two train steps that fail")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	if code, _, _ := p.run("check", "--train", "--fail-fast"); code != 1 {
		t.Fatalf("fail-fast check: exit %d", code)
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	for _, want := range []string{"train check failed at 'no a', 'no b'; ", "'no a': bisect blames unit `u1`", "'no b': bisect blames unit `u2`"} {
		if !strings.Contains(out, want) {
			t.Fatalf("patrol lacks %q:\n%s", want, out)
		}
	}
	if n := len(p.state().TrainChecks); n != 2 {
		t.Fatalf("%d train checks, want the fail-fast one and patrol's full one", n)
	}
	if again := p.must("patrol", "--cutoff"); len(p.state().TrainChecks) != 2 || !strings.Contains(again, "'no b': bisect blames unit `u2`") {
		t.Fatalf("second patrol re-checked or lost the verdict:\n%s", again)
	}
}

// A unit blamed for a step by a bisect made while the step was passing in
// the train check is no verdict on the step's later failure: the step is
// bisected for the check it failed in.
func TestPatrolDoesNotKeepABlameFromACheckTheStepPassedIn(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	mark := filepath.Join(t.TempDir(), "b-fails")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: broken, run: 'false', reuse: none}\n    - name: sometimes\n      run: '! test -f " + mark + " || ! test -f b.txt'\n      reuse: none\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): a broken train step beside one that fails on a mark")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	// The first check fails on 'broken' only; 'sometimes' passes in it.
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("first check: exit %d", code)
	}
	// With the mark set someone bisects 'sometimes', which blames u2.
	if err := os.WriteFile(mark, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	p.must("bisect", "--step", "sometimes")
	// The next check fails on 'sometimes' too; the mark then goes, so the
	// step passes alone.
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("second check: exit %d", code)
	}
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if patrolBisectsOf(t, p, "sometimes") != 2 || strings.Contains(out, "'sometimes': bisect blames unit `u2`") {
		t.Fatalf("the blame from a check the step passed in was kept (%d bisects of it):\n%s", patrolBisectsOf(t, p, "sometimes"), out)
	}
}

// A bisect recorded for another head of the train (it finished after the
// train moved) is no verdict on a failed check at the current tip: patrol
// bisects the tip itself. Its own record names the head it ran against.
// A bisect that started before the failing check of this head (here: with
// no check on record yet) and is recorded after it is not that check's
// verdict: patrol bisects the step itself.
func TestPatrolIgnoresABisectStartedBeforeTheCheck(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_evict_failed_check: false\n",
	}, "chore(train): fail the train check on b.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	const train = "train/main-1119-08"
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("check: exit %d", code)
	}
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	var check int64 // the failing check of this head
	for _, ev := range evs {
		if c, err := model.Decode[model.CheckFinished](ev); ev.Type == model.TypeCheckFinished && err == nil && c.Level == model.LevelTrain {
			check = ev.Seq
		}
	}
	if check == 0 {
		t.Fatal("no train check on record")
	}
	// One started with no check on record, one from an earlier check of
	// this head: both are recorded after the failing check.
	for _, from := range []int64{0, check - 1} {
		early := model.MustNew(model.TrainSubject(train), model.BisectFinished{
			Steps: []string{"no b"}, Result: "culprit", Culprit: "u1", Rounds: 1, SHA: p.r.RevParse(train), Check: from,
		})
		early.Actor = "agent:patrol-cron0001"
		if _, err := rules.Commit(l, early, policy.Default()); err != nil {
			t.Fatal(err)
		}
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "bisect blames unit `u2`") || strings.Contains(out, "bisect blames unit `u1`") {
		t.Fatalf("a bisect that started before the check was taken for its verdict:\n%s", out)
	}
	// Patrol's own bisect names the check it started from, and the next
	// tick takes it: nothing is bisected twice.
	if evs, err = l.Read(); err != nil {
		t.Fatal(err)
	}
	var own []model.BisectFinished
	for _, ev := range evs {
		if b, err := model.Decode[model.BisectFinished](ev); ev.Type == model.TypeBisectFinished && err == nil && b.Culprit == "u2" {
			own = append(own, b)
		}
	}
	if len(own) != 1 || own[0].Check != check {
		t.Fatalf("patrol's bisect: %+v, check seq %d", own, check)
	}
	p.now = time.Date(2026, 11, 19, 12, 10, 0, 0, time.Local)
	p.must("patrol", "--cutoff")
	evs, _ = l.Read()
	n := 0
	for _, ev := range evs {
		if ev.Type == model.TypeBisectFinished {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("%d bisect records after a second tick, want the two early ones and patrol's", n)
	}
}

func TestPatrolIgnoresABisectOfAnotherHead(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt'}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_evict_failed_check: false\n",
	}, "chore(train): fail the train check on b.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	const train = "train/main-1119-08"
	if code, _, _ := p.run("check", "--train"); code != 1 {
		t.Fatalf("check: exit %d", code)
	}
	// The bisect of an earlier head lands after the check of this one.
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	stale := model.MustNew(model.TrainSubject(train), model.BisectFinished{
		Steps: []string{"no b"}, Result: "culprit", Culprit: "u1", Rounds: 1, SHA: p.r.RevParse("origin/main"),
	})
	stale.Actor = "agent:patrol-cron0001"
	if _, err := rules.Commit(l, stale, policy.Default()); err != nil {
		t.Fatal(err)
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "bisect blames unit `u2`") || strings.Contains(out, "bisect blames unit `u1`") {
		t.Fatalf("the bisect of another head was taken for this one:\n%s", out)
	}
	evs, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	last := evs[len(evs)-1]
	for i := len(evs) - 1; i >= 0 && last.Type != model.TypeBisectFinished; i-- {
		last = evs[i]
	}
	own, err := model.Decode[model.BisectFinished](last)
	if err != nil || own.Culprit != "u2" || own.SHA != p.r.RevParse(train) {
		t.Fatalf("patrol's bisect record: %+v, %v", own, err)
	}
}

func TestCapacityAutoSealRollsOverBatchAndDispatches(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 8, 30, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\nschedule:\n  interval: 2h\n  seal_at_units: 2\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): 2h cadence and capacity 2")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("u1", "a.txt")
	p.makeReadyUnit("u2", "b.txt")
	p.makeReadyUnit("u3", "c.txt")

	// Boarding all 3 ready units fills train/main-1119-08 (2/2), auto-seals it
	// with reason "capacity", stacks train/main-1119-08-2, and boards u3 there.
	p.must("board", "--ready")
	st := p.state()
	t1 := st.Trains["train/main-1119-08"]
	t2 := st.Trains["train/main-1119-08-2"]
	if t1 == nil || !t1.Sealed() || t1.SealReason != "capacity" || len(t1.Units) != 2 {
		t.Fatalf("t1 not auto-sealed by capacity: %+v", t1)
	}
	if t2 == nil || t2.Sealed() || t2.ParentTrain != "train/main-1119-08" || len(t2.Units) != 1 || !t2.HasUnit("u3") {
		t.Fatalf("t2 not stacked with overflow u3: %+v", t2)
	}

	// Record L2 pass for the 2-unit train, then run patrol --cutoff BEFORE the
	// 10:00 window closes: capacity-sealed t1 must dispatch immediately.
	p.must("coupling", "--train", "main-1119-08", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", "train/main-1119-08")
	p.now = time.Date(2026, 11, 19, 9, 15, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08 (PR #1)") ||
		!strings.Contains(out, "collecting train/main-1119-08-2 (1/2 units") {
		t.Fatalf("patrol before window close:\n%s", out)
	}
	if tr := p.state().Trains["train/main-1119-08"]; tr.Status != state.TrainDispatched || tr.PR.Number != 1 {
		t.Fatalf("t1 after capacity patrol: %+v", tr)
	}
}

func TestUnrestrictedStackingThreeTrainsLandInOrder(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 8, 30, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: ok, run: 'true'}\nschedule:\n  interval: 2h\n  seal_at_units: 1\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): 2h cadence, capacity 1, unrestricted stack")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("u1", "a.txt")
	p.makeReadyUnit("u2", "b.txt")
	p.makeReadyUnit("u3", "c.txt")

	// All 3 ready units board into a 3-deep stack (t1 -> t2 -> t3), each auto-sealed at 1/1.
	p.must("board", "--ready")
	st := p.state()
	t1 := st.Trains["train/main-1119-08"]
	t2 := st.Trains["train/main-1119-08-2"]
	t3 := st.Trains["train/main-1119-08-3"]
	if t1 == nil || t2 == nil || t3 == nil || t2.ParentTrain != t1.Branch || t3.ParentTrain != t2.Branch {
		t.Fatalf("expected 3-deep stack: t1=%+v t2=%+v t3=%+v", t1, t2, t3)
	}
	if !t1.Sealed() || !t2.Sealed() || !t3.Sealed() {
		t.Fatalf("expected all 3 trains capacity-sealed")
	}

	// Patrol dispatches t1 while t2 and t3 wait on their parents.
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08 (PR #1)") ||
		!strings.Contains(out, "waiting-parent train/main-1119-08-2") ||
		!strings.Contains(out, "waiting-parent train/main-1119-08-3") {
		t.Fatalf("first dispatch:\n%s", out)
	}

	// Land t1 -> patrol advances and dispatches t2 while t3 waits on t2.
	if err := p.forge.Merge(t.Context(), forge.MergeRequest{Number: 1}); err != nil {
		t.Fatal(err)
	}
	p.r.Git("checkout", "-q", "main")
	p.r.Git("merge", "-q", "--ff-only", t1.Branch)
	p.r.Git("push", "-q", "origin", "main")
	p.must("land", "--train", "main-1119-08")

	out = p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08-2 (PR #2)") ||
		!strings.Contains(out, "waiting-parent train/main-1119-08-3") {
		t.Fatalf("second dispatch:\n%s", out)
	}

	// Land t2 -> patrol advances and dispatches t3.
	if err := p.forge.Merge(t.Context(), forge.MergeRequest{Number: 2}); err != nil {
		t.Fatal(err)
	}
	p.r.Git("checkout", "-q", "main")
	p.r.Git("merge", "-q", "--ff-only", t2.Branch)
	p.r.Git("push", "-q", "origin", "main")
	p.must("land", "--train", "main-1119-08-2")

	out = p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08-3 (PR #3)") {
		t.Fatalf("third dispatch:\n%s", out)
	}
}

// When a parent train is dispatched and waiting on remote CI, patrol pre-warms
// sealed stacked children (check + L2) without dispatching them. Once the
// parent lands with an identical tree (even via squash merge that rewrites
// commit SHAs), restack preserves the tree-bound check and L2 verdicts so
// patrol dispatches the child immediately without re-running checks.
func TestPatrolPrewarmsStackedTrainAndSkipsRecheckOnTreePreservingLand(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 8, 30, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "checks.log")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": fmt.Sprintf("version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: count, reuse: none, run: 'echo ran >> %q'}\nschedule:\n  interval: 2h\n  seal_at_units: 1\n  cutoff_action: dispatch\n  empty_train: retire\n", counter),
	}, "chore(train): countable non-reusable train check")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("u1", "a.txt")
	p.makeReadyUnit("u2", "b.txt")
	p.must("board", "--ready")

	runs := func() int {
		b, _ := os.ReadFile(counter)
		return strings.Count(string(b), "ran\n")
	}

	// First patrol dispatches t1 (1 check run) and pre-warms t2 (1 check run).
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08 (PR #1)") ||
		!strings.Contains(out, "waiting-parent train/main-1119-08-2 (prewarmed; stacked on unlanded train/main-1119-08)") {
		t.Fatalf("first patrol:\n%s", out)
	}
	if got := runs(); got != 2 {
		t.Fatalf("expected 2 train check runs (t1 + prewarmed t2), got %d", got)
	}
	openPRs, err := p.forge.ListOpen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(openPRs) != 1 {
		t.Fatalf("t2 must not dispatch while t1 is unlanded; open PRs=%d", len(openPRs))
	}
	t2OldTip := p.r.RevParse("train/main-1119-08-2")
	t2OldTree := p.r.Git("rev-parse", "train/main-1119-08-2^{tree}")

	// A second patrol tick while t1 is still waiting does zero extra work.
	out = p.must("patrol", "--cutoff")
	if !strings.Contains(out, "waiting-parent train/main-1119-08-2 (prewarmed; stacked on unlanded train/main-1119-08)") {
		t.Fatalf("second patrol:\n%s", out)
	}
	if got := runs(); got != 2 {
		t.Fatalf("prewarmed t2 re-ran check on idle tick: got %d runs", got)
	}

	// Merge-commit t1 onto origin/main so origin/main has a brand-new commit
	// SHA with the exact same tree as t1, forcing land's restack to rewrite
	// t2's commit SHA while keeping its tree hash identical.
	if err := p.forge.Merge(t.Context(), forge.MergeRequest{Number: 1}); err != nil {
		t.Fatal(err)
	}
	p.r.Git("checkout", "-q", "main")
	p.r.Git("merge", "-q", "--no-ff", "-m", "Merge PR #1", "train/main-1119-08")
	p.r.Git("push", "-q", "origin", "main")
	p.must("land", "--train", "main-1119-08")

	t2NewTip := p.r.RevParse("train/main-1119-08-2")
	t2NewTree := p.r.Git("rev-parse", "train/main-1119-08-2^{tree}")
	if t2NewTip == t2OldTip {
		t.Fatalf("expected squash-land restack to rewrite t2 commit SHA (still %s)", t2NewTip)
	}
	if t2NewTree != t2OldTree {
		t.Fatalf("expected identical tree after restack: %s vs %s", t2NewTree, t2OldTree)
	}
	st := p.state()
	t2 := st.Trains["train/main-1119-08-2"]
	if !t2.CheckBoundTo(t2NewTree, t2NewTip) || !t2.Coupling.BoundTo(t2NewTree, t2NewTip) {
		t.Fatalf("tree-preserving restack dropped pre-warmed gates: checked=(%s,%s) coupling=%+v", t2.CheckedSHA, t2.CheckedContent, t2.Coupling)
	}

	// Dry-run dispatch body notes the tree-bound check pass across restack.
	dry := p.must("dispatch", "--train", "main-1119-08-2", "--dry-run")
	if !strings.Contains(dry, "identical tree at") {
		t.Fatalf("expected PR #2 body to note tree-bound check pass:\n%s", dry)
	}

	// Patrol dispatches t2 immediately without re-running its non-reusable check.
	out = p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08-2 (PR #2)") {
		t.Fatalf("dispatch after land:\n%s", out)
	}
	if got := runs(); got != 2 {
		t.Fatalf("expected 0 extra check runs after tree-preserving restack, got total %d", got)
	}
}

// If an extra commit lands on origin/main alongside the parent so the child's
// post-restack tree changes, pre-warmed gates are invalidated and patrol
// re-runs check before dispatching.
func TestPatrolRestackTreeChangeInvalidatesPrewarmedGates(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 8, 30, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "checks.log")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": fmt.Sprintf("version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: count, reuse: none, run: 'echo ran >> %q'}\nschedule:\n  interval: 2h\n  seal_at_units: 1\n  cutoff_action: dispatch\n  empty_train: retire\n", counter),
	}, "chore(train): countable non-reusable train check")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("u1", "a.txt")
	p.makeReadyUnit("u2", "b.txt")
	p.must("board", "--ready")

	runs := func() int {
		b, _ := os.ReadFile(counter)
		return strings.Count(string(b), "ran\n")
	}

	p.must("patrol", "--cutoff")
	if got := runs(); got != 2 {
		t.Fatalf("expected 2 initial runs, got %d", got)
	}

	// Merge t1 PLUS an unrelated commit on main so t2's tree changes on restack.
	if err := p.forge.Merge(t.Context(), forge.MergeRequest{Number: 1}); err != nil {
		t.Fatal(err)
	}
	p.r.Git("checkout", "-q", "main")
	p.r.Git("merge", "-q", "--ff-only", "train/main-1119-08")
	p.r.Commit(p.r.Root, map[string]string{"unrelated.txt": "hello\n"}, "chore: unrelated main commit")
	p.r.Git("push", "-q", "origin", "main")
	p.must("land", "--train", "main-1119-08")

	st := p.state()
	t2 := st.Trains["train/main-1119-08-2"]
	if t2.CheckedSHA != "" || t2.CheckedContent != "" || t2.Coupling.Verdict != "" {
		t.Fatalf("tree-changing restack must clear gates: checked=(%s,%s) coupling=%+v", t2.CheckedSHA, t2.CheckedContent, t2.Coupling)
	}

	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08-2 (PR #2)") {
		t.Fatalf("dispatch after changed tree:\n%s", out)
	}
	if got := runs(); got != 3 {
		t.Fatalf("expected t2 check to re-run after tree change (total 3), got %d", got)
	}
}

// A stacked child is NOT pre-warmed while its parent is still failing checks.
func TestPatrolDoesNotPrewarmWhenParentCheckFailed(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 8, 30, 0, 0, time.Local))
	marker := filepath.Join(t.TempDir(), "t2-checked")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": fmt.Sprintf("version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: gate, reuse: none, run: 'if test -e b.txt; then touch %q; fi; test ! -e a.txt'}\nschedule:\n  interval: 2h\n  seal_at_units: 1\n  cutoff_action: dispatch\n  empty_train: retire\n", marker),
	}, "chore(train): failing parent check")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("u1", "a.txt")
	p.makeReadyUnit("u2", "b.txt")
	p.must("board", "--ready")

	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "cutoff-blocked train/main-1119-08") ||
		!strings.Contains(out, "waiting-parent train/main-1119-08-2 (stacked on unlanded train/main-1119-08)") {
		t.Fatalf("unexpected patrol output:\n%s", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("t2 should not have been pre-warmed while parent t1 failed check")
	}
}

// When patrol is speculatively pre-warming a downstream stacked train and an
// upstream dispatched train is rewritten (needing redispatch), the prewarm
// watcher cancels the stale prewarm promptly and patrol immediately advances
// the upstream train in the same run.
func TestPatrolPreemptsPrewarmWhenUpstreamNeedsRedispatch(t *testing.T) {
	origInterval := patrolPrewarmWatchInterval
	patrolPrewarmWatchInterval = 50 * time.Millisecond
	t.Cleanup(func() { patrolPrewarmWatchInterval = origInterval })

	p := newPatrolEnv(t, time.Date(2026, 11, 19, 8, 30, 0, 0, time.Local))
	started := filepath.Join(t.TempDir(), "t2-started")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": fmt.Sprintf("version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: gate\n      reuse: none\n      run: 'if test -e c.txt; then touch %q; sleep 20; fi'\nschedule:\n  interval: 2h\n  seal_at_units: 2\n  cutoff_action: dispatch\n  empty_train: retire\n", started),
	}, "chore(train): slow stacked check for preemption test")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("u1", "dir1/a.txt")
	p.makeReadyUnit("u2", "dir2/b.txt")
	p.must("board", "--ready")
	// Seal & dispatch t1 first (PR #1) with 2 units.
	t1OldTip := p.r.RevParse("train/main-1119-08")
	p.must("check", "--train", "train/main-1119-08")
	p.must("coupling", "--train", "train/main-1119-08", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", t1OldTip, "--summary", "ok")
	p.must("dispatch", "--train", "train/main-1119-08")
	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: "train/main-1119-08",
		HeadSHA: t1OldTip,
		Checks:  []forge.Check{{Name: "ci", Bucket: forge.BucketPending, State: "pending"}},
	}
	p.must("ci", "--train", "train/main-1119-08")

	// Open and seal a stacked child t2 (1 unit with c.txt, schedule-sealed).
	p.makeReadyUnit("u3", "c.txt")
	p.must("board", "--ready")
	p.now = time.Date(2026, 11, 19, 10, 5, 0, 0, time.Local)

	// Concurrently wait for t2's slow prewarm check to start, then drop u2
	// from t1 so t1 diverges from PR #1 and needs urgent redispatch.
	dropErr := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(started); err == nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		code, _, stderr := p.run("drop", "u2", "--train", "train/main-1119-08")
		if code != 0 {
			dropErr <- fmt.Errorf("drop exit %d: %s", code, stderr)
			return
		}
		dropErr <- nil
	}()

	begin := time.Now()
	out2 := p.must("patrol", "--cutoff")
	elapsed := time.Since(begin)
	if err := <-dropErr; err != nil {
		t.Fatalf("concurrent drop failed: %v", err)
	}
	if elapsed > 12*time.Second {
		t.Fatalf("prewarm was not preempted promptly (took %s):\n%s", elapsed, out2)
	}
	if !strings.Contains(out2, "yielded-prewarm train/main-1119-08-2") {
		t.Fatalf("expected yielded-prewarm in output, got:\n%s", out2)
	}
	if !strings.Contains(out2, "dispatched train/main-1119-08 (PR #1)") {
		t.Fatalf("expected t1 to redispatch immediately after prewarm yield, got:\n%s", out2)
	}
}

// When a reusable step flakes during train check and passes on bisect's head
// probe, bisect records a reusable PASS receipt and patrol immediately
// re-checks (reusing the receipt) and dispatches in the same pass with no alert.
func TestPatrolReusesBisectHeadPassReceiptAndDispatchesSameTick(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	counter := filepath.Join(t.TempDir(), "runs")
	// Fails on run 1 (train check), passes on run 2 (bisect head probe).
	step := "n=$(cat " + counter + " 2>/dev/null || echo 0); echo $((n+1)) > " + counter + "; [ $n -ge 1 ]"
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: flaky-reusable\n      run: '" + step + "'\n      reuse: input-files\n      inputs: [a.txt, b.txt]\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): reusable flaky train step")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	tip := p.r.RevParse("train/main-1119-08")
	p.must("coupling", "--train", "train/main-1119-08", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", tip, "--summary", "ok")
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	alertsFile := filepath.Join(t.TempDir(), "alerts.log")
	t.Setenv("TRAIN_PATROL_ALERT_CMD", "cat >> "+alertsFile)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "dispatched train/main-1119-08 (PR #1)") {
		t.Fatalf("expected same-tick dispatch after bisect head pass receipt, got:\n%s", out)
	}
	if strings.Contains(out, "cutoff-blocked") {
		t.Fatalf("unexpected cutoff-blocked after reusable flake recovered on bisect:\n%s", out)
	}
	if data, err := os.ReadFile(alertsFile); err == nil && len(data) > 0 {
		t.Fatalf("unexpected alert after reusable flake recovered on bisect: %s", string(data))
	}
	runsRaw, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if got := strings.TrimSpace(string(runsRaw)); got != "2" {
		t.Fatalf("expected exactly 2 executions (1 failed check + 1 passing bisect head probe, reused on recheck), got %q", got)
	}
}

// When a dispatched parent train lands cleanly while a stacked child is
// prewarming, patrol does not kill the in-flight prewarm; the child finishes,
// restacks onto main with the identical tree, and dispatches in the same pass.
func TestPatrolDoesNotPreemptPrewarmOnCleanParentLand(t *testing.T) {
	origInterval := patrolPrewarmWatchInterval
	patrolPrewarmWatchInterval = 50 * time.Millisecond
	t.Cleanup(func() { patrolPrewarmWatchInterval = origInterval })

	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	started := filepath.Join(t.TempDir(), "started")
	runs := filepath.Join(t.TempDir(), "runs")
	// For t2 (has b.txt), signal start and sleep briefly so parent can land
	// mid-prewarm; count executions to prove prewarm was not aborted and re-run.
	step := fmt.Sprintf("if test -f b.txt; then echo x >> %q; touch %q; sleep 0.6; fi", runs, started)
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - name: build\n      run: '" + step + "'\nschedule:\n  interval: 2h\n  seal_at_units: 1\n  cutoff_action: dispatch\n  empty_train: retire\n",
	}, "chore(train): policy for clean parent land prewarm test")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "--ready")
	t1Tip := p.r.RevParse("train/main-1119-08")
	p.must("check", "--train", "train/main-1119-08")
	p.must("coupling", "--train", "train/main-1119-08", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", t1Tip, "--summary", "ok")
	p.must("dispatch", "--train", "train/main-1119-08")
	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: "train/main-1119-08",
		HeadSHA: t1Tip,
		Checks:  []forge.Check{{Name: "ci", Bucket: forge.BucketPending, State: "pending"}},
	}
	p.must("ci", "--train", "train/main-1119-08")

	// Board u2 onto stacked child t2 (capacity-sealed at 1 unit).
	p.makeReadyUnit("u2", "b.txt")
	p.must("board", "--ready")
	p.now = time.Date(2026, 11, 19, 10, 5, 0, 0, time.Local)

	// Wait for t2's prewarm to start, then cleanly land t1 onto origin/main.
	landErr := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(started); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		p.r.Git("push", "-q", "origin", "train/main-1119-08:refs/heads/main")
		p.r.Git("fetch", "-q", "origin")
		code, _, stderr := p.run("land", "--train", "train/main-1119-08")
		if code != 0 {
			landErr <- fmt.Errorf("land exit %d: %s", code, stderr)
			return
		}
		landErr <- nil
	}()

	out := p.must("patrol", "--cutoff")
	if err := <-landErr; err != nil {
		t.Fatalf("concurrent land failed: %v", err)
	}
	if strings.Contains(out, "yielded-prewarm train/main-1119-08-2") {
		t.Fatalf("clean parent land must not preempt in-flight prewarm:\n%s", out)
	}
	if !strings.Contains(out, "dispatched train/main-1119-08-2") {
		t.Fatalf("expected child train to restack and dispatch in the same pass after parent landed:\n%s", out)
	}
	raw, err := os.ReadFile(runs)
	if err != nil {
		t.Fatalf("read runs: %v", err)
	}
	if count := len(strings.Fields(string(raw))); count != 1 {
		t.Fatalf("expected t2 check step to run exactly once (not killed and restarted), got %d runs", count)
	}
}
