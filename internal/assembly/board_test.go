package assembly_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil/clitest"
)

func entry(t *testing.T, st *state.State, train, unit string) model.TrainUnit {
	t.Helper()
	tr := st.Train(train)
	if tr == nil {
		t.Fatalf("train %s missing", train)
	}
	for _, e := range tr.Units {
		if e.Name == unit {
			return e
		}
	}
	t.Fatalf("%s is not on %s", unit, train)
	return model.TrainUnit{}
}

func TestBoardPassCherryPicksArchivesAndRemovesTheWorktree(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	wt := f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	head := f.r.GitIn(wt, "rev-parse", "HEAD")

	res := f.must("board", "a")
	expect(t, res, 0, "Boarded 'a' (1 commit(s)) -> train/0.1 @ ")

	if got := f.file(tr, "a.txt"); got != "a" {
		t.Fatalf("a.txt on the train = %q", got)
	}
	if got := f.r.RevParse("refs/train/units/a"); got != head {
		t.Fatalf("archive ref = %s, want unit head %s", got, head)
	}
	if exists(wt) {
		t.Fatal("unit worktree still exists")
	}
	if f.r.Git("branch", "--list", "unit/a") != "" {
		t.Fatal("unit branch still exists")
	}
	if exists(f.boardWT(tr)) {
		t.Fatal("board worktree left behind")
	}
	st := f.state()
	if u := st.Units["a"]; u.Status != state.UnitBoarded || u.BoardedTrain != tr {
		t.Fatalf("unit a = %s on %q", u.Status, u.BoardedTrain)
	}
	e := entry(t, st, tr, "a")
	if e.SourceHead != head || len(e.TrainSHAs) != 1 || e.Fix || e.ResolvedConflict || e.Override != "" {
		t.Fatalf("entry = %+v", e)
	}
	if want := f.r.Git("rev-parse", head+"^{tree}"); e.Content != want {
		t.Fatalf("content = %s, want %s", e.Content, want)
	}
	if e.TrainSHAs[0] != f.r.RevParse(tr) || e.Summary != "feat: add a" || strings.Join(e.Files, ",") != "a.txt" {
		t.Fatalf("entry = %+v", e)
	}
}

func TestBoardGateRefusesFailAndUnknownWithoutMovingAnything(t *testing.T) {
	for _, tc := range []struct {
		result model.Result
		code   int
		out    []string
	}{
		{model.FAIL, 1, []string{"FAIL  unit a @ tree 4f1c2ab", "review  L1", "--override --reason"}},
		{model.UNKNOWN, 2, []string{"UNKNOWN  unit a @ tree 4f1c2ab", "remedy:", "gtrain review a"}},
	} {
		t.Run(string(tc.result), func(t *testing.T) {
			f := newFx(t)
			tr := f.start("0.1", "")
			wt := f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
			f.judge = verdicts(map[string]model.Result{"a": tc.result})
			before := f.r.RevParse(tr)

			expect(t, f.run("board", "a"), tc.code, tc.out...)

			if f.r.RevParse(tr) != before || !exists(wt) || len(f.events(model.TypeUnitBoarded)) != 0 {
				t.Fatal("a refused board changed something")
			}
			if f.r.Git("for-each-ref", "refs/train/units/") != "" {
				t.Fatal("a refused board archived the unit")
			}
		})
	}
}

func TestBoardOverrideRecordsTheOverrideAndProceeds(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	f.judge = verdicts(map[string]model.Result{"a": model.FAIL})

	res := f.must("board", "a", "--as", "human:tester", "--override", "--reason", "L1 ran on the previous tree")
	expect(t, res, 0, "FAIL  unit a", "Override recorded for 'a' at the board gate (FAIL): L1 ran on the previous tree", "Boarded 'a'")

	ovs := f.events(model.TypeOverrideRecorded)
	if len(ovs) != 1 || ovs[0].Actor != "human:tester" {
		t.Fatalf("override events = %+v", ovs)
	}
	if e := entry(t, f.state(), tr, "a"); e.Override != ovs[0].ID {
		t.Fatalf("entry override = %q, want %q", e.Override, ovs[0].ID)
	}
}

func TestBoardOverrideRefusesAgentIdentities(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	f.spawn("b", tr, "origin/main", map[string]string{"b.txt": "b\n"})
	f.judge = verdicts(map[string]model.Result{"a": model.FAIL, "b": model.UNKNOWN})

	// Agent identities via TRAIN_AS and --as (including patrol) are refused.
	for _, tc := range []struct {
		name string
		res  clitest.Result
		id   string
	}{
		{
			name: "TRAIN_AS agent",
			res:  f.run("board", "a", "--override", "--reason", "agent bypass"),
			id:   me,
		},
		{
			name: "--as agent:antigravity",
			res:  f.runAnon("board", "a", "--as", "agent:antigravity-aaaa0003", "--override", "--reason", "agent bypass"),
			id:   "agent:antigravity-aaaa0003",
		},
		{
			name: "--as agent:patrol",
			res:  f.runAnon("board", "a", "--as", "agent:patrol-cron0001", "--override", "--reason", "patrol bypass"),
			id:   "agent:patrol-cron0001",
		},
		{
			name: "TRAIN_AS agent:patrol",
			res:  clitest.Run(t, f.options(f.r.Root, "TRAIN_AS=agent:patrol-cron0001"), "board", "a", "--override", "--reason", "patrol bypass"),
			id:   "agent:patrol-cron0001",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, tc.res, 64, tc.id, "only a human may override", "ask a human")
		})
	}
	if len(f.events(model.TypeOverrideRecorded)) != 0 || len(f.events(model.TypeUnitBoarded)) != 0 {
		t.Fatal("refused agent override wrote events")
	}

	// Human identities keep the current override behavior (via --as or TRAIN_AS).
	expect(t, f.runAnon("board", "a", "--as", "tester", "--override", "--reason", "human approved"), 0, "Override recorded for 'a'", "Boarded 'a'")
	expect(t, clitest.Run(t, f.options(f.r.Root, "TRAIN_AS=human:tester"), "board", "b", "--override", "--reason", "human env approved"), 0, "Override recorded for 'b'", "Boarded 'b'")
	ovs := f.events(model.TypeOverrideRecorded)
	if len(ovs) != 2 || ovs[0].Actor != "tester" || ovs[1].Actor != "human:tester" {
		t.Fatalf("human override events = %+v", ovs)
	}

	// Board help text documents that refusing agent:* is a guardrail, not authentication.
	expect(t, f.runAnon("board", "--help"), 0, "guardrail, not authentication")
}

func TestBoardFlagUsage(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	f.judge = verdicts(map[string]model.Result{"a": model.FAIL})

	expect(t, f.run("board", "a", "--force"), 64, "--force is gone", "--override --reason")
	expect(t, f.run("board", "a", "--override"), 64, "--override needs --reason")
	expect(t, f.run("board", "a", "--reason", "why"), 64, "--reason goes with --override")
	expect(t, f.runAnon("board", "a", "--override", "--reason", "why"), 64, "an override needs an identity")
	if len(f.events(model.TypeOverrideRecorded)) != 0 || len(f.events(model.TypeUnitBoarded)) != 0 {
		t.Fatal("a usage error wrote events")
	}
}

func TestBoardSealedTrainTakesOnlyFixes(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	f.spawn("b", tr, "origin/main", map[string]string{"b.txt": "b\n"})
	expect(t, f.run("board", "a", "--fix"), 1, "train/0.1 is not sealed: --fix only boards a fix onto a sealed train")
	f.must("board", "a")
	if entry(t, f.state(), tr, "a").Fix {
		t.Fatal("a plain board recorded fix")
	}
	f.commit(model.TrainSubject(tr), model.TrainSealed{})

	expect(t, f.run("board", "b"), 1, "train/0.1 is sealed: it only takes fixes and drops", "gtrain start <name> --stack 0.1")
	f.must("board", "b", "--fix")
	if !entry(t, f.state(), tr, "b").Fix {
		t.Fatal("--fix on a sealed train did not record fix")
	}
}

// conflicting boards a, then b which rewrites the same line.
func conflicting(t *testing.T) (*fx, string) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"f.txt": "from a\n"})
	f.spawn("b", tr, "origin/main", map[string]string{"f.txt": "from b\n"})
	f.must("board", "a")
	return f, tr
}

func TestBoardConflictPausesAndContinues(t *testing.T) {
	f, tr := conflicting(t)
	f.spawn("c", tr, "origin/main", map[string]string{"c.txt": "c\n"})
	before := f.r.RevParse(tr)

	res := f.run("board", "b", "c")
	expect(t, res, 2, "Cherry-pick conflict boarding 'b' onto train/0.1!", "gtrain board --continue", "Not boarded yet: c")
	pb := f.state().PendingBoard
	if pb == nil || pb.Unit != "b" || pb.PreBoardTrainSHA != before || pb.Worktree != f.boardWT(tr) {
		t.Fatalf("pending board = %+v", pb)
	}
	expect(t, f.run("board", "c"), 1, "unresolved board worktree exists at")
	expect(t, f.run("board", "--continue"), 1, "unresolved changes remain")

	f.r.WriteFile(pb.Worktree, "f.txt", "from a and b\n")
	f.r.GitIn(pb.Worktree, "add", "f.txt")
	expect(t, f.must("board", "--continue"), 0, "Completed conflict resolution and boarded 'b' onto train/0.1")

	st := f.state()
	if st.PendingBoard != nil || exists(pb.Worktree) {
		t.Fatal("the pending board was not cleared")
	}
	if e := entry(t, st, tr, "b"); !e.ResolvedConflict || len(e.TrainSHAs) != 1 {
		t.Fatalf("entry = %+v", e)
	}
	if got := f.file(tr, "f.txt"); got != "from a and b" {
		t.Fatalf("f.txt = %q", got)
	}
	f.must("board", "c")
}

func TestBoardAbortPutsTheTrainBack(t *testing.T) {
	f, tr := conflicting(t)
	before := f.r.RevParse(tr)
	expect(t, f.run("board", "b"), 2, "Cherry-pick conflict")

	// The paused board belongs to train/0.1: another train neither boards
	// over it nor aborts it.
	other := f.start("0.2", "")
	f.spawn("x", other, "origin/main", map[string]string{"x.txt": "x\n"})
	expect(t, f.run("board", "x", "--train", "0.2"), 1, "a board of 'b' onto train/0.1 is paused; run `gtrain board --continue --train 0.1`")
	expect(t, f.must("board", "--abort", "--train", "0.2"), 0, "Aborted pending board on train/0.2.")
	if pb := f.state().PendingBoard; pb == nil || pb.Train != tr || !exists(pb.Worktree) {
		t.Fatalf("aborting train/0.2 touched train/0.1's board: %+v", pb)
	}

	expect(t, f.must("board", "--abort", "--train", "0.1"), 0, "Aborted pending board on train/0.1.")
	st := f.state()
	if st.PendingBoard != nil || exists(f.boardWT(tr)) || f.r.RevParse(tr) != before {
		t.Fatal("abort left the board behind")
	}
	if st.Units["b"].Status != state.UnitOpen {
		t.Fatalf("b = %s", st.Units["b"].Status)
	}
	expect(t, f.run("board", "--continue"), 1, "no pending conflict-resolution worktree to continue")
}

func TestBoardDefersADependencyBoardingEarlierInTheCommand(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	f.spawn("b", tr, "origin/main", map[string]string{"b.txt": "b\n"}, "a")
	asked := 0
	f.judge = func(in judge.Input) judge.Verdict {
		if in.Subject.Name != "b" {
			return pass(in)
		}
		asked++
		if u := in.State.Units["a"]; u != nil && u.Status == state.UnitBoarded {
			return pass(in)
		}
		return judge.Verdict{Gate: in.Gate, Subject: in.Subject, Result: model.FAIL,
			Items: []judge.Item{{Kind: judge.ItemDeps, Name: "a", Result: model.FAIL, Note: "not aboard"}}}
	}

	expect(t, f.run("board", "b"), 1, "deps  a  FAIL")
	f.must("board", "a", "b")
	if asked != 3 {
		t.Fatalf("judge asked %d times about b, want 3 (refusal, up front, before its cherry-pick)", asked)
	}
	if got := len(f.state().Train(tr).Units); got != 2 {
		t.Fatalf("%d units aboard", got)
	}
}

func TestBoardRefusesLegacyManagedTrains(t *testing.T) {
	f := newFx(t)
	sha := f.r.RevParse("origin/main")
	f.r.Branch("train/0.9", sha)
	rec, _ := json.Marshal(map[string]any{"branch": "train/0.9", "base": "origin/main", "base_sha": sha, "status": "assembling", "units": []any{}})
	f.commit(model.RepoSubject(), model.ImportRecord{Kind: model.ImportTrain, Name: "train/0.9", Record: rec})
	f.spawn("a", "train/0.9", "origin/main", map[string]string{"a.txt": "a\n"})

	expect(t, f.run("board", "a", "--train", "0.9"), 64, "managed by legacy state")
}

func TestBoardJSONPrintsEventsAndVerdicts(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	res := f.must("board", "a", "--json")
	var out struct {
		Events   []model.Event   `json:"events"`
		Verdicts []judge.Verdict `json:"verdicts"`
	}
	decodeJSON(t, res.Stdout, &out)
	if len(out.Events) != 1 || out.Events[0].Type != model.TypeUnitBoarded || len(out.Verdicts) != 1 {
		t.Fatalf("json = %+v", out)
	}
	if !strings.Contains(res.Stderr, "Boarded 'a'") {
		t.Fatalf("human output not on stderr: %q", res.Stderr)
	}
}

func TestBoardContinueRefusesAUnitThatMovedWhilePaused(t *testing.T) {
	f, tr := conflicting(t)
	wt := f.state().Units["b"].Worktree
	boarded := f.r.GitIn(wt, "rev-parse", "HEAD")
	expect(t, f.run("board", "b"), 2, "Cherry-pick conflict")
	pb := f.state().PendingBoard
	f.r.WriteFile(pb.Worktree, "f.txt", "from a and b\n")
	f.r.GitIn(pb.Worktree, "add", "f.txt")

	moved := f.r.Commit(wt, map[string]string{"late.txt": "late\n"}, "feat: late change")
	expect(t, f.run("board", "--continue"), 1, "unit 'b' moved to "+moved[:10]+" while its board was paused on "+boarded[:10])
	if f.state().PendingBoard == nil || !exists(wt) {
		t.Fatal("refused continue changed the board")
	}

	f.r.GitIn(wt, "reset", "-q", "--hard", boarded)
	f.must("board", "--continue")
	if e := entry(t, f.state(), tr, "b"); e.SourceHead != boarded {
		t.Fatalf("source head %s, boarded %s", e.SourceHead, boarded)
	}
}

func TestBoardContinueRecordsOnlyThisAttemptsOverride(t *testing.T) {
	t.Run("earlier attempt aborted", func(t *testing.T) {
		f, tr := conflicting(t)
		// First attempt: past a FAIL gate with an override, then aborted.
		f.judge = verdicts(map[string]model.Result{"b": model.FAIL})
		expect(t, f.run("board", "b", "--as", "human:tester", "--override", "--reason", "first try"), 2, "Override recorded for 'b'", "Cherry-pick conflict")
		first := f.events(model.TypeOverrideRecorded)
		if len(first) != 1 || f.state().PendingBoard.Override != first[0].ID {
			t.Fatalf("pending board does not carry its override: %+v", f.state().PendingBoard)
		}
		f.must("board", "--abort")

		// Second attempt passes the gate on its own and conflicts again.
		f.judge = pass
		expect(t, f.run("board", "b"), 2, "Cherry-pick conflict")
		pb := f.state().PendingBoard
		if pb.Override != "" {
			t.Fatalf("passing board paused with override %q", pb.Override)
		}
		f.r.WriteFile(pb.Worktree, "f.txt", "from a and b\n")
		f.r.GitIn(pb.Worktree, "add", "f.txt")
		f.must("board", "--continue")
		if e := entry(t, f.state(), tr, "b"); e.Override != "" {
			t.Fatalf("entry carries the aborted attempt's override %s", e.Override)
		}
	})
	t.Run("this attempt overridden", func(t *testing.T) {
		f, tr := conflicting(t)
		f.judge = verdicts(map[string]model.Result{"b": model.UNKNOWN})
		expect(t, f.run("board", "b", "--as", "human:tester", "--override", "--reason", "review bound to the old tree"), 2, "Cherry-pick conflict")
		pb := f.state().PendingBoard
		f.r.WriteFile(pb.Worktree, "f.txt", "from a and b\n")
		f.r.GitIn(pb.Worktree, "add", "f.txt")
		f.must("board", "--continue")
		if e := entry(t, f.state(), tr, "b"); e.Override == "" || e.Override != pb.Override {
			t.Fatalf("entry override %q, paused with %q", e.Override, pb.Override)
		}
	})
}
