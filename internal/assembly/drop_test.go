package assembly_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

func names(t *state.Train) string {
	var out []string
	for _, u := range t.Units {
		out = append(out, u.Name)
	}
	return strings.Join(out, ",")
}

// threeAboard boards a, b, c (independent files) onto train/0.1.
func threeAboard(t *testing.T, deps map[string][]string) (*fx, string) {
	f := newFx(t)
	tr := f.start("0.1", "")
	for _, n := range []string{"a", "b", "c"} {
		f.spawn(n, tr, "origin/main", map[string]string{n + ".txt": n + "\n"}, deps[n]...)
	}
	f.must("board", "a", "b", "c")
	return f, tr
}

func TestDropRestoreWorktreeReplaysTheRest(t *testing.T) {
	f, tr := threeAboard(t, nil)
	bHead := entry(t, f.state(), tr, "b").SourceHead
	old := f.r.RevParse(tr)

	res := f.must("drop", "b", "--restore-worktree")
	restored := strings.Index(res.Stdout, "Restored worktree for 'b' at ")
	evicted := strings.Index(res.Stdout, "Evicted 'b' from train/0.1 -> new tip ")
	if restored < 0 || evicted < 0 || !strings.Contains(res.Stdout, "(2 unit(s) remain)") {
		t.Fatalf("stdout:\n%s", res.Stdout)
	}

	st := f.state()
	tip := f.r.RevParse(tr)
	if tip == old || f.hasFile(tr, "b.txt") || !f.hasFile(tr, "a.txt") || !f.hasFile(tr, "c.txt") {
		t.Fatalf("train tree after drop: %s", f.r.Git("ls-tree", "--name-only", tr))
	}
	if got := names(st.Train(tr)); got != "a,c" {
		t.Fatalf("units aboard = %s", got)
	}
	c := entry(t, st, tr, "c")
	if len(c.TrainSHAs) != 1 || c.TrainSHAs[0] != tip {
		t.Fatalf("c train_shas = %v, tip %s", c.TrainSHAs, tip)
	}
	b := st.Units["b"]
	if b.Status != state.UnitOpen || !exists(b.Worktree) || f.r.GitIn(b.Worktree, "rev-parse", "HEAD") != bHead {
		t.Fatalf("b = %s at %s", b.Status, b.Worktree)
	}
	if st.PendingReplay != nil || exists(f.replayWT(tr)) {
		t.Fatal("replay worktree or pending replay left behind")
	}
	if n := len(f.events(model.TypeUnitDropped)); n != 1 {
		t.Fatalf("%d unit.dropped events", n)
	}
}

func TestDropWithoutRestoreEvicts(t *testing.T) {
	f, tr := threeAboard(t, nil)
	f.must("drop", "a")
	st := f.state()
	if st.Units["a"].Status != state.UnitEvicted || names(st.Train(tr)) != "b,c" || f.hasFile(tr, "a.txt") {
		t.Fatalf("a = %s, aboard %s", st.Units["a"].Status, names(st.Train(tr)))
	}
	expect(t, f.run("drop", "a"), 1, "unit 'a' is not aboard train/0.1")
}

func TestDropDependencyRules(t *testing.T) {
	deps := map[string][]string{"b": {"a"}, "c": {"b"}}
	t.Run("refuses", func(t *testing.T) {
		f, tr := threeAboard(t, deps)
		before := f.r.RevParse(tr)
		expect(t, f.run("drop", "a"), 1, "boarded unit(s) b, c were built on top of 'a'. Pass --cascade")
		if f.r.RevParse(tr) != before {
			t.Fatal("refused drop moved the train")
		}
	})
	t.Run("cascade", func(t *testing.T) {
		f, tr := threeAboard(t, deps)
		res := f.must("drop", "a", "--cascade")
		expect(t, res, 0, "Evicted 'a', 'b', 'c' from train/0.1", "(0 unit(s) remain)")
		if got := f.r.RevParse(tr); got != f.r.RevParse("origin/main") {
			t.Fatalf("empty train tip %s is not its base", got)
		}
	})
	t.Run("ignore-deps", func(t *testing.T) {
		f, tr := threeAboard(t, deps)
		f.must("drop", "a", "--ignore-deps")
		if got := names(f.state().Train(tr)); got != "b,c" {
			t.Fatalf("aboard = %s", got)
		}
	})
}

func TestDropNarrowsEntriesWithoutPositionalDeps(t *testing.T) {
	f, tr := threeAboard(t, nil)
	// An entry from before deps_position existed: c "depends" on a and b
	// only by position, and touches neither's files.
	st := f.state()
	units := append([]model.TrainUnit(nil), st.Train(tr).Units...)
	units[2].DependsOn, units[2].DepsPosition = []string{"a", "b"}, nil
	f.commit(model.TrainSubject(tr), model.TrainUpdated{Reason: "test", Units: &units})

	f.must("drop", "a")
	if got := names(f.state().Train(tr)); got != "b,c" {
		t.Fatalf("aboard = %s", got)
	}
	var narrowed bool
	for _, ev := range f.events(model.TypeTrainUpdated) {
		p, _ := model.Decode[model.TrainUpdated](ev)
		narrowed = narrowed || p.Reason == "narrowed"
	}
	if !narrowed {
		t.Fatal("no narrowed train.updated")
	}
}

// replayConflict boards a (creates f.txt) and b (edits it, forked on a
// but not depending on it), so dropping a cannot replay b cleanly.
func replayConflict(t *testing.T) (*fx, string) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"f.txt": "1\n"})
	f.must("board", "a")
	f.spawn("b", tr, tr, map[string]string{"f.txt": "2\n", "b.txt": "b\n"})
	f.must("board", "b")
	return f, tr
}

func TestDropReplayConflictContinues(t *testing.T) {
	f, tr := replayConflict(t)
	before := f.r.RevParse(tr)

	expect(t, f.run("drop", "a"), 1, "conflict replaying unit 'b' on train/0.1; the train branch is untouched.", "gtrain restack --continue")
	st := f.state()
	pr := st.PendingReplay
	if pr == nil || pr.Train != tr || pr.Worktree != f.replayWT(tr) || f.r.RevParse(tr) != before {
		t.Fatalf("pending replay = %+v", pr)
	}
	expect(t, f.run("board", "a"), 1, "has a paused replay")
	expect(t, f.run("drop", "b"), 1, "a replay of train/0.1 is paused")

	// Someone else's live process owns the worktree: refuse.
	f.r.Git("worktree", "unlock", pr.Worktree)
	f.r.Git("worktree", "lock", "--reason", "train pid 1", pr.Worktree)
	expect(t, f.run("drop", "--continue"), 1, "is running in", "(pid 1)")
	f.r.Git("worktree", "unlock", pr.Worktree)

	f.r.WriteFile(pr.Worktree, "f.txt", "2\n")
	f.r.GitIn(pr.Worktree, "add", "f.txt")
	expect(t, f.must("drop", "--continue"), 0, "Evicted 'a' from train/0.1")

	st = f.state()
	if st.PendingReplay != nil || exists(pr.Worktree) {
		t.Fatal("replay not finished")
	}
	if e := entry(t, st, tr, "b"); !e.ResolvedConflict || names(st.Train(tr)) != "b" {
		t.Fatalf("entry = %+v", e)
	}
	if f.file(tr, "f.txt") != "2" || !f.hasFile(tr, "b.txt") {
		t.Fatal("resolved content missing")
	}
}

func TestDropReplayConflictAborts(t *testing.T) {
	f, tr := replayConflict(t)
	before := f.r.RevParse(tr)
	expect(t, f.run("drop", "a"), 1, "conflict replaying")

	expect(t, f.must("restack", "--abort"), 0, "Aborted the paused replay; train/0.1 is unchanged.")
	st := f.state()
	if st.PendingReplay != nil || exists(f.replayWT(tr)) || f.r.RevParse(tr) != before || names(st.Train(tr)) != "a,b" {
		t.Fatal("abort changed the train")
	}
	expect(t, f.run("restack", "--continue"), 1, "no paused replay to continue")
}

func TestDropRestoreChecksAnExistingWorktree(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fx, wt string)
		why   string
	}{
		{"kept and unchanged", func(*fx, string) {}, ""},
		{"kept and advanced", func(f *fx, wt string) { f.r.Commit(wt, map[string]string{"more.txt": "more\n"}, "feat: more") }, "not at the boarded"},
		{"kept and dirty", func(f *fx, wt string) { f.r.WriteFile(wt, "b.txt", "edited\n") }, "with uncommitted changes"},
		{"occupied", func(f *fx, wt string) {
			f.r.Git("worktree", "remove", "--force", wt)
			f.r.WriteFile(wt, "notes.txt", "mine\n")
		}, "exists and is not a worktree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t)
			tr := f.start("0.1", "")
			f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
			wt := f.spawn("b", tr, "origin/main", map[string]string{"b.txt": "b\n"})
			f.must("board", "a", "b", "--keep-worktree")
			tc.setup(f, wt)

			res := f.run("drop", "b", "--restore-worktree")
			b := f.state().Units["b"]
			if tc.why == "" {
				expect(t, res, 0, "Restored worktree for 'b' at "+wt)
				if b.Status != state.UnitOpen {
					t.Fatalf("b = %s", b.Status)
				}
				return
			}
			expect(t, res, 1, "could not restore the worktree of 'b' (", tc.why, "it is evicted. Restore it by hand: move "+wt+" away, then git -C ")
			if strings.Contains(res.Stdout, "Restored worktree") || b.Status != state.UnitEvicted || names(f.state().Train(tr)) != "a" {
				t.Fatalf("b = %s\n%s", b.Status, res.Stdout)
			}
		})
	}
}

func TestReplayRefusesAnOccupiedOrCheckedOutPath(t *testing.T) {
	f, tr := threeAboard(t, nil)
	before := f.r.RevParse(tr)

	f.r.WriteFile(f.replayWT(tr), "mine.txt", "keep me\n")
	expect(t, f.run("drop", "b"), 1, f.replayWT(tr)+" is in the way: it is not a replay worktree left by gtrain")
	if !exists(f.replayWT(tr) + "/mine.txt") {
		t.Fatal("an unrelated directory was removed")
	}
	if err := os.RemoveAll(f.replayWT(tr)); err != nil {
		t.Fatal(err)
	}

	// A leftover locked by a dead train process is cleaned up.
	f.r.Git("worktree", "add", "-q", "--detach", "--lock", "--reason", "train pid 999999", f.replayWT(tr), before)
	co := f.r.AddWorktree("co", "co", before)
	f.r.GitIn(co, "checkout", "-q", tr)
	expect(t, f.run("drop", "b"), 1, "train/0.1 is checked out in "+co)
	f.r.GitIn(co, "checkout", "-q", "co")
	f.must("drop", "b")
	if names(f.state().Train(tr)) != "a,c" {
		t.Fatal("drop did not run after the leftover")
	}
}

func TestDropRestoreKeepsAnAdvancedUnitBranch(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	wt := f.spawn("b", tr, "origin/main", map[string]string{"b.txt": "b\n"})
	f.must("board", "a", "b", "--keep-worktree")
	advanced := f.r.Commit(wt, map[string]string{"more.txt": "more\n"}, "feat: more")
	f.r.Git("worktree", "remove", "--force", wt)

	res := f.run("drop", "b", "--restore-worktree")
	expect(t, res, 1, "could not restore the worktree of 'b' (branch unit/b is at "+advanced[:10]+", not at the boarded",
		"worktree add "+wt+" unit/b (the branch as it is now)")
	if f.r.RevParse("unit/b") != advanced || exists(wt) {
		t.Fatal("the advanced branch was reset")
	}
	if f.state().Units["b"].Status != state.UnitEvicted {
		t.Fatal("b not evicted")
	}
}

// TestReplayMovesNothingWhenTheTrainChangedMeanwhile pauses `drop a` on a
// conflict, changes the train record or branch, and continues: the replay
// must refuse and leave both as the change left them.
func TestReplayMovesNothingWhenTheTrainChangedMeanwhile(t *testing.T) {
	update := func(f *fx, tr string, edit func([]model.TrainUnit) []model.TrainUnit) {
		units := edit(append([]model.TrainUnit(nil), f.state().Train(tr).Units...))
		f.commit(model.TrainSubject(tr), model.TrainUpdated{Reason: "test", Units: &units})
	}
	for _, tc := range []struct {
		name   string
		change func(f *fx, tr string)
	}{
		{"a unit left", func(f *fx, tr string) {
			update(f, tr, func(u []model.TrainUnit) []model.TrainUnit { return u[:1] })
		}},
		{"kept entry metadata", func(f *fx, tr string) {
			update(f, tr, func(u []model.TrainUnit) []model.TrainUnit { u[1].DependsOn = []string{"a"}; return u })
		}},
		{"entry order", func(f *fx, tr string) {
			update(f, tr, func(u []model.TrainUnit) []model.TrainUnit { return []model.TrainUnit{u[1], u[0]} })
		}},
		{"evicted entry metadata", func(f *fx, tr string) {
			update(f, tr, func(u []model.TrainUnit) []model.TrainUnit { u[0].Summary = "rewritten"; return u })
		}},
		{"contract", func(f *fx, tr string) {
			f.commit(model.ContractSubject(tr), model.ContractSealed{SHA: f.r.RevParse("origin/main")})
		}},
		// Same record, but the branch moved outside the ledger: the
		// compare-and-swap of the branch update fails.
		{"branch tip", func(f *fx, tr string) {
			side := f.r.AddWorktree("side", "side", tr)
			moved := f.r.Commit(side, map[string]string{"side.txt": "side\n"}, "chore: side commit")
			f.r.Git("worktree", "remove", "--force", side)
			f.r.Git("branch", "-f", tr, moved)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, tr := replayConflict(t)
			expect(t, f.run("drop", "a"), 1, "conflict replaying")
			pr := f.state().PendingReplay
			if pr.Start == nil || pr.Start.Tip != f.r.RevParse(tr) || len(pr.Start.Units) != 2 {
				t.Fatalf("paused replay without its starting record: %+v", pr.Start)
			}

			tc.change(f, tr)
			tip := f.r.RevParse(tr)
			record, _ := json.Marshal(f.state().Train(tr))

			f.r.WriteFile(pr.Worktree, "f.txt", "2\n")
			f.r.GitIn(pr.Worktree, "add", "f.txt")
			expect(t, f.run("drop", "--continue"), 1, "train/0.1 changed while it was being replayed; nothing was moved. Run the command again")

			st := f.state()
			if after, _ := json.Marshal(st.Train(tr)); string(after) != string(record) {
				t.Fatalf("train record changed:\n%s\n%s", record, after)
			}
			if f.r.RevParse(tr) != tip || st.PendingReplay != nil || exists(pr.Worktree) {
				t.Fatal("branch moved or the replay was left paused")
			}
			if n := len(f.events(model.TypeTrainRestacked)) + len(f.events(model.TypeUnitDropped)); n != 0 {
				t.Fatalf("%d replay results recorded", n)
			}
			if st.Units["a"].Status != state.UnitBoarded {
				t.Fatalf("a = %s", st.Units["a"].Status)
			}
		})
	}
}
