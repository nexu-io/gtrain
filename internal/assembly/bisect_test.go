package assembly_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/assembly"
	"github.com/nexu-io/gtrain/internal/checkrun"
	"github.com/nexu-io/gtrain/internal/cli"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/testutil/clitest"
)

func TestRoundLimit(t *testing.T) {
	for n, want := range map[int]int{0: 1, 1: 1, 2: 2, 3: 3, 4: 3, 5: 4, 8: 4, 9: 5, 16: 5, 17: 6} {
		if got := assembly.RoundLimit(n); got != want {
			t.Errorf("RoundLimit(%d) = %d, want %d", n, got, want)
		}
	}
}

func TestSearchFindsEveryCulpritWithinTheBound(t *testing.T) {
	for n := 1; n <= 17; n++ {
		for c := -1; c < n; c++ {
			calls := 0
			res := assembly.Search(n, func(i int, rerun bool) assembly.Outcome {
				calls++
				if i >= c {
					return assembly.Fail
				}
				if rerun {
					t.Fatalf("n=%d c=%d: rerun of a passing probe %d", n, c, i)
				}
				return assembly.Pass
			})
			if res.Undecided || res.Culprit != c || res.Rounds > assembly.RoundLimit(n) {
				t.Fatalf("n=%d culprit %d: %+v (limit %d)", n, c, res, assembly.RoundLimit(n))
			}
			if c >= 0 && res.Good != c-1 {
				t.Fatalf("n=%d culprit %d: good %d", n, c, res.Good)
			}
			if calls > 2*res.Rounds {
				t.Fatalf("n=%d c=%d: %d probes for %d rounds", n, c, calls, res.Rounds)
			}
		}
	}
}

func TestSearchRerunsAFailingProbeOnce(t *testing.T) {
	// Unit 3 of 8 breaks the train; unit 1 flakes once.
	var trace []string
	flaked := false
	res := assembly.Search(8, func(i int, rerun bool) assembly.Outcome {
		trace = append(trace, fmt.Sprintf("%d%s", i, map[bool]string{true: "r"}[rerun]))
		switch {
		case i >= 3:
			return assembly.Fail
		case i == 1 && !flaked:
			flaked = true
			return assembly.Fail
		}
		return assembly.Pass
	})
	if res.Culprit != 3 || res.Undecided {
		t.Fatalf("%+v trace %v", res, trace)
	}
	// 3 fails twice (rerun), 1 recovers on its rerun, 2 passes.
	if got := strings.Join(trace, " "); got != "3 3r 1 1r 2" {
		t.Fatalf("trace %s", got)
	}
	if res.Rounds != 3 {
		t.Fatalf("rounds %d", res.Rounds)
	}
}

func TestSearchStopsUndecided(t *testing.T) {
	res := assembly.Search(6, func(i int, _ bool) assembly.Outcome {
		if i == 2 {
			return assembly.Undecided
		}
		return assembly.Fail
	})
	if !res.Undecided || res.Rounds != 1 {
		t.Fatalf("%+v", res)
	}
	res = assembly.Search(1, func(int, bool) assembly.Outcome { return assembly.Undecided })
	if !res.Undecided || res.Rounds != 1 {
		t.Fatalf("base probe: %+v", res)
	}
}

// Probing several boundaries of a round side by side blames the same unit
// as probing one at a time, in no more rounds.
func TestSearchWideFindsEveryCulprit(t *testing.T) {
	for jobs := 1; jobs <= 4; jobs++ {
		for n := 1; n <= 17; n++ {
			for c := -1; c < n; c++ {
				var mu sync.Mutex
				seen := map[int]int{}
				res := assembly.SearchWide(n, jobs, func(i int, rerun bool) assembly.Outcome {
					mu.Lock()
					seen[i]++
					mu.Unlock()
					if i >= c {
						return assembly.Fail
					}
					if rerun {
						t.Errorf("jobs=%d n=%d c=%d: rerun of a passing probe %d", jobs, n, c, i)
					}
					return assembly.Pass
				})
				one := assembly.Search(n, func(i int, _ bool) assembly.Outcome {
					if i >= c {
						return assembly.Fail
					}
					return assembly.Pass
				})
				if res.Undecided || res.Culprit != one.Culprit || res.Good != one.Good || res.Rounds > one.Rounds {
					t.Fatalf("jobs=%d n=%d culprit %d: %+v, one at a time %+v", jobs, n, c, res, one)
				}
				for i, k := range seen {
					if k > 2 {
						t.Fatalf("jobs=%d n=%d c=%d: boundary %d probed %d times", jobs, n, c, i, k)
					}
				}
			}
		}
	}
	// 16 units, 3 at a time: quarters twice instead of halving four times.
	res := assembly.SearchWide(16, 3, func(i int, _ bool) assembly.Outcome {
		if i >= 9 {
			return assembly.Fail
		}
		return assembly.Pass
	})
	if res.Culprit != 9 || res.Rounds != 2 {
		t.Fatalf("%+v", res)
	}
}

// The probes of a round really overlap, the rerun of a failing one is made
// alone, and a flake below the culprit blames nobody.
func TestSearchWideRunsARoundSideBySide(t *testing.T) {
	var mu sync.Mutex
	running, peak, peakRerun := 0, 0, 0
	flaked := false
	var gate sync.WaitGroup
	gate.Add(2) // the two first probes of round one wait for each other
	first := map[int]bool{}
	res := assembly.SearchWide(8, 2, func(i int, rerun bool) assembly.Outcome {
		mu.Lock()
		running++
		if rerun {
			peakRerun = max(peakRerun, running)
		} else {
			peak = max(peak, running)
		}
		wait := !rerun && len(first) < 2 && !first[i]
		if wait {
			first[i] = true
		}
		mu.Unlock()
		if wait {
			gate.Done()
			gate.Wait()
		}
		defer func() {
			mu.Lock()
			running--
			mu.Unlock()
		}()
		mu.Lock()
		defer mu.Unlock()
		switch {
		case i >= 6:
			return assembly.Fail
		case i == 1 && !flaked:
			flaked = true
			return assembly.Fail
		}
		return assembly.Pass
	})
	if res.Culprit != 6 || res.Undecided {
		t.Fatalf("%+v", res)
	}
	if peak != 2 || peakRerun != 1 {
		t.Fatalf("%d probes side by side (want 2), %d beside a rerun (want 1)", peak, peakRerun)
	}
	// An undecided probe below the first failure that holds stops the search.
	res = assembly.SearchWide(8, 2, func(i int, _ bool) assembly.Outcome {
		if i == 1 {
			return assembly.Undecided
		}
		return assembly.Fail
	})
	if !res.Undecided {
		t.Fatalf("%+v", res)
	}
}

// fiveAboard boards u1..u5, each adding its own file.
func fiveAboard(t *testing.T) (*fx, string) {
	f := newFx(t)
	tr := f.start("0.1", "")
	var all []string
	for i := 1; i <= 5; i++ {
		n := fmt.Sprintf("u%d", i)
		f.spawn(n, tr, "origin/main", map[string]string{n + ".txt": n + "\n"})
		all = append(all, n)
	}
	f.must(append([]string{"board"}, all...)...)
	return f, tr
}

func bisectEvent(t *testing.T, f *fx) model.BisectFinished {
	t.Helper()
	evs := f.events(model.TypeBisectFinished)
	if len(evs) != 1 {
		t.Fatalf("%d bisect.finished events", len(evs))
	}
	p, err := model.Decode[model.BisectFinished](evs[0])
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBisectNamesTheFirstFailingUnit(t *testing.T) {
	f, _ := fiveAboard(t)
	res := f.must("bisect", "--cmd", "test ! -e u3.txt")
	expect(t, res, 0, "First failing unit: `u3`", "passes up to : u2", "evict & fix  : gtrain drop u3 --restore-worktree\n")
	p := bisectEvent(t, f)
	if p.Result != "culprit" || p.Culprit != "u3" || p.Rounds > assembly.RoundLimit(5) || len(p.Logs) == 0 {
		t.Fatalf("bisect.finished = %+v", p)
	}
	if exists(f.r.WorktreeBase() + "/_check-0.1") {
		t.Fatal("throwaway checkout left behind")
	}
}

func TestBisectRerunsAFlakeAndNamesTheTrainWhenGiven(t *testing.T) {
	f, _ := fiveAboard(t)
	// Runs 1 and 2 are the head and its rerun; run 3 (u2, which is good)
	// fails once.
	cmd := `n=$(cat "$HOME/runs" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$HOME/runs"; [ $n -eq 3 ] && exit 1; test ! -e u3.txt`
	res := f.must("bisect", "--train", "0.1", "--jobs", "1", "--cmd", cmd)
	expect(t, res, 0, "'u2' failed; running it once more to rule out a flake...", "First failing unit: `u3`",
		"gtrain drop u3 --restore-worktree --train 0.1")
}

func TestBisectOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, cmd string
		extra     []string
		code      int
		out       string
		result    string
	}{
		{"head passes", "true", nil, 0, "train/0.1 passes at its head; nothing to bisect", "passes"},
		{"head flakes", `[ -e "$HOME/ran" ] && exit 0; touch "$HOME/ran"; exit 1`, nil, 0, "'u5' failed; running it once more to rule out a flake...\n", "passes"},
		{"base fails", "false", nil, 1, "The check already fails on the train base, before any unit.", "base-fails"},
		{"head undecided", "sleep 5", []string{"--timeout", "300ms"}, 2, "Bisect stopped before it started: the check could not decide at the head (step custom override check timed out).", "undecided"},
		{"probe undecided", `test -e u5.txt && exit 1; sleep 5`, []string{"--timeout", "300ms"}, 2, "Bisect stopped without blaming a unit after 1 round(s): step custom override check timed out.", "undecided"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := fiveAboard(t)
			expect(t, f.run(append([]string{"bisect", "--cmd", tc.cmd}, tc.extra...)...), tc.code, tc.out)
			if p := bisectEvent(t, f); p.Result != tc.result || p.Culprit != "" {
				t.Fatalf("bisect.finished = %+v", p)
			}
		})
	}
}

func TestBisectNeedsAPlanOrCmd(t *testing.T) {
	f, _ := fiveAboard(t)
	expect(t, f.run("bisect"), 1, "no check plan for this repository; pass `--cmd '<command>'`")
	if n := len(f.events(model.TypeBisectFinished)); n != 0 {
		t.Fatalf("%d bisect.finished events for a bisect that never ran", n)
	}
}

// noticeWriter collects output and closes seen when text first appears in it.
type noticeWriter struct {
	mu   sync.Mutex
	buf  strings.Builder
	text string
	seen chan struct{}
	once sync.Once
}

func (w *noticeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if strings.Contains(w.buf.String(), w.text) {
		w.once.Do(func() { close(w.seen) })
	}
	return len(p), nil
}

func (w *noticeWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// slotTaken reports whether every place of s under dir stays taken for wait.
func slotTaken(dir string, s *policy.Slot, wait time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	f, err := checkrun.HoldSlot(ctx, dir, s, func() {})
	if err != nil {
		return true
	}
	checkrun.DropSlot(f)
	return false
}

// A bisect probe of a step with a slot counts against the machine-wide cap
// like a check of it: it waits while the slot is busy, keeps it while the
// step's command runs, and gives it back.
func TestBisectRunsAStepUnderItsSlot(t *testing.T) {
	f, _ := fiveAboard(t)
	dir, slot := t.TempDir(), &policy.Slot{Name: "race", Max: 1}
	started, goOn := filepath.Join(f.r.Home, "started"), filepath.Join(f.r.Home, "go")
	// The first run waits for the test to look at the slot; later runs go
	// straight on.
	f.plan = plan.Fixed(plan.Step{Name: "race", Level: plan.LevelTrain, Slot: slot,
		Run: `touch "$HOME/started"; while [ ! -e "$HOME/go" ]; do sleep 0.05; done; test ! -e u3.txt`})

	busy, err := checkrun.HoldSlot(context.Background(), dir, slot, func() {})
	if err != nil {
		t.Fatal(err)
	}
	out := &noticeWriter{text: "[WAIT]", seen: make(chan struct{})}
	go func() { // free the slot once bisect says it waits for it
		select {
		case <-out.seen:
		case <-time.After(30 * time.Second):
		}
		checkrun.DropSlot(busy)
	}()

	held := make(chan bool, 1)
	go func() {
		defer os.WriteFile(goOn, nil, 0o644)
		for end := time.Now().Add(30 * time.Second); !exists(started); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				held <- false
				return
			}
		}
		held <- slotTaken(dir, slot, 300*time.Millisecond)
	}()

	o := f.options(f.r.Root, "TRAIN_AS="+me)
	o.SlotDir, o.Stdin, o.Stdout, o.Stderr = dir, strings.NewReader(""), out, out
	code := cli.Main(o, []string{"bisect"})
	expect(t, clitest.Result{Code: code, Stdout: out.String()}, 0, "[WAIT] race — all 1 'race' slot(s) on this machine are busy", "First failing unit: `u3`")
	if !<-held {
		t.Fatal("the slot was free while the step's command ran")
	}
	if slotTaken(dir, slot, 2*time.Second) {
		t.Fatal("bisect kept the slot after it ended")
	}
}

// A slot that cannot be taken leaves the probe undecided: the step does not
// run without its cap.
func TestBisectDoesNotRunAStepWithoutItsSlot(t *testing.T) {
	f, _ := fiveAboard(t)
	f.plan = plan.Fixed(plan.Step{Name: "race", Level: plan.LevelTrain, Slot: &policy.Slot{Name: "race", Max: 1},
		Run: `touch "$HOME/ran"`})
	o := f.options(f.r.Root, "TRAIN_AS="+me)
	o.SlotDir = os.DevNull // not a directory
	expect(t, clitest.Run(t, o, "bisect"), 2, "the check could not decide at the head (step race could not run: take a 'race' slot: ")
	if exists(filepath.Join(f.r.Home, "ran")) {
		t.Fatal("the step ran without its slot")
	}
}

// srcAboard boards u1..u5; u1, u3 and u5 change src/, which is all the
// plan's step reads, and u3 adds the file the step fails on. Every run of
// the step leaves a line in $HOME/runs.
func srcAboard(t *testing.T) *fx {
	f := newFx(t)
	f.plan = plan.Fixed(plan.Step{Name: "src is clean", Level: plan.LevelTrain, Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"},
		Run: `echo x >> "$HOME/runs"; test ! -e src/bad.txt`})
	tr := f.start("0.1", "")
	for i, files := range []map[string]string{
		{"src/a.txt": "a\n"}, {"docs/b.md": "b\n"}, {"src/bad.txt": "bad\n"}, {"docs/d.md": "d\n"}, {"src/e.txt": "e\n"},
	} {
		f.spawn(fmt.Sprintf("u%d", i+1), tr, "origin/main", files)
	}
	return f
}

func runsOf(f *fx) int {
	data, _ := os.ReadFile(filepath.Join(f.r.Home, "runs"))
	return strings.Count(string(data), "x")
}

// Units that change nothing the failing step reads are never probed: the
// step cannot tell the train with them from the train without them.
func TestBisectProbesOnlyUnitsThatChangeWhatTheStepReads(t *testing.T) {
	f := srcAboard(t)
	f.must("board", "u1", "u2", "u3", "u4", "u5")
	res := f.must("bisect", "--jobs", "1")
	expect(t, res, 0, "3 of 5 units change what the checked steps read: u1, u3, u5\n", "First failing unit: `u3`", "passes up to : u2")
	for _, never := range []string{"train up to 'u2'", "train up to 'u4'"} {
		if strings.Contains(res.Stdout, never) {
			t.Fatalf("probed a unit the step does not read (%s):\n%s", never, res.Stdout)
		}
	}
	// The head and its rerun, u1, u3 and its rerun.
	if got := runsOf(f); got != 5 {
		t.Fatalf("%d runs of the step, want 5:\n%s", got, res.Stdout)
	}
	if p := bisectEvent(t, f); p.Result != "culprit" || p.Culprit != "u3" {
		t.Fatalf("bisect.finished = %+v", p)
	}
}

// What the ledger already knows is not run again: the train check's failure
// on the head confirms the bisect's own failing probe, and a boundary whose
// inputs last passed in a train check is answered by that receipt.
func TestBisectUsesWhatTrainChecksRecorded(t *testing.T) {
	f := srcAboard(t)
	f.must("board", "u1", "u2")
	f.must("check", "--train")
	f.must("board", "u3", "u4", "u5")
	expect(t, f.run("check", "--train"), 1, "[FAIL] src is clean")
	before := runsOf(f)

	res := f.must("bisect", "--jobs", "1")
	expect(t, res, 0, "'src is clean' also failed in the recorded train check of this head: confirmed.",
		"[SKIP] train up to 'u1' — passed at ", "First failing unit: `u3`", "passes up to : u2")
	if strings.Contains(res.Stdout, "'u5' failed; running it once more") {
		t.Fatalf("the head was run a third time:\n%s", res.Stdout)
	}
	// The head once, u3 and its rerun.
	if got := runsOf(f) - before; got != 3 {
		t.Fatalf("%d runs of the step, want 3:\n%s", got, res.Stdout)
	}
}

// A step that reads the whole tree keeps every unit a candidate.
func TestBisectKeepsEveryUnitForAnUnreusableStep(t *testing.T) {
	f := srcAboard(t)
	f.plan = plan.Fixed(plan.Step{Name: "whole tree", Level: plan.LevelTrain, Reuse: policy.ReuseNone, Run: `test ! -e docs/d.md`})
	f.must("board", "u1", "u2", "u3", "u4", "u5")
	res := f.must("bisect")
	expect(t, res, 0, "First failing unit: `u4`", "passes up to : u3")
	if strings.Contains(res.Stdout, "units change what the checked steps read") {
		t.Fatalf("units were pruned for a step that is never reusable:\n%s", res.Stdout)
	}
}

// When no unit changes what the failing step reads, the base is what fails.
func TestBisectBlamesTheBaseWhenNoUnitReachesTheStep(t *testing.T) {
	f := srcAboard(t)
	f.plan = plan.Fixed(plan.Step{Name: "other dir", Level: plan.LevelTrain, Reuse: policy.ReuseInputFiles, Inputs: []string{"other/"}, Run: `false`})
	f.must("board", "u1", "u2", "u3")
	res := f.run("bisect")
	expect(t, res, 1, "0 of 3 units change what the checked steps read: none\n", "The check already fails on the train base, before any unit.")
	if p := bisectEvent(t, f); p.Result != "base-fails" {
		t.Fatalf("bisect.finished = %+v", p)
	}
}

// Side-by-side probes each get a checkout of their own, blame the same
// unit and leave nothing behind.
func TestBisectSideBySide(t *testing.T) {
	f, _ := fiveAboard(t)
	// A probe that finds another one running leaves a mark.
	cmd := `mkdir "$HOME/busy" 2>/dev/null || touch "$HOME/overlap"; sleep 0.4; rmdir "$HOME/busy" 2>/dev/null; test ! -e u4.txt`
	res := f.must("bisect", "--jobs", "3", "--cmd", cmd)
	expect(t, res, 0, "First failing unit: `u4`", "passes up to : u3", "['u4']")
	if !exists(filepath.Join(f.r.Home, "overlap")) {
		t.Fatalf("no two probes ran side by side:\n%s", res.Stdout)
	}
	left, _ := filepath.Glob(filepath.Join(f.r.WorktreeBase(), "_check-0.1*"))
	ops, _ := filepath.Glob(filepath.Join(f.r.WorktreeBase(), ".train-ops-*"))
	if len(left)+len(ops) != 0 {
		t.Fatalf("throwaway checkouts left behind: %v %v", left, ops)
	}
	if p := bisectEvent(t, f); p.Result != "culprit" || p.Culprit != "u4" || p.Rounds > 2 {
		t.Fatalf("bisect.finished = %+v", p)
	}
	expect(t, f.run("bisect", "--jobs", "0", "--cmd", "true"), 64, "--jobs must be at least 1")
}

// A probe of a round that could not decide stops the search wherever it
// sits, even above a boundary whose failure held.
func TestSearchWideStopsOnAnUndecidedProbeOfTheRound(t *testing.T) {
	var mu sync.Mutex
	reruns := 0
	res := assembly.SearchWide(5, 2, func(i int, rerun bool) assembly.Outcome {
		mu.Lock()
		defer mu.Unlock()
		if rerun {
			reruns++
		}
		switch i {
		case 0:
			return assembly.Fail // would be the culprit
		case 2:
			return assembly.Undecided
		}
		return assembly.Pass
	})
	if !res.Undecided || reruns != 0 {
		t.Fatalf("search = %+v after %d rerun(s), want undecided at once", res, reruns)
	}
}

func TestBisectStopsUndecidedWhenAHigherProbeOfTheRoundTimesOut(t *testing.T) {
	f, _ := fiveAboard(t)
	// u1 fails for good; the probe of u3 run beside it hangs.
	cmd := `if test -e u3.txt && test ! -e u5.txt; then sleep 5; fi; test ! -e u1.txt`
	expect(t, f.run("bisect", "--timeout", "400ms", "--cmd", cmd), 2, "Bisect stopped without blaming a unit")
	if p := bisectEvent(t, f); p.Result != "undecided" || p.Culprit != "" {
		t.Fatalf("bisect.finished = %+v", p)
	}
}

// Only a failure of the same step in a check of this train confirms the
// head: a --cmd check that failed under the name of a plan step does not.
func TestBisectDoesNotTakeAnotherChecksFailureForItsOwn(t *testing.T) {
	f, _ := fiveAboard(t)
	// Fails once at the head, then passes: a flake that the rerun rules out.
	f.plan = plan.Fixed(plan.Step{Name: plan.NameOverride, Level: plan.LevelTrain,
		Run: `if test -e u5.txt && test ! -e "$HOME/seen"; then touch "$HOME/seen"; exit 1; fi`})
	expect(t, f.run("check", "--train", "--cmd", "false"), 1)
	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 0, "running it once more to rule out a flake", "passes at its head")
	if strings.Contains(res.Stdout, "also failed in the recorded train check") {
		t.Fatalf("another check's failure confirmed the head:\n%s", res.Stdout)
	}
}

// The head is always run: what is on record never answers for it, and a
// --timeout applies to every probe.
func TestBisectRunsTheHeadWhateverIsOnRecord(t *testing.T) {
	f, _ := fiveAboard(t)
	f.plan = plan.Fixed(plan.Step{Name: "slow", Level: plan.LevelTrain,
		Reuse: policy.ReuseInputFiles, Inputs: []string{"u5.txt"}, Run: "sleep 1"})
	f.must("check", "--train")
	res := f.run("bisect", "--timeout", "100ms")
	expect(t, res, 2, "the check could not decide at the head (step slow timed out)")
	if strings.Contains(res.Stdout, "[SKIP]") {
		t.Fatalf("a recorded pass answered a probe under --timeout:\n%s", res.Stdout)
	}
}

func TestBisectRunsAHeadThatPassedOnRecord(t *testing.T) {
	f, _ := fiveAboard(t)
	f.plan = plan.Fixed(plan.Step{Name: "counted", Level: plan.LevelTrain,
		Reuse: policy.ReuseInputFiles, Inputs: []string{"u5.txt"}, Run: `echo x >> "$HOME/runs"`})
	f.must("check", "--train")
	before := runsOf(f)
	expect(t, f.must("bisect"), 0, "passes at its head")
	if got := runsOf(f) - before; got != 1 {
		t.Fatalf("the head was run %d time(s), want 1", got)
	}
}

// A step that is never reusable may read the history: a unit whose commits
// leave the tree as it was is still a boundary of its own.
func TestBisectKeepsAUnitThatLeavesTheTreeUnchanged(t *testing.T) {
	f := newFx(t)
	f.plan = plan.Fixed(plan.Step{Name: "history", Level: plan.LevelTrain,
		Reuse: policy.ReuseNone, Run: `test "$(git rev-list --count origin/main..HEAD)" -eq 0`})
	tr := f.start("0.1", "")
	wt := f.spawn("u1", tr, "origin/main", map[string]string{"extra.txt": "x\n"})
	f.r.GitIn(wt, "rm", "-q", "extra.txt")
	f.r.Commit(wt, nil, "revert: remove extra file")
	f.spawn("u2", tr, "origin/main", map[string]string{"other.txt": "x\n"})
	f.must("board", "u1", "u2")
	expect(t, f.run("bisect", "--jobs", "1"), 0, "First failing unit: `u1`")
}

// The culprit may be a unit that was never probed itself: nothing the step
// reads changes after it, so the head's failing probe is its own.
func TestBisectShowsTheHeadLogForAnUnprobedCulprit(t *testing.T) {
	f := newFx(t)
	f.plan = plan.Fixed(plan.Step{Name: "src is clean", Level: plan.LevelTrain, Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"},
		Run: `test ! -e src/bad.txt`})
	tr := f.start("0.1", "")
	for i, files := range []map[string]string{{"src/a.txt": "a\n"}, {"src/bad.txt": "bad\n"}, {"docs/c.md": "c\n"}} {
		f.spawn(fmt.Sprintf("u%d", i+1), tr, "origin/main", files)
	}
	f.must("board", "u1", "u2", "u3")
	res := f.must("bisect", "--jobs", "1")
	expect(t, res, 0, "First failing unit: `u2`", "passes up to : u1")
	if strings.Contains(res.Stdout, "train up to 'u2'") || !strings.Contains(res.Stdout, "bisect-0.1-u3-") ||
		!strings.Contains(res.Stdout, "failure log  : "+filepath.Join(f.r.StateDir, "logs")) {
		t.Fatalf("the culprit, never probed itself, needs the head's failure log:\n%s", res.Stdout)
	}
}

// A canceled bisect takes its side-by-side checkouts away too.
func TestBisectRemovesItsCheckoutsWhenCanceled(t *testing.T) {
	f, _ := fiveAboard(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o := f.options(f.r.Root, "TRAIN_AS="+me)
	o.Context = ctx
	done := make(chan clitest.Result, 1)
	go func() {
		done <- clitest.Run(t, o, "bisect", "--jobs", "2", "--cmd",
			`test -e u5.txt && exit 1; touch "$HOME/probe-$(basename "$PWD")"; sleep 30`)
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if started, _ := filepath.Glob(filepath.Join(f.r.Home, "probe-*")); len(started) == 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("two probes did not start: %+v", <-done)
		}
	}
	cancel()
	<-done
	left, _ := filepath.Glob(filepath.Join(f.r.WorktreeBase(), "_check-0.1*"))
	if list := f.r.Git("worktree", "list", "--porcelain"); len(left) != 0 || strings.Contains(list, "_check-0.1") {
		t.Fatalf("checkouts survived the cancellation: %v\n%s", left, list)
	}
	// Cut off is not an answer: nothing says the bisect ended undecided.
	if evs := f.events(model.TypeBisectFinished); len(evs) != 0 {
		t.Fatalf("a canceled bisect left a result on record: %+v", evs)
	}
}

// A checkout that git made before the add was cut off is taken away too.
func TestBisectRemovesACheckoutCutOffWhileItWasAdded(t *testing.T) {
	f, _ := fiveAboard(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH")
	}
	// The second lane's `worktree add` does its work, then hangs.
	bin := t.TempDir()
	shim := `#!/bin/sh
hit=
for a in "$@"; do
  case "$a" in */_check-0.1.2) hit=1 ;; esac
done
case " $* " in *" worktree add "*) ;; *) hit= ;; esac
if test -n "$hit"; then
  "$REAL_GIT" "$@" || exit $?
  touch "$HOME/add-ready"
  exec sleep 30
fi
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o := f.options(f.r.Root, "TRAIN_AS="+me, "REAL_GIT="+git, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	o.Context = ctx
	done := make(chan clitest.Result, 1)
	go func() { done <- clitest.Run(t, o, "bisect", "--jobs", "2", "--cmd", `test ! -e u5.txt`) }()
	for deadline := time.Now().Add(20 * time.Second); !exists(filepath.Join(f.r.Home, "add-ready")); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("the second lane did not start: %+v", <-done)
		}
	}
	cancel()
	<-done
	left, _ := filepath.Glob(filepath.Join(f.r.WorktreeBase(), "_check-0.1*"))
	if list := f.r.Git("worktree", "list", "--porcelain"); len(left) != 0 || strings.Contains(list, "_check-0.1") {
		t.Fatalf("a checkout survived the cancellation of its add: %v\n%s", left, list)
	}
}

// A --cmd check confirms nothing for the plan, even when a plan step has
// its name, command and environment.
func TestBisectDoesNotTakeACmdCheckOfTheSameDefinitionForItsOwn(t *testing.T) {
	f, _ := fiveAboard(t)
	// Fails twice at the head, then passes: the --cmd check and the probe
	// see the failures, the rerun does not.
	cmd := `test -e u5.txt || exit 0; n=$(cat "$HOME/count" 2>/dev/null || echo 0); echo $((n+1)) > "$HOME/count"; test "$n" -ge 2`
	f.plan = plan.Fixed(plan.Step{Name: plan.NameOverride, Level: plan.LevelTrain, Reuse: policy.ReuseNone, Run: cmd})
	expect(t, f.run("check", "--train", "--cmd", cmd), 1)
	expect(t, f.run("bisect", "--jobs", "1"), 0, "running it once more to rule out a flake", "passes at its head")
}

// Nor does a check of an earlier tip, whatever its tree: the commit under
// the bisect is another one.
func TestBisectDoesNotTakeACheckOfAnEarlierTipForItsOwn(t *testing.T) {
	f := newFx(t)
	cmd := `test -e trigger || exit 0; n=$(cat "$HOME/count" 2>/dev/null || echo 0); echo $((n+1)) > "$HOME/count"; test "$n" -ge 2`
	f.plan = plan.Fixed(plan.Step{Name: "history", Level: plan.LevelTrain, Reuse: policy.ReuseNone, Run: cmd})
	tr := f.start("0.1", "")
	f.spawn("u1", tr, "origin/main", map[string]string{"trigger": "x\n"})
	f.must("board", "u1")
	expect(t, f.run("check", "--train"), 1)
	old := f.r.RevParse(tr)
	wt := f.spawn("u2", tr, "origin/main", map[string]string{"extra": "x\n"})
	f.r.GitIn(wt, "rm", "-q", "extra")
	f.r.Commit(wt, nil, "revert: remove extra")
	f.must("board", "u2")
	if old == f.r.RevParse(tr) || f.r.RevParse(old+"^{tree}") != f.r.RevParse(tr+"^{tree}") {
		t.Fatal("expected a new tip with the same tree")
	}
	expect(t, f.run("bisect", "--jobs", "1"), 0, "running it once more to rule out a flake", "passes at its head")
}

// A later --cmd check does not hide the plan check that failed at the head.
func TestBisectFindsTheFailedCheckBehindACmdCheck(t *testing.T) {
	f, _ := fiveAboard(t)
	f.plan = plan.Fixed(plan.Step{Name: plan.NameOverride, Level: plan.LevelTrain, Reuse: policy.ReuseNone, Run: `test ! -e u5.txt`})
	expect(t, f.run("check", "--train"), 1)
	f.must("check", "--train", "--cmd", "true")
	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 0, "also failed in the recorded train check", "First failing unit: `u5`")
	if strings.Contains(res.Stdout, "running it once more") {
		t.Fatalf("the head was run twice with its failure on record:\n%s", res.Stdout)
	}
}

// A unit that only shortens a step's timeout stays a candidate: the step
// is cut off there, which the unit after it did not cause.
func TestBisectKeepsAUnitThatShortensAStepsTimeout(t *testing.T) {
	f := newFx(t)
	f.plan = nil
	config := func(timeout string) string {
		return fmt.Sprintf("version: 1\nchecks:\n  train:\n    - name: probe\n      run: 'test ! -e u2.txt || exit 1; sleep 1'\n      reuse: input-files\n      inputs: [u2.txt]\n      timeout: %s\n", timeout)
	}
	f.r.Commit(f.r.Root, map[string]string{".train/policy": config("3s")}, "chore: set train check")
	f.r.Git("push", "-q", "origin", "main")
	tr := f.start("0.1", "")
	f.spawn("u1", tr, "origin/main", map[string]string{".train/policy": config("300ms")})
	f.spawn("u2", tr, "origin/main", map[string]string{"u2.txt": "x\n"})
	f.must("board", "u1", "u2")
	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 2, "step probe timed out")
	if strings.Contains(res.Stdout, "First failing unit") {
		t.Fatalf("the unit after the shorter timeout was blamed:\n%s", res.Stdout)
	}
}

// A pass on record answers a boundary only when its run fits the step's
// timeout: one made under a longer --timeout proves nothing here.
func TestBisectDoesNotSkipOnAPassThatOutranTheTimeout(t *testing.T) {
	f := srcAboard(t)
	f.plan = plan.Fixed(plan.Step{Name: "probe", Level: plan.LevelTrain,
		Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"}, Timeout: 300 * time.Millisecond,
		Run: `test ! -e src/bad.txt || exit 1; sleep 1`})
	f.must("board", "u1", "u2")
	f.must("check", "--train", "--timeout", "3s")
	f.must("board", "u3")
	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 2, "step probe timed out")
	if strings.Contains(res.Stdout, "[SKIP]") {
		t.Fatalf("a pass that took longer than the timeout answered a probe:\n%s", res.Stdout)
	}
}

// Without --step too, a plan with nothing to run at the base (every step
// scoped to paths) is no error: the units are still pruned.
func TestBisectPrunesWhenThePlanIsEmptyAtTheBase(t *testing.T) {
	f := srcAboard(t)
	f.plan = func(dir string, files []string, level string) ([]plan.Step, error) {
		return plan.Resolve([]plan.Step{{Name: "src", Level: level, Paths: []string{"src/"},
			Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"}, Run: `test ! -e src/bad.txt`}}, dir, files)
	}
	f.must("board", "u1", "u2", "u3", "u4", "u5")
	expect(t, f.run("bisect", "--jobs", "1"), 0,
		"3 of 5 units change what the checked steps read: u1, u3, u5", "First failing unit: `u3`")
}

// Any --jobs is taken: a round never has more probes than units.
func TestBisectTakesAnyJobs(t *testing.T) {
	f, _ := fiveAboard(t)
	expect(t, f.run("bisect", "--jobs", "9223372036854775807", "--cmd", "test ! -e u2.txt"), 0, "First failing unit: `u2`")
}

// A step that could not start in the train check (no slot) is on its event
// as failed, but nothing was observed: it confirms no failure of the head.
func TestBisectDoesNotTakeAStepThatCouldNotStartForAFailure(t *testing.T) {
	f, _ := fiveAboard(t)
	f.plan = plan.Fixed(plan.Step{
		Name: "target", Level: plan.LevelTrain, Reuse: policy.ReuseNone,
		Slot: &policy.Slot{Name: "review", Max: 1},
		Run:  `if test -e u5.txt && test ! -e "$HOME/head-seen"; then touch "$HOME/head-seen"; exit 1; fi`,
	})
	o := f.options(f.r.Root, "TRAIN_AS="+me)
	o.SlotDir = os.DevNull
	expect(t, clitest.Run(t, o, "check", "--train"), 1, "take a 'review' slot")
	expect(t, f.run("bisect", "--jobs", "1"), 0, "running it once more to rule out a flake", "passes at its head")
}

// An inner test-runner timeout (e.g. `go test -timeout 2m` printing
// `panic: test timed out after ...` and exiting 2 before the outer step
// timeout fires) is treated as undecided, never blaming an innocent unit.
func TestBisectTreatsInnerTestTimeoutAsUndecided(t *testing.T) {
	f := srcAboard(t)
	f.plan = plan.Fixed(plan.Step{
		Name: "sample-race", Level: plan.LevelTrain, Reuse: policy.ReuseInputFiles, Inputs: []string{"src/"},
		Run: `if test -e src/bad.txt; then echo "panic: test timed out after 2m0s"; exit 2; fi`,
	})
	f.must("board", "u1", "u2", "u3")
	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 2, "hit inner test timeout")
	if strings.Contains(res.Stdout, "First failing unit") {
		t.Fatalf("inner test timeout blamed a unit:\n%s", res.Stdout)
	}
	if p := bisectEvent(t, f); p.Result != "undecided" || p.Culprit != "" {
		t.Fatalf("bisect.finished = %+v, want undecided with no culprit", p)
	}
}

func TestBisectExportsBisectAndFailFastEnv(t *testing.T) {
	f := srcAboard(t)
	envFile := filepath.Join(t.TempDir(), "env.txt")
	f.plan = plan.Fixed(plan.Step{
		Name:  "envcheck",
		Level: plan.LevelTrain,
		Reuse: policy.ReuseNone,
		Run:   fmt.Sprintf(`printf 'BISECT=%%s FAIL_FAST=%%s BASE=%%s\n' "$GTRAIN_BISECT" "$GTRAIN_FAIL_FAST" "$GTRAIN_BASE_SHA" > %q`, envFile),
	})
	f.must("board", "u1")
	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 0, "passes at its head")
	got, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	baseSHA := f.r.RevParse("origin/main")
	want := fmt.Sprintf("BISECT=1 FAIL_FAST=1 BASE=%s\n", baseSHA)
	if string(got) != want {
		t.Fatalf("bisect env = %q, want %q", string(got), want)
	}
}

func TestBisectHeadPassWritesReusableReceipt(t *testing.T) {
	f := srcAboard(t)
	step := plan.Step{
		Name:   "reusable-step",
		Level:  plan.LevelTrain,
		Reuse:  policy.ReuseInputFiles,
		Inputs: []string{"src/"},
		Run:    "true",
	}
	step.DefHash = step.Hash()
	f.plan = plan.Fixed(step)
	f.must("board", "u1")

	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 0, "passes at its head")

	tip := f.r.RevParse("train/0.1")
	tree := f.r.Git("rev-parse", tip+"^{tree}")
	l, err := ledger.Open(f.r.StateDir)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	rc, err := l.Receipts().Latest(tree, step.Name)
	if err != nil || rc == nil {
		t.Fatalf("expected PASS receipt from bisect head probe, got %+v err=%v", rc, err)
	}
	if rc.Result != model.PASS || rc.DefHash != step.DefHash || rc.InputKey == "" || rc.Commit != tip {
		t.Fatalf("unexpected receipt: %+v", rc)
	}
}

// A slotted (load-sensitive) step's failure during a concurrent train check
// must not waive the head confirmation rerun inside bisect.
func TestBisectDoesNotSkipHeadRerunForSlottedStep(t *testing.T) {
	f, _ := fiveAboard(t)
	// Fails on run 1 (train check) and run 2 (first bisect head probe), then
	// passes on run 3 (head confirmation rerun).
	cmd := `test -e u5.txt || exit 0; n=$(cat "$HOME/count" 2>/dev/null || echo 0); echo $((n+1)) > "$HOME/count"; test "$n" -ge 2`
	f.plan = plan.Fixed(plan.Step{
		Name:  "slotted-check",
		Level: plan.LevelTrain,
		Reuse: policy.ReuseNone,
		Slot:  &policy.Slot{Name: "sample-slot", Max: 2},
		Run:   cmd,
	})
	expect(t, f.run("check", "--train"), 1)
	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 0, "running it once more to rule out a flake", "passes at its head")
	if strings.Contains(res.Stdout, "also failed in the recorded train check") {
		t.Fatalf("slotted step waived head confirmation rerun:\n%s", res.Stdout)
	}
}

// When the exact head tree already passed a step on record, a later train-check
// failure must not waive bisect's head confirmation rerun.
func TestBisectDoesNotSkipHeadRerunWhenHeadAlreadyPassedOnRecord(t *testing.T) {
	f, _ := fiveAboard(t)
	// Run 1 passes (initial check --train), run 2 fails (re-check), run 3 fails
	// (first bisect head probe), run 4 passes (head confirmation rerun).
	cmd := `n=$(cat "$HOME/count" 2>/dev/null || echo 0); echo $((n+1)) > "$HOME/count"; test "$n" -eq 0 -o "$n" -ge 3`
	f.plan = plan.Fixed(plan.Step{
		Name:  "flaky-non-slotted",
		Level: plan.LevelTrain,
		Reuse: policy.ReuseNone,
		Run:   cmd,
	})
	f.must("check", "--train")
	expect(t, f.run("check", "--train"), 1)
	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 0, "running it once more to rule out a flake", "passes at its head")
	if strings.Contains(res.Stdout, "also failed in the recorded train check") {
		t.Fatalf("previously passing head waived confirmation rerun:\n%s", res.Stdout)
	}
}

// Even if a flaky reusable step fails both head probes while earlier units
// pass, bisect refuses to blame a unit whose exact tree already passed this
// step on record.
func TestBisectRefusesToBlameUnitWhenStepAlreadyPassedOnExactTree(t *testing.T) {
	f := newFx(t)
	// Pass during initial check --train; once trigger file exists, fail whenever
	// u3.txt is present (head), while passing on earlier boundaries.
	trigger := filepath.Join(t.TempDir(), "fail-head")
	cmd := fmt.Sprintf(`if test -e %q && test -e u3.txt; then exit 1; fi`, trigger)
	f.plan = plan.Fixed(plan.Step{
		Name:   "flaky-head",
		Level:  plan.LevelTrain,
		Reuse:  policy.ReuseInputFiles,
		Inputs: []string{"*.txt"},
		Run:    cmd,
	})
	tr := f.start("0.1", "")
	for _, u := range []string{"u1", "u2", "u3"} {
		f.spawn(u, tr, "origin/main", map[string]string{u + ".txt": "x\n"})
		f.must("board", u)
	}
	f.must("check", "--train")
	if err := os.WriteFile(trigger, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	expect(t, f.run("check", "--train", "--fresh"), 1)

	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 2, "already passed on this exact tree/inputs", "refusing to blame unit `u3`")
	if strings.Contains(res.Stdout, "First failing unit") {
		t.Fatalf("blamed an innocent unit despite an earlier PASS on the exact tree:\n%s", res.Stdout)
	}
	if p := bisectEvent(t, f); p.Result != "undecided" || p.Culprit != "" {
		t.Fatalf("bisect.finished = %+v, want undecided with no culprit", p)
	}
}

// Same guard for reusable steps: if an earlier PASS receipt already exists for
// the blamed unit's exact input key (even on a different tree after an
// unrelated unit boarded), bisect stops undecided rather than blaming it.
func TestBisectRefusesToBlameUnitWhenStepAlreadyPassedOnSameInputs(t *testing.T) {
	f := srcAboard(t)
	trigger := filepath.Join(t.TempDir(), "fail-src")
	cmd := fmt.Sprintf(`if test -e %q && test -e src/bad.txt; then exit 1; fi`, trigger)
	f.plan = plan.Fixed(plan.Step{
		Name:   "src-check",
		Level:  plan.LevelTrain,
		Reuse:  policy.ReuseInputFiles,
		Inputs: []string{"src/"},
		Run:    cmd,
	})
	// u1 touches src/, u2 touches docs/, u3 touches src/bad.txt.
	f.must("board", "u1", "u2", "u3")
	f.must("check", "--train")
	// Board u4 (docs/ only): new tree, identical src/ InputKey as u3.
	f.must("board", "u4")
	if err := os.WriteFile(trigger, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := f.run("bisect", "--jobs", "1")
	expect(t, res, 2, "already passed on this exact tree/inputs", "refusing to blame unit `u3`")
	if strings.Contains(res.Stdout, "First failing unit") {
		t.Fatalf("blamed an innocent unit despite an earlier PASS on identical inputs:\n%s", res.Stdout)
	}
	if p := bisectEvent(t, f); p.Result != "undecided" || p.Culprit != "" {
		t.Fatalf("bisect.finished = %+v, want undecided with no culprit", p)
	}
}
