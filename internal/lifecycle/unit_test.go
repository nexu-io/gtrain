package lifecycle_test

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

func TestSpawn(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	base := s.r.RevParse("train/1.0")
	wt := s.unitDir("u1")

	s.expect(1, []string{"spawn", "bad name"}, "invalid unit name 'bad name'")
	s.expect(0, []string{"spawn", "u1", "--scope", "seed,cli", "--spec", "Fix the seed count"},
		"Spawned unit 'u1':", "  worktree : "+wt, "  branch   : unit/u1 (from "+base[:10]+" -> train train/1.0)",
		"  scopes   : seed, cli", "  spec     : Fix the seed count",
		"Commit atomic English commit(s); run `gtrain check u1` before reporting back.")
	u := s.state().Units["u1"]
	if u.Status != state.UnitOpen || u.ForkPoint != base || u.Worktree != wt || u.Spec != "Fix the seed count" || !reflect.DeepEqual(u.Scopes, []string{"seed", "cli"}) {
		t.Fatalf("unit %+v", u)
	}
	if got := s.r.Git("config", "branch.unit/u1.pushRemote"); got != "BLOCKED_USE_TRAIN_BOARD_AND_DISPATCH" {
		t.Fatalf("pushRemote %q", got)
	}
	s.expect(1, []string{"spawn", "u1"}, "unit 'u1' is already open at "+wt)

	// A shared scope is a note, not a refusal.
	s.expect(0, []string{"spawn", "u2", "--scope", "seed"}, "note: shares scope with open unit(s) u1 (seed)")

	// --on forks from the units it builds on.
	h1 := s.r.Commit(wt, map[string]string{"a.txt": "a\n"}, "feat: a")
	s.expect(1, []string{"spawn", "u3", "--on", "nope"}, "--on nope: no such unit")
	s.expect(1, []string{"spawn", "u3", "--on", "u1", "--from", "main"}, "--on and --from cannot be combined")
	s.expect(0, []string{"spawn", "u3", "--on", "u1"}, "  built on : u1 (boards only after it)")
	u3 := s.state().Units["u3"]
	if u3.ForkPoint != h1 || !reflect.DeepEqual(u3.DepsNamed, []string{"u1"}) || u3.DepHeads["u1"] != h1 {
		t.Fatalf("u3 %+v", u3)
	}
	h2 := s.r.Commit(s.unitDir("u2"), map[string]string{"b.txt": "b\n"}, "feat: b")
	s.must("spawn", "u4", "--on", "u1,u2")
	u4 := s.state().Units["u4"]
	if s.r.GitIn(s.unitDir("u4"), "rev-list", "--count", h1+"..HEAD") != "1" || u4.ForkPoint != s.r.GitIn(s.unitDir("u4"), "rev-parse", "HEAD") {
		t.Fatalf("u4 does not carry u2's commit above u1: fork %s", u4.ForkPoint)
	}
	_ = h2

	// A spec file wins over --spec.
	s.r.WriteFile(s.r.Root, "spec.md", "  From a file  \n")
	s.must("spawn", "u5", "--spec", "inline", "--spec-file", "spec.md")
	if got := s.state().Units["u5"].Spec; got != "From a file" {
		t.Fatalf("spec %q", got)
	}
	s.expect(1, []string{"spawn", "u6", "--spec-file", "missing.md"}, "spec file not found: missing.md")
}

func TestSpawnKeepsBoardedAndReplacesLanded(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.r.Commit(s.unitDir("u1"), map[string]string{"a.txt": "a\n"}, "feat: a")
	s.record(model.UnitSubject("u1"), model.UnitBoarded{Train: "train/1.0", Entry: model.TrainUnit{Name: "u1"}})
	s.r.Git("worktree", "remove", "--force", s.unitDir("u1"))

	// Refuse to reuse a name while its commits remain on a train.
	s.expect(1, []string{"spawn", "u1"}, "unit 'u1' is boarded on train/1.0; a new unit of that name would hide it until it lands.",
		"`gtrain drop u1 --restore-worktree`")

	// A landed Go unit's name may be reused; its history carries over.
	s.must("spawn", "old", "--spec", "first")
	s.must("note", "old", "remember the cache", "--as", "agent:codex-aaaa1111")
	s.record(model.UnitSubject("old"), model.UnitLanded{Train: "train/1.0"})
	s.r.Git("worktree", "remove", "--force", s.unitDir("old"))
	s.expect(0, []string{"spawn", "old", "--spec", "again"}, "  replaces : the landed unit 'old' of the same name; its review history, contacts and notes carry over")
	if u := s.state().Units["old"]; u.Status != state.UnitOpen || u.Spec != "again" || u.Contacts["agent:codex-aaaa1111"].LastCmd != "note" {
		t.Fatalf("old %+v", u)
	}

	// legacy-managed units remain read-only, landed or not.
	s.importPython(model.ImportUnit, "py", map[string]any{"name": "py", "status": "evicted", "branch": "unit/py"})
	s.expect(64, []string{"spawn", "py"}, "unit py is managed by legacy state")
	s.importPython(model.ImportUnit, "pyl", map[string]any{"name": "pyl", "status": "landed", "branch": "unit/pyl"})
	s.expect(64, []string{"spawn", "pyl"}, "unit pyl is managed by legacy state")
	w := s.r.AddWorktree("pyl", "feat/pyl", "main")
	s.expect(64, []string{"adopt", w}, "unit pyl is managed by legacy state")
}

func TestSpawnKeepsAnUnownedBranch(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.r.Branch("unit/x", "main")
	tip := s.r.Commit(s.r.AddWorktree("side", "side", "main"), map[string]string{"s.txt": "s\n"}, "wip: side work")
	s.r.Git("branch", "-f", "unit/x", tip)
	s.expect(1, []string{"spawn", "x"}, "git branch unit/x already exists and no unit of that name owns it")
	if got := s.r.RevParse("unit/x"); got != tip {
		t.Fatalf("unit/x moved to %s", got)
	}
	if exists(s.unitDir("x")) {
		t.Fatal("refused spawn left a worktree")
	}
}

func TestAdopt(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	base := s.r.RevParse("train/1.0")
	s.must("spawn", "managed", "--spec", "x")

	w1 := s.r.AddWorktree("w1", "feat/w1", base)
	s.r.Commit(w1, map[string]string{"seed/a.go": "package seed\n"}, "feat: a")
	w2 := s.r.AddWorktree("w2", "feat/w2", base)
	s.r.Commit(w2, map[string]string{"b.txt": "b\n"}, "feat: b")
	s.r.Commit(s.r.Root, map[string]string{"m.txt": "m\n"}, "chore: main moves")
	s.r.GitIn(w2, "merge", "-q", "--no-ff", "-m", "merge main", "main")
	s.r.Commit(w2, map[string]string{"c.txt": "c\n"}, "feat: c")

	res := s.expect(0, []string{"adopt", "--all"}, "  adopted w1", "branch=feat/w1 ahead=1",
		"Adopted 1 worktree unit(s) onto train/1.0.")
	if want := "[skip] unit 'w2' (feat/w2) has 1 merge commit(s) in"; !strings.Contains(res.Stderr, want) {
		t.Fatalf("stderr %q lacks %q", res.Stderr, want)
	}
	st := s.state()
	if u := st.Units["w1"]; u == nil || u.ForkPoint != base || u.Branch != "feat/w1" {
		t.Fatalf("w1 %+v", u)
	}
	if n := len(s.events(model.TypeUnitAdopted)); n != 1 {
		t.Fatalf("--all re-adopted managed worktrees: %d adoptions", n)
	}
	s.expect(1, []string{"adopt", "w2"}, "rebase linearly onto")
	s.expect(1, []string{"adopt", "nope"}, "worktree not found: nope")

	// A boarded unit whose worktree is still there is never reopened.
	s.record(model.UnitSubject("w1"), model.UnitBoarded{Train: "train/1.0", Entry: model.TrainUnit{Name: "w1"}})
	s.expect(1, []string{"adopt", "w1"}, "unit 'w1' is boarded on train/1.0; adopting it would reopen it")
	s.must("adopt", "--all")
	if u := s.state().Units["w1"]; u.Status != state.UnitBoarded {
		t.Fatalf("adopt --all reopened boarded w1: %s", u.Status)
	}

	// Never while its worker may still write to the worktree.
	s.record(model.UnitSubject("managed"), model.UnitRunStarted{Runner: "codex", Model: "m", PID: os.Getpid(), Log: "/tmp/r.log", Attempt: 1})
	s.expect(1, []string{"adopt", "managed"}, "unit 'managed' has worker run 1 recorded without its end (pid ")
	s.record(model.UnitSubject("managed"), model.UnitRunFinished{ExitCode: 1})

	// Explicit adopt with a spec.
	s.expect(0, []string{"adopt", "managed", "--spec", "new spec"}, "  adopted managed")
	if got := s.state().Units["managed"].Spec; got != "new spec" {
		t.Fatalf("spec %q", got)
	}
}

func TestAdoptOnAStackedTrainForksFromItsBase(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.r.Commit(s.unitDir("u1"), map[string]string{"a.txt": "a\n"}, "feat: a")
	// Put u1's commit on train/1.0 as a board would.
	s.r.Git("branch", "-f", "train/1.0", "unit/u1")
	s.must("seal")
	s.must("start", "1.1", "--stack")
	floor := s.r.RevParse("train/1.1")
	w := s.r.AddWorktree("w", "feat/w", floor)
	s.r.Commit(w, map[string]string{"w.txt": "w\n"}, "feat: w")
	s.must("adopt", "w")
	if u := s.state().Units["w"]; u.ForkPoint != floor || u.TargetTrain != "train/1.1" {
		t.Fatalf("w forks from %s, want the stacked train's floor %s", u.ForkPoint, floor)
	}
}
