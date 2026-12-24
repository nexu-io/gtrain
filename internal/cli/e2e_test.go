package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// End to end: one Go-managed train from start to land, in
// process, on a temporary repository, with the real judge, a fake runner
// (reviews) and a fake forge (PR, CI, merge).

const e2eAgent = "agent:claude-0e2e0e2e"

// e2ePolicy: a unit step every unit runs, one that fails for a unit that
// ships c/BROKEN, and a train step that needs the units' files. Shell
// steps, so the run is real and fast.
const e2ePolicy = `version: 1
checks:
  unit:
    - name: unit sanity
      run: test -f README.md
    - name: c sanity
      run: test ! -e c/BROKEN
      paths: [c/]
  train:
    - name: train sanity
      run: test -f a.txt
review:
  l1: {models: [gpt-example]}
  l2: {models: [gpt-example]}
`

// e2eForge is the fake forge whose push reaches origin and whose merge
// lands the PR on origin's main, as the real forge does.
type e2eForge struct {
	*forge.Fake
	r *testutil.Repo
}

func (f *e2eForge) Push(ctx context.Context, req forge.PushRequest) error {
	if err := f.Fake.Push(ctx, req); err != nil {
		return err
	}
	f.r.Git("push", "-q", "-f", "origin", req.Branch+":refs/heads/"+req.Branch)
	return nil
}

func (f *e2eForge) Merge(ctx context.Context, req forge.MergeRequest) error {
	head := f.Fake.PRs[req.Number]
	if err := f.Fake.Merge(ctx, req); err != nil {
		return err
	}
	if head != nil {
		f.r.Git("push", "-q", "origin", head.Head+":main")
	}
	return nil
}

type e2e struct {
	t      *testing.T
	r      *testutil.Repo
	l      *ledger.Ledger
	bin    string
	forge  *e2eForge
	runner *runner.Fake
	bg     sync.WaitGroup
	mu     sync.Mutex
	bgRes  []rvResult
}

func newE2E(t *testing.T) *e2e { t.Helper(); return newE2EWith(t, e2ePolicy) }

func newE2EWith(t *testing.T, pol string) *e2e {
	t.Helper()
	r := testutil.NewRepo(t)
	e := &e2e{t: t, r: r, bin: t.TempDir(), forge: &e2eForge{Fake: forge.NewFake(forge.Forgejo), r: r}}
	for _, n := range []string{"codex", "claude"} { // resolvable, never run
		if err := os.WriteFile(filepath.Join(e.bin, n), []byte("#!/bin/sh\nexit 97\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.runner = &runner.Fake{Respond: func(req runner.Request) (runner.Result, error) {
		return runner.Result{Label: req.Label(), Report: "Reviewed the diff against the spec.\nVERDICT: PASS\n"}, nil
	}}
	r.Commit(r.Root, map[string]string{".train/policy": pol}, "chore: add train policy")
	r.Git("push", "-q", "origin", "main")
	r.Git("fetch", "-q", "origin")
	var err error
	if e.l, err = ledger.Open(r.StateDir); err != nil {
		t.Fatal(err)
	}
	// `check` starts the L1 review as a detached `<exe> review --at`; here
	// it runs in process on its own goroutine with the same fakes.
	saved := review.Spawn
	review.Spawn = func(_ context.Context, argv []string, dir string, _ []string, _ string) (int, error) {
		e.bg.Add(1)
		go func() {
			defer e.bg.Done()
			res := e.run(dir, argv[1:]...)
			e.mu.Lock()
			e.bgRes = append(e.bgRes, res)
			e.mu.Unlock()
		}()
		return os.Getpid(), nil
	}
	t.Cleanup(func() { review.Spawn = saved })
	return e
}

func (e *e2e) run(dir string, args ...string) rvResult {
	var out, errb bytes.Buffer
	o := Options{Prog: "gtrain", Dir: dir, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errb,
		Env:    e.r.Env("PATH="+e.bin+":/usr/bin:/bin", "TRAIN_AS="+e2eAgent, "TRAIN_AUTO_REVIEW=1"),
		Runner: e.runner, Forge: e.forge, Sink: &sink.Fake{}}
	code := Main(o, args)
	return rvResult{Code: code, Stdout: out.String(), Stderr: errb.String()}
}

// must runs args in the main checkout and wants exit 0.
func (e *e2e) must(args ...string) rvResult {
	e.t.Helper()
	return e.want(0, args...)
}

func (e *e2e) want(code int, args ...string) rvResult {
	e.t.Helper()
	res := e.run(e.r.Root, args...)
	if res.Code != code {
		e.t.Fatalf("gtrain %s: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), res.Code, code, res.Stdout, res.Stderr)
	}
	return res
}

// waitReviews waits for the in-process background reviews.
func (e *e2e) waitReviews() {
	e.t.Helper()
	e.bg.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, res := range e.bgRes {
		if res.Code != 0 {
			e.t.Fatalf("background review: exit %d\n%s\n%s", res.Code, res.Stdout, res.Stderr)
		}
	}
	e.bgRes = nil
}

func (e *e2e) state() *state.State {
	e.t.Helper()
	st, err := e.l.State()
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

func (e *e2e) count(typ string) int {
	e.t.Helper()
	evs, err := e.l.Read()
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	var walk func([]model.Event)
	walk = func(evs []model.Event) {
		for _, ev := range evs {
			if ev.Type == typ {
				n++
			}
			walk(ev.Derived)
		}
	}
	walk(evs)
	return n
}

// spawn creates a unit and commits files in its worktree; it returns the
// worktree.
func (e *e2e) spawn(name string, files map[string]string, msg string, extra ...string) string {
	e.t.Helper()
	e.must(append([]string{"spawn", name, "--spec", "deliver " + name}, extra...)...)
	wt := e.state().Units[name].Worktree
	if wt == "" {
		e.t.Fatalf("unit %s has no worktree", name)
	}
	e.r.Commit(wt, files, msg)
	return wt
}

// verdict runs `verdict <subject>` and returns the exit code and output.
func (e *e2e) verdict(args ...string) rvResult {
	e.t.Helper()
	return e.run(e.r.Root, append([]string{"verdict"}, args...)...)
}

func e2eHas(t *testing.T, what, s string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			t.Fatalf("%s: missing %q in\n%s", what, sub, s)
		}
	}
}

var e2eRemedyLine = regexp.MustCompile(`(?m)^\s+(gtrain .+)$`)

// remedies are the commands under "remedy:" in a verdict's text.
func e2eRemedies(text string) []string {
	_, after, ok := strings.Cut(text, "remedy:\n")
	if !ok {
		return nil
	}
	var out []string
	for _, m := range e2eRemedyLine.FindAllStringSubmatch(after, -1) {
		out = append(out, m[1])
	}
	return out
}

func TestEndToEndOneGoTrainFromStartToLand(t *testing.T) {
	e := newE2E(t)

	// start, then a shared contract sealed on the empty train.
	e.must("start", "1.0")
	res := e.must("contract", "--open")
	m := regexp.MustCompile(`Opened contract worktree at: (\S+)`).FindStringSubmatch(res.Stdout)
	if m == nil {
		t.Fatalf("contract --open: %s", res.Stdout)
	}
	e.r.Commit(m[1], map[string]string{"contract.txt": "v1\n"}, "feat(contract): define the shared contract")
	e.must("contract", "--seal")
	if c := e.state().Contracts["train/1.0"]; c == nil || c.SHA == "" {
		t.Fatal("contract not sealed")
	}

	// Two units, b built on a.
	wtA := e.spawn("a", map[string]string{"a.txt": "a\n"}, "feat(a): add a")
	e.spawn("b", map[string]string{"b.txt": "b\n"}, "feat(b): add b", "--on", "a")
	if st := e.state(); strings.Join(st.Units["b"].DependsOn, ",") != "a" {
		t.Fatalf("b depends on %v", st.Units["b"].DependsOn)
	}

	// check a: receipts, and the L1 review started alongside (fake runner).
	res = e.must("check", "a")
	e2eHas(t, "check a", res.Stdout, "Checking unit 'a'", "L1 review of", "started alongside", "Unit 'a' check PASSED")
	e.waitReviews()
	headA := e.r.GitIn(wtA, "rev-parse", "HEAD")
	if rev := e.state().Units["a"].Review; rev == nil || rev.Verdict != model.VerdictPass || rev.SHA != headA {
		t.Fatalf("background review of a: %+v", rev)
	}
	if rc, err := e.l.Receipts().Latest(e.r.GitIn(wtA, "rev-parse", "HEAD^{tree}"), "unit sanity"); err != nil || rc == nil || rc.Result != model.PASS {
		t.Fatalf("unit receipt of a: %+v %v", rc, err)
	}
	e.want(0, "verdict", "a")

	// UNKNOWN after a content change; the printed remedies make it PASS.
	e.r.Commit(wtA, map[string]string{"a.txt": "a2\n"}, "feat(a): refine a")
	v := e.verdict("a")
	if v.Code != model.ExitUnknown {
		t.Fatalf("verdict after change: exit %d\n%s", v.Code, v.Stdout)
	}
	fixes := e2eRemedies(v.Stdout)
	if len(fixes) == 0 || fixes[0] != "gtrain check a" {
		t.Fatalf("remedies %q\n%s", fixes, v.Stdout)
	}
	for _, line := range fixes {
		argv, err := rmSplit(line)
		if err != nil {
			t.Fatal(err)
		}
		e.must(argv[1:]...)
		e.waitReviews()
	}
	e.want(0, "verdict", "a")

	// b: check without the background review, then an explicit review.
	e.must("check", "b", "--no-review")
	e.must("review", "b")
	// b waits for a: UNKNOWN on its dependency until a boards first.
	v = e.verdict("b")
	if v.Code != model.ExitUnknown {
		t.Fatalf("verdict b before a boards: %d\n%s", v.Code, v.Stdout)
	}
	e2eHas(t, "verdict b", v.Stdout, "gtrain board a --train 1.0")

	// A unit whose check fails is refused at the board gate (FAIL, exit 1),
	// then boarded with a recorded override.
	e.spawn("c", map[string]string{"c/BROKEN": "x\n"}, "feat(c): ship c")
	if res := e.run(e.r.Root, "check", "c", "--no-review"); res.Code != model.ExitFail {
		t.Fatalf("check c: %d\n%s%s", res.Code, res.Stdout, res.Stderr)
	}
	res = e.want(model.ExitFail, "board", "c")
	e2eHas(t, "board c refused", res.Stdout+res.Stderr, "FAIL")
	if e.state().Units["c"].Status != state.UnitOpen {
		t.Fatal("c boarded past a FAIL")
	}

	// board a and b in one command (b's dependency boards first).
	e.must("board", "a", "b")
	// Agent identities are refused --override; a human identity succeeds.
	e.want(model.ExitUsage, "board", "c", "--override", "--reason", "agent attempt")
	const e2eHuman = "human:tester"
	e.must("board", "c", "--as", e2eHuman, "--override", "--reason", "the unit check flags a known false positive")
	st := e.state()
	if len(st.Overrides) != 1 || st.Overrides[0].Result != model.FAIL || st.Overrides[0].Actor != e2eHuman {
		t.Fatalf("overrides %+v", st.Overrides)
	}
	e2eHas(t, "status", e.must("status").Stdout, "Overrides", "the unit check flags a known false positive")

	// drop --restore-worktree takes a unit off and gives its worktree back.
	e.spawn("d", map[string]string{"d.txt": "d\n"}, "feat(d): add d")
	e.must("check", "d", "--no-review")
	e.must("review", "d")
	headD := e.r.GitIn(e.state().Units["d"].Worktree, "rev-parse", "HEAD")
	e.must("board", "d")
	e.must("drop", "d", "--restore-worktree")
	st = e.state()
	if st.Train("train/1.0").HasUnit("d") || st.Units["d"].Status != state.UnitOpen {
		t.Fatalf("d after drop: status %s", st.Units["d"].Status)
	}
	if got := e.r.GitIn(st.Units["d"].Worktree, "rev-parse", "HEAD"); headD == "" || got != headD {
		t.Fatalf("restored worktree at %s, boarded head %s", got, headD)
	}

	// Train check, L2 coupling, dispatch through the fake forge.
	e2eHas(t, "check --train", e.must("check", "--train").Stdout, "integration check PASSED")
	e.must("coupling")
	e.want(0, "verdict", "train:train/1.0", "--gate", "dispatch")
	res = e.must("dispatch")
	e2eHas(t, "dispatch", res.Stdout, "Dispatched train/1.0 (3 units)")
	body, err := os.ReadFile(filepath.Join(e.r.StateDir, "logs", "go", "pr-body-1.0.md"))
	if err != nil {
		t.Fatal(err)
	}
	e2eHas(t, "PR body", string(body), "| `a` |", "| `b` |", "| `c` |", "## Gate Overrides",
		"**board** gate on `unit:c` passed despite FAIL by "+e2eHuman, "the unit check flags a known false positive")

	// Collecting goes on: a train stacked on the sealed one.
	e.must("start", "1.1", "--stack", "1.0")
	e.spawn("e", map[string]string{"e.txt": "e\n"}, "feat(e): add e", "--train", "1.1")
	e.must("check", "e", "--no-review")
	e.must("review", "e")
	e.must("board", "e", "--train", "1.1")
	// f forks from the tip of 1.1, above e: e is a positional dependency,
	// narrowed away by the clean check because f edits none of e's files.
	e.spawn("f", map[string]string{"f.txt": "f\n"}, "feat(f): add f", "--train", "1.1", "--from", "train/1.1")
	if st := e.state(); strings.Join(st.Units["f"].DependsOn, ",") != "e" {
		t.Fatalf("f depends on %v", st.Units["f"].DependsOn)
	}
	e2eHas(t, "check f", e.must("check", "f", "--no-review").Stdout,
		"Dependencies: built on none. Forked above e without editing what they changed, so it no longer waits on them.")
	if f := e.state().Units["f"]; len(f.DependsOn) != 0 || strings.Join(f.DepsPosition, ",") != "e" {
		t.Fatalf("f after narrowing: depends_on %v deps_position %v", f.DependsOn, f.DepsPosition)
	}

	// CI green at the PR head: the ci receipt, then the merge gate passes.
	tip := e.r.RevParse("train/1.0")
	pr := e.state().Train("train/1.0").PR.Number
	e.forge.Snapshots[pr] = forge.Snapshot{Number: pr, State: "OPEN", Mergeable: "true", HeadSHA: tip, HeadRef: "train/1.0", BaseRef: "main",
		Checks: []forge.Check{{Name: "ci/test", Bucket: forge.BucketPass}}}
	e.must("ci", "--train", "1.0")
	if rc, err := e.l.Receipts().Latest(e.r.GitIn(e.r.Root, "rev-parse", tip+"^{tree}"), model.CIReceiptCheck); err != nil || rc == nil || rc.Result != model.PASS {
		t.Fatalf("CI receipt %+v %v", rc, err)
	}
	e.want(0, "verdict", "train:train/1.0", "--gate", "merge")
	// pr --merge merges through the forge (which lands it on origin's
	// main) and lands the train; land replays the stacked child onto the
	// new main in process.
	res = e.must("pr", "--merge", "--train", "1.0")
	if len(e.forge.Merged) != 1 || e.forge.Merged[0].Style != "rebase" {
		t.Fatalf("merged %+v", e.forge.Merged)
	}
	e2eHas(t, "pr --merge", res.Stdout, "Merged PR #1 via rebase.", "Marked train/1.0 as LANDED", "Replaying it onto origin/main now.")
	st = e.state()
	child := st.Train("train/1.1")
	if st.Train("train/1.0").Status != state.TrainLanded || child.BaseSHA != tip || child.StaleReason != "" || child.ParentTrain != "" {
		t.Fatalf("after land: 1.0 %s, 1.1 base %s (want %s) stale %q parent %q", st.Train("train/1.0").Status, child.BaseSHA, tip, child.StaleReason, child.ParentTrain)
	}
	if got := e.r.Git("rev-parse", "train/1.1~1"); got != tip {
		t.Fatalf("1.1 not replayed onto the landed tip: parent %s, want %s", got, tip)
	}
	if e.r.Git("show", "train/1.1:e.txt") != "e" {
		t.Fatal("e lost in the replay")
	}
	// land again only repeats the cleanup.
	e2eHas(t, "land again", e.must("land", "--train", "1.0").Stdout, "Marked train/1.0 as LANDED")
	if n := e.count(model.TypeTrainLanded); n != 1 {
		t.Fatalf("%d train.landed events", n)
	}

	// replay --rules prints the diff against the current rules; stats
	// count the run.
	e2eHas(t, "replay", e.must("replay", "--rules", "1").Stdout, "Replayed", "under rules 1", "No difference.")
	var stats map[string]any
	if err := json.Unmarshal([]byte(e.must("stats", "--json").Stdout), &stats); err != nil {
		t.Fatalf("stats --json: %v", err)
	}
	e2eHas(t, "stats", e.must("stats").Stdout, "Overrides              : 1", "Train check pass rate  : 100%")
	for _, typ := range []string{model.TypeTrainStarted, model.TypeContractSealed, model.TypeUnitBoarded, model.TypeOverrideRecorded,
		model.TypeUnitDropped, model.TypeTrainDispatched, model.TypeCIObserved, model.TypePRMerged, model.TypeTrainLanded, model.TypeTrainRestacked} {
		if e.count(typ) == 0 {
			t.Errorf("no %s event", typ)
		}
	}
}

// A train the legacy writer manages (imported from state.json) is
// refused by Go write commands with exit 64.
// Board applies the policy's limits (rules.BoardLimits) before judging:
// a unit touching sensitive paths rides alone, and a full train takes no
// more units.
func TestEndToEndBoardLimits(t *testing.T) {
	e := newE2EWith(t, e2ePolicy+`schedule:
  enabled: false
budgets:
  train_capacity: {max: 2}
sensitive:
  paths: [secret/]
  ride_alone: true
`)
	e.must("start", "1.0")
	for _, n := range []string{"a", "b"} {
		e.spawn(n, map[string]string{n + ".txt": n + "\n"}, "feat("+n+"): add "+n)
	}
	e.spawn("s", map[string]string{"secret/key.txt": "s\n"}, "feat(s): rotate the key")
	e.spawn("c", map[string]string{"c.txt": "c\n"}, "feat(c): add c")

	e.must("check", "a", "--no-review")
	e.must("review", "a")
	e.must("board", "a")
	res := e.want(1, "board", "s")
	e2eHas(t, "board s", res.Stdout+res.Stderr, "unit 's' touches sensitive paths (secret/key.txt) and rides alone", "already carries 1 unit(s)")

	e.must("check", "b", "--no-review")
	e.must("review", "b")
	e.must("board", "b")
	res = e.want(1, "board", "c")
	e2eHas(t, "board c", res.Stdout+res.Stderr, "train/1.0 is full: it carries 2 unit(s) and takes at most 2", "budgets.train_capacity")
	if st := e.state(); st.Units["s"].Status != state.UnitOpen || st.Units["c"].Status != state.UnitOpen {
		t.Fatalf("refused units boarded: s %s, c %s", st.Units["s"].Status, st.Units["c"].Status)
	}
}

// A blocker fixed with a reproduction becomes a regression step: check runs
// it, and the unit gate wants its receipt.
func TestEndToEndFixedBlockerBecomesRegressionCheck(t *testing.T) {
	e := newE2E(t)
	e.must("start", "1.0")
	wt := e.spawn("r", map[string]string{"r.txt": "r\n"}, "feat(r): add r")
	e.must("check", "r", "--no-review")
	e.runner.Respond = func(req runner.Request) (runner.Result, error) {
		return runner.Result{Label: req.Label(), Report: "Unguarded.\n" +
			"FINDING: P1 | r.txt:1 | missing guard | category=crash | trigger=empty input | repro=test -f r/guard.txt | real-path=yes\nVERDICT: BLOCK\n"}, nil
	}
	e.want(1, "review", "r")

	e.r.Commit(wt, map[string]string{"r/guard.txt": "guard\n"}, "fix(r): guard r")
	e.runner.Respond = func(req runner.Request) (runner.Result, error) {
		return runner.Result{Label: req.Label(), Report: "Fixed.\nFINDING: none\nPRIOR: B1 | fixed | the guard exists\nVERDICT: PASS\n"}, nil
	}
	e.must("review", "r")
	v := e.verdict("r")
	if v.Code != 2 {
		t.Fatalf("verdict r after the fix: exit %d\n%s", v.Code, v.Stdout)
	}
	// Until the repro has passed once it gates nothing; the plan's own step
	// still wants its receipt.
	e2eHas(t, "verdict r", v.Stdout, "not gating, this repro has never passed on the unit: no receipt for this content", "gtrain check r")
	e2eHas(t, "check r", e.must("check", "r", "--no-review").Stdout, "[OK] regression: r.txt:1", "Unit 'r' check PASSED")
	e.want(0, "verdict", "r")
	// try at the unit level runs the gate's plan, the regression step with it;
	// the quick level is the policy's steps only.
	if got := e.run(wt, "try", "--level", "unit"); got.Code != 0 || !strings.Contains(got.Stdout, "regression: r.txt:1") {
		t.Fatalf("try --level unit: exit %d\n%s", got.Code, got.Stdout)
	}
	if got := e.run(wt, "try"); strings.Contains(got.Stdout, "regression:") {
		t.Fatalf("try at the quick level ran a regression step:\n%s", got.Stdout)
	}

	// Losing the guard again fails the regression step, on every later
	// check: a repro that passed once keeps gating after it fails, and
	// registering the unit again does not forget that it passed.
	e.must("adopt", wt)
	e.r.GitIn(wt, "rm", "-q", "r/guard.txt")
	e.r.GitIn(wt, "commit", "-q", "-m", "refactor(r): drop the guard")
	if got := e.run(wt, "try", "--level", "unit"); got.Code != 1 || !strings.Contains(got.Stdout, "FAIL ") || !strings.Contains(got.Stdout, "regression: r.txt:1") {
		t.Fatalf("try --level unit after the regression: exit %d\n%s", got.Code, got.Stdout)
	}
	e2eHas(t, "check r", e.want(1, "check", "r", "--no-review").Stdout, "[FAIL] regression: r.txt:1")
	e2eHas(t, "check r again", e.want(1, "check", "r", "--no-review", "--fresh").Stdout, "[FAIL] regression: r.txt:1")
	if v := e.verdict("r"); v.Code != 1 {
		t.Fatalf("verdict r after the regression: exit %d\n%s", v.Code, v.Stdout)
	}
}

// Two blockers at one place leave two repros under one step name; each is
// proved by its own pass, so the first keeps gating after the second passed.
func TestEndToEndReprosAtOnePlaceKeepTheirOwnProof(t *testing.T) {
	e := newE2E(t)
	e.must("start", "1.0")
	wt := e.spawn("r", map[string]string{"r.txt": "r\n"}, "feat(r): add r")
	e.must("check", "r", "--no-review")
	e.runner.Respond = func(req runner.Request) (runner.Result, error) {
		return runner.Result{Label: req.Label(), Report: "Unguarded.\n" +
			"FINDING: P0 | r.txt:1 | missing guard | category=crash | trigger=empty input | repro=test -f r/guard.txt | real-path=yes\n" +
			"FINDING: P1 | r.txt:1 | missing other guard | category=crash | trigger=empty input | repro=test -f r/other.txt | real-path=yes\nVERDICT: BLOCK\n"}, nil
	}
	e.want(1, "review", "r")
	e.r.Commit(wt, map[string]string{"r/guard.txt": "guard\n", "r/other.txt": "other\n"}, "fix(r): guard r")
	e.runner.Respond = func(req runner.Request) (runner.Result, error) {
		return runner.Result{Label: req.Label(), Report: "Fixed.\nFINDING: none\nPRIOR: B1 | fixed | the guard exists\nPRIOR: B2 | fixed | the other guard exists\nVERDICT: PASS\n"}, nil
	}
	e.must("review", "r")
	e2eHas(t, "check r", e.must("check", "r", "--no-review").Stdout, "Unit 'r' check PASSED")

	e.r.GitIn(wt, "rm", "-q", "r/guard.txt")
	e.r.GitIn(wt, "commit", "-q", "-m", "refactor(r): drop the guard")
	e2eHas(t, "check r", e.want(1, "check", "r", "--no-review").Stdout, "[FAIL] regression: r.txt:1")
}

// A repro that never passes (a reviewer's unsound command) is run and
// noted, and neither fails the check nor blocks boarding.
func TestEndToEndUnsoundReproGatesNothing(t *testing.T) {
	e := newE2E(t)
	e.must("start", "1.0")
	wt := e.spawn("r", map[string]string{"r.txt": "r\n"}, "feat(r): add r")
	e.must("check", "r", "--no-review")
	e.runner.Respond = func(req runner.Request) (runner.Result, error) {
		return runner.Result{Label: req.Label(), Report: "Unguarded.\n" +
			"FINDING: P1 | r.txt:1 | missing guard | category=crash | trigger=empty input | repro=test -f \"$UNSET_OVERLAY/guard.txt\" | real-path=yes\nVERDICT: BLOCK\n"}, nil
	}
	e.want(1, "review", "r")
	e.r.Commit(wt, map[string]string{"r/guard.txt": "guard\n"}, "fix(r): guard r")
	e.runner.Respond = func(req runner.Request) (runner.Result, error) {
		return runner.Result{Label: req.Label(), Report: "Fixed.\nFINDING: none\nPRIOR: B1 | fixed | the guard exists\nVERDICT: PASS\n"}, nil
	}
	e.must("review", "r")
	got := e.run(wt, "try", "--level", "unit")
	if got.Code != 1 || !strings.Contains(got.Stdout, "Failed step: regression: r.txt:1") {
		t.Fatalf("try with an unproved repro: exit %d\n%s", got.Code, got.Stdout)
	}
	e2eHas(t, "check r", e.must("check", "r", "--no-review").Stdout,
		"[NOTE] regression: r.txt:1 did not pass", "gates nothing", "Unit 'r' check PASSED")
	v := e.verdict("r")
	if v.Code != 0 {
		t.Fatalf("verdict r: exit %d\n%s", v.Code, v.Stdout)
	}
	e2eHas(t, "verdict r", v.Stdout, "not gating, this repro has never passed on the unit: failed (exit 1)")
	e.must("board", "r")
}

// A train step conditioned on a ref runs in `check --train` and is required
// by the dispatch gate, which plans the exported tip (no .git).
func TestEndToEndRefConditionedTrainStep(t *testing.T) {
	e := newE2EWith(t, strings.Replace(e2ePolicy, `  train:
`, `  train:
    - name: vendor sanity
      run: "true"
      when: [{ref: refs/remotes/origin/vendor/x}]
`, 1))
	e.r.Git("update-ref", "refs/remotes/origin/vendor/x", "HEAD")
	e.must("start", "1.0")
	e.spawn("a", map[string]string{"a.txt": "a\n"}, "feat(a): add a")
	e.must("check", "a", "--no-review")
	e.must("review", "a")
	e.must("board", "a")

	vendor := regexp.MustCompile(`check\s+vendor sanity\s+(\S+)`)
	before := e.verdict("train:train/1.0", "--gate", "dispatch")
	if m := vendor.FindStringSubmatch(before.Stdout); m == nil || m[1] != "UNKNOWN" {
		t.Fatalf("dispatch gate before check --train (exit %d):\n%s\n%s", before.Code, before.Stdout, before.Stderr)
	}
	e2eHas(t, "check --train", e.must("check", "--train").Stdout, "[OK] vendor sanity")
	after := e.verdict("train:train/1.0", "--gate", "dispatch")
	if m := vendor.FindStringSubmatch(after.Stdout); m == nil || m[1] != "PASS" {
		t.Fatalf("dispatch gate after check --train:\n%s", after.Stdout)
	}
}

// pass checks, reviews and boards a spawned unit.
func (e *e2e) pass(name string, board ...string) {
	e.t.Helper()
	e.must("check", name, "--no-review")
	e.must("review", name)
	e.must(append([]string{"board", name}, board...)...)
}

// A stacked train whose parent moved is replayed before check --train runs
// its plan and before dispatch pushes it.
func TestEndToEndStaleStackedTrainReplaysBeforeCheckAndDispatch(t *testing.T) {
	e := newE2E(t)
	e.must("start", "1.0")
	e.spawn("a", map[string]string{"a.txt": "a\n"}, "feat(a): add a")
	e.pass("a")
	// --force: stacked on a train still collecting, 1.1 has to follow it.
	e.must("start", "1.1", "--stack", "1.0", "--force", "--reason", "test stale replay")
	e.spawn("e", map[string]string{"e.txt": "e\n"}, "feat(e): add e", "--train", "1.1")
	e.pass("e", "--train", "1.1")

	// 1.0 moves under 1.1.
	e.spawn("b", map[string]string{"b.txt": "b\n"}, "feat(b): add b", "--train", "1.0")
	e.pass("b", "--train", "1.0")
	res := e.must("check", "--train", "1.1")
	e2eHas(t, "check --train 1.1", res.Stdout, "train/1.1 is stale (1 commit(s) behind train/1.0); replaying it first...", "integration check PASSED")
	tip := e.r.Git("rev-parse", "train/1.1")
	st := e.state()
	if st.Train("train/1.1").BaseSHA != e.r.Git("rev-parse", "train/1.0") || e.r.Git("ls-tree", "--name-only", tip, "b.txt") != "b.txt" {
		t.Fatalf("1.1 not replayed onto 1.0: base %s", st.Train("train/1.1").BaseSHA)
	}
	if c := st.TrainChecks[len(st.TrainChecks)-1]; c.Train != "train/1.1" || c.SHA != tip || !c.OK {
		t.Fatalf("train check ran on %s, the replayed tip is %s", c.SHA, tip)
	}
	e.must("coupling", "--train", "1.1")

	// 1.0 moves again: dispatch replays first, and the replayed tip has no
	// train check yet, so nothing is pushed.
	e.spawn("c", map[string]string{"c.txt": "c\n"}, "feat(c): add c", "--train", "1.0")
	e.pass("c", "--train", "1.0")
	res = e.run(e.r.Root, "dispatch", "--train", "1.1", "--allow-stacked-pr")
	if res.Code == 0 || !strings.Contains(res.Stdout+res.Stderr, "train/1.1 is stale (1 commit(s) behind train/1.0); replaying it first...") {
		t.Fatalf("dispatch of a stale train: exit %d\n%s\n%s", res.Code, res.Stdout, res.Stderr)
	}
	if out := e.r.Git("ls-remote", "origin", "refs/heads/train/1.1"); out != "" {
		t.Fatalf("pushed before its gate passed: %s", out)
	}
	res = e.must("check", "--train", "1.1")
	if strings.Contains(res.Stdout, "is stale") {
		t.Fatalf("replayed twice:\n%s", res.Stdout)
	}
	e.must("coupling", "--train", "1.1")
	e.must("dispatch", "--train", "1.1", "--allow-stacked-pr")
	tip = e.r.Git("rev-parse", "train/1.1")
	if out := e.r.Git("ls-remote", "origin", "refs/heads/train/1.1"); !strings.HasPrefix(out, tip) || e.r.Git("ls-tree", "--name-only", tip, "c.txt") != "c.txt" {
		t.Fatalf("pushed %q, the replayed tip is %s", out, tip)
	}
}

// Board judges a unit against the train named with --train, not its target;
// a sealed train refuses a non-fix before any git change; adopt records the
// positional dependencies below its fork point.
func TestEndToEndBoardTrainSealAndAdopt(t *testing.T) {
	e := newE2E(t)
	e.must("start", "1.0")
	e.spawn("a", map[string]string{"a.txt": "a\n"}, "feat(a): add a")
	e.pass("a")

	wt := filepath.Join(t.TempDir(), "g")
	e.r.Git("worktree", "add", "-q", "-b", "unit/g", wt, "train/1.0")
	e.r.Commit(wt, map[string]string{"g.txt": "g\n"}, "feat(g): add g")
	e.must("adopt", wt, "--base", "train/1.0")
	if g := e.state().Units["g"]; g == nil || strings.Join(g.DepsPosition, ",") != "a" || strings.Join(g.DependsOn, ",") != "a" {
		t.Fatalf("adopted g: %+v", g)
	}

	e.spawn("b", map[string]string{"b.txt": "b\n"}, "feat(b): add b", "--on", "a")
	e.must("check", "b", "--no-review")
	e.must("review", "b")
	e.spawn("c", map[string]string{"c.txt": "c\n"}, "feat(c): add c")
	e.must("seal", "1.0")
	e.must("start", "2.0")

	tip10, tip20 := e.r.Git("rev-parse", "train/1.0"), e.r.Git("rev-parse", "train/2.0")
	res := e.want(1, "board", "c", "--train", "1.0")
	e2eHas(t, "board c onto sealed 1.0", res.Stdout+res.Stderr,
		"train/1.0 is sealed: it only takes fixes and drops. If this unit fixes what is on it, pass --fix; otherwise board it onto train/2.0 (`--train 2.0`).")

	// a is aboard 1.0 (b's target), not 2.0.
	e2eHas(t, "board b --train 2.0", e.want(2, "board", "b", "--train", "2.0").Stdout,
		"not aboard train/2.0; board it first", "gtrain board a --train 2.0")
	st := e.state()
	if e.r.Git("rev-parse", "train/1.0") != tip10 || e.r.Git("rev-parse", "train/2.0") != tip20 ||
		st.Units["b"].Status != state.UnitOpen || st.Units["c"].Status != state.UnitOpen || st.PendingBoard != nil {
		t.Fatalf("a refused board changed git or state: b %s c %s", st.Units["b"].Status, st.Units["c"].Status)
	}
}

func TestEndToEndRefusesLegacyManagedTrain(t *testing.T) {
	e := newE2E(t)
	base := e.r.RevParse("main")
	e.r.Branch("train/0.9", "main")
	py := map[string]any{
		"version": 1, "active_train": "train/0.9",
		"trains": map[string]any{"train/0.9": map[string]any{"branch": "train/0.9", "base": "origin/main", "base_sha": base,
			"status": "assembling", "units": []any{}, "created_at": "2026-11-01T08:00:00Z"}},
		"units": map[string]any{},
	}
	data, err := json.Marshal(py)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.r.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.r.StateDir, "state.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	e2eHas(t, "status", e.must("status").Stdout, "train/0.9")
	res := e.want(model.ExitUsage, "seal", "0.9")
	e2eHas(t, "seal", res.Stderr, "legacy state")
	res = e.want(model.ExitUsage, "check", "--train", "0.9")
	e2eHas(t, "check --train", res.Stderr, "legacy state")
	if st := e.state(); st.Train("train/0.9").Owner != state.OwnerPython || st.Train("train/0.9").Sealed() {
		t.Fatalf("python train after refusals: %+v", st.Train("train/0.9"))
	}
}

func TestCarryBlockerIntoOwnerOverride(t *testing.T) {
	for _, name := range []string{"carry", "stale-l1"} {
		t.Run(name, func(t *testing.T) {
			e := newE2E(t)
			e.must("start", "carry-train")
			wt := e.spawn(name, map[string]string{"a.txt": "new"}, "add a")
			e.must("check", name, "--no-review")
			e.want(1, "review", name, "--record", "block", "--reviewer", "opus", "--finding", "P1 | a.go:1 | historical crash | category=crash | trigger=empty input | repro=false | real-path=yes")
			if name == "carry" {
				e.want(1, "review", name, "--record", "block", "--reviewer", "opus")
			} else {
				e.r.Commit(wt, map[string]string{"b.txt": "unrelated"}, "add b")
				e.must("check", name, "--no-review")
			}
			e.must("board", name, "--as", "human:tester", "--override", "--reason", "owner accepts")
			var r struct {
				Totals struct {
					Overridden int `json:"overridden_while_open"`
				} `json:"totals"`
			}
			if err := json.Unmarshal([]byte(e.must("stats", "--unit", name, "--json").Stdout), &r); err != nil || r.Totals.Overridden != 1 {
				t.Fatalf("blocker at owner override: %+v, %v", r, err)
			}
		})
	}
}
