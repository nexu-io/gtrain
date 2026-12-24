package checkrun

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
)

// probe fails the run that starts while another holds the probe directory.
const probe = `mkdir "$PROBE/busy" || { touch "$PROBE/overlap"; exit 1; }; sleep 0.7; rmdir "$PROBE/busy"`

// Two check runs (two processes in real use: the lock is an flock on a
// shared file) never run a max-1 slot's steps at once; the second waits and
// its wait is not counted as the step's elapsed time.
func TestExecuteSlotCapsStepsAcrossRuns(t *testing.T) {
	slots, dir := t.TempDir(), t.TempDir()
	slot := &policy.Slot{Name: "race", Max: 1}
	hs := []*harness{newHarness(t), newHarness(t)}
	results := make([]*Result, len(hs))
	var wg sync.WaitGroup
	for i, h := range hs {
		wg.Add(1)
		go func(i int, h *harness) {
			defer wg.Done()
			e := h.env(context.Background())
			e.SlotDir = slots
			ss := steps(plan.Step{Name: "probe", Run: probe, Slot: slot, Env: map[string]string{"PROBE": dir}})
			res, err := Execute(e, h.runOf(ss))
			if err != nil {
				t.Error(err)
			}
			results[i] = res
		}(i, h)
	}
	wg.Wait()
	if _, err := os.Stat(filepath.Join(dir, "overlap")); err == nil {
		t.Fatal("two steps of a max-1 slot ran at once")
	}
	waited := 0
	for i, res := range results {
		if res == nil || !res.OK {
			t.Fatalf("run %d did not pass: %+v\n%s", i, res, hs[i].out.String())
		}
		if strings.Contains(hs[i].out.String(), "[WAIT] probe") {
			waited++
			if got := res.Steps[0].Elapsed; got > 1.2 {
				t.Errorf("waiting counted as elapsed: %.1fs", got)
			}
		}
	}
	if waited != 1 {
		t.Fatalf("%d runs waited for the slot, want 1", waited)
	}
}

// A step waiting for a slot stops waiting when the run is interrupted, and
// is not run.
func TestExecuteSlotWaitHonoursInterrupt(t *testing.T) {
	slots := t.TempDir()
	slot := &policy.Slot{Name: "race", Max: 1}
	release, err := acquireSlot(context.Background(), slots, slot, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	e := h.env(ctx)
	e.SlotDir = slots
	start := time.Now()
	res, err := Execute(e, h.runOf(steps(plan.Step{Name: "held", Run: "true", Slot: slot})))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Interrupted || res.Steps[0].Status != model.StepSkipped || time.Since(start) > 5*time.Second {
		t.Fatalf("interrupted=%v status=%s after %s", res.Interrupted, res.Steps[0].Status, time.Since(start))
	}
}

// A slot that cannot be taken for another reason than being full fails the
// step before it starts: the cap cannot be kept.
func TestExecuteSlotSetupErrorFailsTheStep(t *testing.T) {
	h := newHarness(t)
	e := h.env(context.Background())
	e.SlotDir = os.DevNull // not a directory
	res, err := Execute(e, h.runOf(steps(plan.Step{Name: "probe", Run: "echo executed", Slot: &policy.Slot{Name: "race", Max: 1}})))
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Steps[0].Status != model.StepFail || strings.Contains(res.Steps[0].Output, "executed") || !strings.Contains(res.Steps[0].Output, "take a 'race' slot") {
		t.Fatalf("ok=%v step=%+v\n%s", res.OK, res.Steps[0], h.out.String())
	}
}

// Neither does a step start when a lock file of its slot cannot be examined:
// nothing vouches that no step with another max holds it.
func TestExecuteSlotUnreadableLockFailsTheStep(t *testing.T) {
	h := newHarness(t)
	e := h.env(context.Background())
	e.SlotDir = t.TempDir()
	if err := os.Mkdir(slotPath(e.SlotDir, "race", 1), 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := Execute(e, h.runOf(steps(plan.Step{Name: "probe", Run: "echo executed", Slot: &policy.Slot{Name: "race", Max: 1}})))
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Steps[0].Status != model.StepFail || strings.Contains(res.Steps[0].Output, "executed") {
		t.Fatalf("ok=%v step=%+v\n%s", res.OK, res.Steps[0], h.out.String())
	}
}

// The lock directory belongs to the account, whatever environment gtrain
// was started with.
func TestDefaultSlotDirIgnoresTheEnvironment(t *testing.T) {
	want := defaultSlotDir()
	if want == "" {
		t.Skip("this account cannot be looked up")
	}
	other := t.TempDir()
	t.Setenv("HOME", other)
	t.Setenv("XDG_CACHE_HOME", other)
	t.Setenv("TMPDIR", other)
	if got := defaultSlotDir(); got != want {
		t.Fatalf("slot directory followed the environment: %s, was %s", got, want)
	}
	if _, err := holdSlot(context.Background(), "", &policy.Slot{Name: "race", Max: 1}, func() {}); err == nil {
		t.Fatal("took a slot without a slot directory")
	}
}

// On a disk that ignores case, "RACE.0.lock" is the file slot "race" locks,
// and the step holding it is seen under either spelling.
func TestSlotScanReadsNamesAsTheDiskDoes(t *testing.T) {
	dir := t.TempDir()
	release, err := acquireSlot(context.Background(), dir, &policy.Slot{Name: "RACE", Max: 1}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := os.Stat(slotPath(dir, "race", 0)); os.IsNotExist(err) {
		t.Skip("this disk tells RACE from race")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*slotPoll)
	defer cancel()
	if release, err := acquireSlot(ctx, dir, &policy.Slot{Name: "race", Max: 2}, func() {}); !errors.Is(err, context.DeadlineExceeded) {
		if err == nil {
			release()
		}
		t.Fatalf("a max-2 step ran beside the max-1 step holding the same file: %v", err)
	}
}

// Steps that give one slot name different maxima do not run together, in
// either order: the smaller cap holds while a policy change is under way.
func TestSlotsOfDifferentMaxNeverRunTogether(t *testing.T) {
	dir := t.TempDir()
	one, two := &policy.Slot{Name: "race", Max: 1}, &policy.Slot{Name: "race", Max: 2}
	blocked := func(s *policy.Slot) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 2*slotPoll)
		defer cancel()
		release, err := acquireSlot(ctx, dir, s, func() {})
		if err == nil {
			release()
		}
		return errors.Is(err, context.DeadlineExceeded)
	}
	take := func(s *policy.Slot) func() {
		release, err := acquireSlot(context.Background(), dir, s, func() {})
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	release := take(one)
	if !blocked(two) {
		t.Fatal("a max-2 step ran beside a max-1 step")
	}
	release()
	first, second := take(two), take(two)
	first() // leaves <name>.1.lock held by a max-2 step, <name>.0.lock free
	if !blocked(one) {
		t.Fatal("a max-1 step ran beside a max-2 step")
	}
	second()
	take(one)()
	// Another slot whose name starts with this one is not this slot.
	defer take(&policy.Slot{Name: "race.0", Max: 3})()
	if blocked(one) {
		t.Fatal("slot 'race.0' blocked slot 'race'")
	}
}

// TestSlotRunnerProcess is the child of TestSlotOutlivesAKilledRunner: a
// check run whose step holds the slot until told to stop. The step closes
// the descriptors it was started with; the slot is not among them.
func TestSlotRunnerProcess(t *testing.T) {
	dir := os.Getenv("GTRAIN_TEST_SLOT_RUNNER")
	if dir == "" {
		t.Skip("helper process of TestSlotOutlivesAKilledRunner")
	}
	h := newHarness(t)
	e := h.env(context.Background())
	e.SlotDir = dir
	_, _ = Execute(e, h.runOf(steps(plan.Step{Name: "worker", Slot: &policy.Slot{Name: "kill", Max: 1}, Env: map[string]string{"D": dir},
		Run: `exec 3>&- 4>&-; touch "$D/started"; while [ ! -f "$D/stop" ]; do sleep 0.05; done; touch "$D/stopped"`})))
}

// Killing gtrain does not free the slot while the step it started is still
// running; the slot comes back when that step ends.
func TestSlotOutlivesAKilledRunner(t *testing.T) {
	dir := t.TempDir()
	seen := func(name string) bool {
		for until := time.Now().Add(10 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return true
			}
		}
		return false
	}
	child := exec.Command(os.Args[0], "-test.run=^TestSlotRunnerProcess$")
	child.Env = append(os.Environ(), "GTRAIN_TEST_SLOT_RUNNER="+dir)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { _ = os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600) }
	defer stop()
	if !seen("started") {
		_ = child.Process.Kill()
		t.Fatal("the step did not start")
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	slot := &policy.Slot{Name: "kill", Max: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 2*slotPoll)
	defer cancel()
	if release, err := acquireSlot(ctx, dir, slot, func() {}); !errors.Is(err, context.DeadlineExceeded) {
		if err == nil {
			release()
		}
		t.Fatalf("took the slot of a step that is still running: %v", err)
	}
	stop()
	if !seen("stopped") {
		t.Fatal("the orphaned step did not stop")
	}
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := acquireSlot(ctx, dir, slot, func() {})
	if err != nil {
		t.Fatalf("the slot did not come back after the step ended: %v", err)
	}
	release()
}

// TestSlotHolderProcess is the child of TestSlotHoldsAcrossProcesses: it
// takes the slot, says so, and holds it until its stdin closes.
func TestSlotHolderProcess(t *testing.T) {
	dir := os.Getenv("GTRAIN_TEST_SLOT_DIR")
	if dir == "" {
		t.Skip("helper process of TestSlotHoldsAcrossProcesses")
	}
	if _, err := acquireSlot(context.Background(), dir, &policy.Slot{Name: "race", Max: 1}, func() {}); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("held\n")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

// The cap holds between processes, and a process that exits gives its slot
// back without releasing it.
func TestSlotHoldsAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	slot := &policy.Slot{Name: "race", Max: 1}
	child := exec.Command(os.Args[0], "-test.run=^TestSlotHolderProcess$")
	child.Env = append(os.Environ(), "GTRAIN_TEST_SLOT_DIR="+dir)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "held\n" {
		t.Fatalf("child did not take the slot: %q, %v", line, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*slotPoll)
	defer cancel()
	waited := false
	if _, err := acquireSlot(ctx, dir, slot, func() { waited = true }); !errors.Is(err, context.DeadlineExceeded) || !waited {
		t.Fatalf("took a slot another process holds: err=%v waited=%v", err, waited)
	}
	stdin.Close()
	_ = child.Wait()
	release, err := acquireSlot(context.Background(), dir, slot, func() {})
	if err != nil {
		t.Fatal(err)
	}
	release()
}
