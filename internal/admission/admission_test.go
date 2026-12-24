package admission

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

const unitCase = `acceptance:
  cases:
    - id: c1
      run: sh tests/c1.sh
      covers: ["billing/**"]
      harness: ["tests/c1.sh"]
      faults:
        - id: break
          edits: [{file: billing/retry.go, find: ok, replace: bad}]
        - id: env
          env: {BREAK: "1"}
`

const trunkPolicy = "judge_ref: v1\nacceptance:\n  require_cases: [\"billing/**\", \"api/**\"]\n"

const c1Script = "[ -z \"$BREAK\" ] && grep -q ok billing/retry.go\n"

type fixture struct {
	r    *testutil.Repo
	g    *gitx.Git
	st   *state.State
	base string // trunk commit the unit forked at
	wt   string
	head string
	rc   *ledger.Receipts
}

// newFixture: trunk with judge_ref v1, train/1 started on it, unit u1 that
// adds billing/retry.go, a case c1 and its harness.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	r := testutil.NewRepo(t)
	base := r.Commit(r.Root, map[string]string{".train/policy": trunkPolicy, "billing/retry.go": "bug\n"}, "chore: policy")
	r.Git("push", "-q", "origin", "main")
	r.Git("fetch", "-q", "origin")
	r.Branch("train/1", base)
	wt := r.AddWorktree("u1", "unit/u1", base)
	head := r.Commit(wt, map[string]string{
		".train/policy": "judge_ref: v1\n" + unitCase, "billing/retry.go": "ok\n", "tests/c1.sh": c1Script,
	}, "feat: retry")
	st := state.New()
	st.Units["u1"] = &state.Unit{Name: "u1", Branch: "unit/u1", Worktree: wt, ForkPoint: base, Status: state.UnitOpen, TargetTrain: "train/1"}
	st.Trains["train/1"] = &state.Train{Branch: "train/1", Base: "origin/main", BaseSHA: base, Status: state.TrainAssembling}
	return &fixture{r: r, g: gitx.New(r.Root, r.Env()), st: st, base: base, wt: wt, head: head,
		rc: &ledger.Receipts{Dir: filepath.Join(r.StateDir, "receipts")}}
}

func (f *fixture) deps(p *policy.Policy) Deps {
	if p == nil {
		p = policy.Default()
	}
	return Deps{State: f.st, Receipts: f.rc, Policy: p, Git: f.g, Prog: "gtrain",
		Plan: plan.Fixed(plan.Step{Name: "go-test", Run: "go test ./...", Level: plan.LevelUnit},
			plan.Step{Name: "web", Run: "pnpm test", Level: plan.LevelUnit, Paths: []string{"web/**"}},
			plan.Step{Name: "train-test", Run: "make test", Level: plan.LevelTrain})}
}

func (f *fixture) tree(rev string) string { return f.r.Git("rev-parse", rev+"^{tree}") }

func worktrees(t *testing.T, r *testutil.Repo) int {
	return len(strings.Split(r.Git("worktree", "list", "--porcelain"), "\n\n"))
}

func TestUnitInputGathersFacts(t *testing.T) {
	f := newFixture(t)
	before := worktrees(t, f.r)
	var planDirs []string
	d := f.deps(nil)
	inner := d.Plan
	d.Plan = func(dir string, files []string, level string) ([]plan.Step, error) {
		planDirs = append(planDirs, dir)
		return inner(dir, files, level)
	}
	in, err := Input(context.Background(), d, judge.GateBoard, model.UnitSubject("u1"))
	if err != nil {
		t.Fatal(err)
	}
	step := plan.Step{Name: "go-test", Run: "go test ./...", Level: plan.LevelUnit}
	if in.Content != f.tree(f.head) || in.Facts.Head != f.head || in.Train != "train/1" || in.Facts.Worktree != f.wt {
		t.Fatalf("content %s head %s train %s wt %s", in.Content, in.Facts.Head, in.Train, in.Facts.Worktree)
	}
	if want := []string{".train/policy", "billing/retry.go", "tests/c1.sh"}; !reflect.DeepEqual(in.Facts.Files, want) {
		t.Fatalf("files %v", in.Facts.Files)
	}
	if want := []judge.Required{{Name: "go-test", DefHash: step.Hash()}}; !reflect.DeepEqual(in.Required, want) {
		t.Fatalf("required %+v", in.Required)
	}
	if len(planDirs) != 1 || planDirs[0] != f.wt {
		t.Fatalf("a clean worktree at the head is the plan checkout: %v", planDirs)
	}
	if in.JudgeRef != "v1" || in.JudgeRefAt != f.base || in.Prog != "gtrain" || in.Facts.ContractInFork != nil {
		t.Fatalf("judge_ref %q at %s", in.JudgeRef, in.JudgeRefAt)
	}
	// A dirty worktree is not the head: the plan reads a throwaway checkout.
	f.r.WriteFile(f.wt, "billing/retry.go", "dirty\n")
	planDirs = nil
	if _, err := Input(context.Background(), d, judge.GateBoard, model.UnitSubject("u1")); err != nil {
		t.Fatal(err)
	}
	if len(planDirs) != 1 || planDirs[0] == f.wt {
		t.Fatalf("plan dir %v", planDirs)
	}
	if _, err := os.Stat(planDirs[0]); !errors.Is(err, os.ErrNotExist) || worktrees(t, f.r) != before {
		t.Fatalf("the throwaway checkout %s was not removed", planDirs[0])
	}
}

func TestInputLeavesTheRepositoryAsItIs(t *testing.T) {
	f := newFixture(t)
	stale := f.r.AddWorktree("stale", "stale", f.base)
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}
	f.r.WriteFile(f.wt, "billing/retry.go", "dirty\n") // the unit plan needs an export
	f.st.Trains["train/1"].Units = []model.TrainUnit{{Name: "u1"}}
	snapshot := func() string {
		idx, _ := os.ReadFile(filepath.Join(f.r.CommonDir(), "index"))
		return f.r.Git("worktree", "list", "--porcelain") + f.r.Git("for-each-ref") + f.r.Git("status", "--porcelain") + string(idx)
	}
	before := snapshot()
	d := f.deps(nil)
	for _, c := range []struct {
		gate judge.Gate
		subj model.Subject
	}{{judge.GateBoard, model.UnitSubject("u1")}, {judge.GateDispatch, model.TrainSubject("train/1")}, {judge.GateTrain, model.TrainSubject("train/1")}} {
		if _, err := Input(context.Background(), d, c.gate, c.subj); err != nil {
			t.Fatalf("%s: %v", c.gate, err)
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("gathering changed the repository:\n%s\n---\n%s", before, after)
	}
	if !strings.Contains(before, "prunable") {
		t.Fatalf("the stale registration is not visible:\n%s", before)
	}
}

func TestBoardNeedsATrain(t *testing.T) {
	f := newFixture(t)
	f.st.Units["u1"].TargetTrain = ""
	delete(f.st.Trains, "train/1")
	// With scheduled auto-rollover (default), GateBoard can judge an open unit
	// before any clock train exists because `board` opens the clock train on demand.
	if in, err := Input(context.Background(), f.deps(nil), judge.GateBoard, model.UnitSubject("u1")); err != nil || in.Train != "" {
		t.Fatalf("board gate with auto-rollover and no train: %q %v", in.Train, err)
	}
	// With auto-rollover disabled (manual train mode), GateBoard still requires an active train.
	d := f.deps(nil)
	noRollover := false
	pol := *d.Policy
	pol.Schedule.AutoRollover = &noRollover
	d.Policy = &pol
	if _, err := Input(context.Background(), d, judge.GateBoard, model.UnitSubject("u1")); err == nil || !strings.Contains(err.Error(), "no active train. Start one with: gtrain start <name>") {
		t.Fatalf("%v", err)
	}
	if in, err := Input(context.Background(), d, judge.GateUnit, model.UnitSubject("u1")); err != nil || in.Train != "" {
		t.Fatalf("unit gate without a train: %q %v", in.Train, err)
	}
}

func TestJudgeRefComesFromTheTrunkNotTheWorkTree(t *testing.T) {
	f := newFixture(t)
	f.r.Commit(f.wt, map[string]string{".train/policy": "judge_ref: v9\n" + unitCase}, "chore: try another judge")
	f.r.WriteFile(f.r.Root, ".train/policy", "judge_ref: v8\n")
	in, err := Input(context.Background(), f.deps(nil), judge.GateUnit, model.UnitSubject("u1"))
	if err != nil {
		t.Fatal(err)
	}
	if in.JudgeRef != "v1" || in.JudgeRefAt != f.base {
		t.Fatalf("judge_ref %q at %s, want v1 at the merge base %s", in.JudgeRef, in.JudgeRefAt, f.base)
	}
	v := judge.Evaluate(in)
	if !strings.Contains(v.Text(), "judge_ref v1 (policy at "+f.base[:7]+")") {
		t.Fatalf("the pinned ref is not shown:\n%s", v.Text())
	}
	// The trunk moves on: the merge base, not the trunk tip, pins the ref.
	f.r.Commit(f.r.Root, map[string]string{".train/policy": "judge_ref: v2\n"}, "chore: bump judge")
	f.r.Git("push", "-q", "origin", "main")
	f.r.Git("fetch", "-q", "origin")
	if in, err = Input(context.Background(), f.deps(nil), judge.GateUnit, model.UnitSubject("u1")); err != nil || in.JudgeRef != "v1" {
		t.Fatalf("judge_ref %q: %v", in.JudgeRef, err)
	}
}

func TestUnitHeadOfBoardedAndMissingUnits(t *testing.T) {
	f := newFixture(t)
	u := f.st.Units["u1"]
	archived := f.r.Commit(f.wt, map[string]string{"billing/later.go": "x\n"}, "feat: later")
	f.r.Git("update-ref", "refs/train/units/u1", f.head)
	u.Status, u.BoardedTrain = state.UnitBoarded, "train/1"
	head, wt, err := UnitHead(f.g, f.st, u)
	if err != nil || head != f.head || wt != "" {
		t.Fatalf("boarded: %s %q %v (worktree is at %s)", head, wt, err, archived)
	}
	f.r.Git("update-ref", "-d", "refs/train/units/u1")
	f.st.Trains["train/1"].Units = []model.TrainUnit{{Name: "u1", SourceHead: f.head}}
	if head, _, err = UnitHead(f.g, f.st, u); err != nil || head != f.head {
		t.Fatalf("source head: %s %v", head, err)
	}
	f.st.Trains["train/1"].Units = nil
	if head, wt, err = UnitHead(f.g, f.st, u); err != nil || head != archived || wt != f.wt {
		t.Fatalf("worktree fallback: %s %s %v", head, wt, err)
	}
	u.WorktreeRemoved = true
	if _, _, err = UnitHead(f.g, f.st, u); err == nil || !strings.Contains(err.Error(), "no worktree and no archived head") {
		t.Fatalf("missing head: %v", err)
	}
	if _, err := Input(context.Background(), f.deps(nil), judge.GateUnit, model.UnitSubject("nope")); err == nil ||
		!strings.Contains(err.Error(), "`gtrain spawn` or `gtrain adopt`") {
		t.Fatalf("unregistered: %v", err)
	}
	if _, err := Input(context.Background(), f.deps(nil), judge.GateUnit, model.TrainSubject("train/1")); err == nil {
		t.Fatal("a train judged by the unit gate")
	}
	if _, err := Input(context.Background(), f.deps(nil), judge.GateDispatch, model.UnitSubject("u1")); err == nil {
		t.Fatal("a unit judged by the dispatch gate")
	}
}

func TestContractInFork(t *testing.T) {
	f := newFixture(t)
	f.st.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: f.base}}
	in, err := Input(context.Background(), f.deps(nil), judge.GateBoard, model.UnitSubject("u1"))
	if err != nil || in.Facts.ContractInFork == nil || !*in.Facts.ContractInFork {
		t.Fatalf("contract at the fork point: %v %v", in.Facts.ContractInFork, err)
	}
	sealed := f.r.Commit(f.r.Root, map[string]string{"api/contract.go": "v2\n"}, "feat: contract")
	f.st.Contracts["train/1"].SHA = sealed
	if in, err = Input(context.Background(), f.deps(nil), judge.GateBoard, model.UnitSubject("u1")); err != nil || *in.Facts.ContractInFork {
		t.Fatalf("contract sealed after the fork: %v %v", in.Facts.ContractInFork, err)
	}
	v := judge.Evaluate(in)
	if v.Result != model.UNKNOWN || !strings.Contains(strings.Join(v.Remedy, "\n"), "gtrain rebase u1 --onto "+sealed) {
		t.Fatalf("%s", v.Text())
	}
}

func TestCasesAreReadFromTheUnitHead(t *testing.T) {
	f := newFixture(t)
	// The caller's policy (the main checkout, edited here) requires nothing;
	// the trunk policy at the merge base decides.
	p := policy.Default()
	f.r.WriteFile(f.r.Root, ".train/policy", "judge_ref: v1\n")
	f.r.Commit(f.wt, map[string]string{"api/x.go": "x\n", ".train/policy": "judge_ref: v1\n" + unitCase}, "feat: api, drop the requirement")
	in, err := Input(context.Background(), f.deps(p), judge.GateUnit, model.UnitSubject("u1"))
	if err != nil {
		t.Fatal(err)
	}
	hp, err := PolicyAt(f.g, "unit/u1")
	if err != nil {
		t.Fatal(err)
	}
	c := hp.Acceptance.Case("c1")
	if len(in.Facts.Cases) != 1 || in.Facts.Cases[0].ID != "c1" || in.Facts.Cases[0].CaseHash != c.Hash() ||
		in.Facts.Cases[0].HarnessHash == "" || !reflect.DeepEqual(in.Facts.Cases[0].Faults, []string{"break", "env"}) {
		t.Fatalf("cases %+v", in.Facts.Cases)
	}
	if !reflect.DeepEqual(in.Facts.Uncovered, []string{"api/x.go"}) {
		t.Fatalf("uncovered %v", in.Facts.Uncovered)
	}
	harness := in.Facts.Cases[0].HarnessHash
	f.r.Commit(f.wt, map[string]string{"billing/retry.go": "ok again\n"}, "fix: code only")
	if in, _ = Input(context.Background(), f.deps(p), judge.GateUnit, model.UnitSubject("u1")); in.Facts.Cases[0].HarnessHash != harness {
		t.Fatal("a code change changed the harness hash")
	}
	f.r.Commit(f.wt, map[string]string{"tests/c1.sh": c1Script + "true\n"}, "test: harness")
	if in, _ = Input(context.Background(), f.deps(p), judge.GateUnit, model.UnitSubject("u1")); in.Facts.Cases[0].HarnessHash == harness {
		t.Fatal("a harness change kept the harness hash")
	}
}

func TestHarnessHash(t *testing.T) {
	f := newFixture(t)
	if h, paths, err := HarnessHash(f.g, f.head, nil); h != "" || len(paths) != 0 || err != nil {
		t.Fatalf("no harness: %q %v %v", h, paths, err)
	}
	h, paths, err := HarnessHash(f.g, f.head, []string{"tests/**", "billing/*.go"})
	if err != nil || len(h) != 64 || !reflect.DeepEqual(paths, []string{"billing/retry.go", "tests/c1.sh"}) {
		t.Fatalf("%q %v %v", h, paths, err)
	}
	if h2, _, _ := HarnessHash(f.g, f.head, []string{"billing/*.go", "tests/**"}); h2 != h {
		t.Fatal("the hash depends on the glob order")
	}
	if h3, _, _ := HarnessHash(f.g, f.base, []string{"tests/**", "billing/*.go"}); h3 == h {
		t.Fatal("the base and the head hash alike")
	}
}

func TestTrainInputGathersForgeFacts(t *testing.T) {
	f := newFixture(t)
	tip := f.r.Commit(f.r.Root, map[string]string{"billing/retry.go": "ok\n"}, "train tip")
	f.r.Git("branch", "-f", "train/1", tip)
	f.r.Git("reset", "-q", "--hard", f.base)
	f.st.Trains["train/1"].Units = []model.TrainUnit{{Name: "u1"}}
	fk := forge.NewFake(forge.Forgejo)
	for _, head := range []string{"feat/a", "train/1", "sync/upstream", "feat/b"} {
		if _, err := fk.Create(context.Background(), forge.CreateRequest{Head: head, Base: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	f.st.Trains["feat/a"] = &state.Train{Branch: "feat/a"}
	f.st.Trains["feat/b"] = &state.Train{Branch: "feat/b", PR: model.PR{Number: 4}}
	for i := 0; i < 235; i++ {
		if _, err := fk.Create(t.Context(), forge.CreateRequest{Head: fmt.Sprintf("other/%d", i), Base: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	d := f.deps(nil)
	d.Forge = fk
	in, err := Input(context.Background(), d, judge.GateDispatch, model.TrainSubject("1"))
	if err != nil {
		t.Fatal(err)
	}
	if in.Subject != model.TrainSubject("train/1") || in.Content != f.tree(tip) || in.Facts.Head != tip {
		t.Fatalf("subject %s content %s", in.Subject, in.Content)
	}
	if in.Facts.OpenPRs != 2 || !reflect.DeepEqual(in.Facts.OpenPRList, []string{"#1 (feat/a)", "#4 (feat/b)"}) {
		t.Fatalf("open PRs %d %v", in.Facts.OpenPRs, in.Facts.OpenPRList)
	}
	if !reflect.DeepEqual(in.Facts.Files, []string{"billing/retry.go"}) || len(in.Required) != 1 || in.Required[0].Name != "train-test" {
		t.Fatalf("files %v required %+v", in.Facts.Files, in.Required)
	}
	if in.JudgeRef != "v1" {
		t.Fatalf("judge_ref %q", in.JudgeRef)
	}
	if v := judge.Evaluate(in); v.Result != model.FAIL || !strings.Contains(v.Text(), "WIP PR limit reached") {
		t.Fatalf("%s", v.Text())
	}

	fk.PRs[4].Head = ""
	if unknown, _ := Input(t.Context(), d, judge.GateDispatch, model.TrainSubject("1")); unknown.Facts.OpenPRs != -1 || judge.Evaluate(unknown).Result != model.UNKNOWN {
		t.Fatal("missing ownership must block dispatch")
	}
	fk.Err = map[string]error{"list": errors.New("tea: timeout")}
	if in, _ = Input(context.Background(), d, judge.GateDispatch, model.TrainSubject("train/1")); in.Facts.OpenPRs != -1 || in.Facts.ForgeError != "tea: timeout" {
		t.Fatalf("forge error: %d %q", in.Facts.OpenPRs, in.Facts.ForgeError)
	}
	d.Forge = nil
	if in, _ = Input(context.Background(), d, judge.GateDispatch, model.TrainSubject("train/1")); in.Facts.OpenPRs != -1 || in.Facts.ForgeError == "" {
		t.Fatalf("no forge: %d %q", in.Facts.OpenPRs, in.Facts.ForgeError)
	}
	d.Forge = forge.NewFake(forge.Unknown)
	if in, _ = Input(context.Background(), d, judge.GateDispatch, model.TrainSubject("train/1")); in.Facts.OpenPRs != -1 || !strings.Contains(in.Facts.ForgeError, "forge kind of this repository's remote is unknown") {
		t.Fatalf("unknown forge: %d %q", in.Facts.OpenPRs, in.Facts.ForgeError)
	} else if v := judge.Evaluate(in); v.Result != model.UNKNOWN || !strings.Contains(v.Text(), "open train PRs unknown: the forge kind") {
		t.Fatalf("an unknown forge must not count as zero open PRs:\n%s", v.Text())
	}

	// Merge: the PR head comes from the forge.
	f.st.Trains["train/1"].PR.Number = 1
	fk.Err = nil
	fk.Snapshots[1] = forge.Snapshot{Number: 1, HeadSHA: f.base}
	d.Forge = fk
	if in, err = Input(context.Background(), d, judge.GateMerge, model.TrainSubject("train/1")); err != nil || in.Facts.PRHead != f.base || in.Required != nil {
		t.Fatalf("merge: %s %+v %v", in.Facts.PRHead, in.Required, err)
	}
	if v := judge.Evaluate(in); !strings.Contains(v.Text(), "remote PR head "+f.base[:7]+" != local train "+tip[:7]) {
		t.Fatalf("%s", v.Text())
	}
	delete(fk.Snapshots, 1)
	if in, _ = Input(context.Background(), d, judge.GateMerge, model.TrainSubject("train/1")); in.Facts.PRHead != "" || in.Facts.ForgeError == "" {
		t.Fatalf("snapshot error: %q", in.Facts.ForgeError)
	}
	if _, err := Input(context.Background(), d, judge.GateTrain, model.TrainSubject("train/9")); err == nil {
		t.Fatal("unknown train")
	}
}

func TestRequiredFiltersByPaths(t *testing.T) {
	steps := []plan.Step{{Name: "a", Run: "a"}, {Name: "web", Run: "w", Paths: []string{"web/**"}}, {Name: "b", Run: "b", DefHash: "given"}}
	got := Required(steps, []string{"api/x.go"})
	want := []judge.Required{{Name: "a", DefHash: steps[0].Hash()}, {Name: "b", DefHash: "given"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if got := Required(steps, []string{"web/app.ts"}); len(got) != 3 {
		t.Fatalf("%+v", got)
	}
}
