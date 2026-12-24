package lifecycle_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/state"
)

func TestRetireUnitsAndTrain(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u-clean", "--scope", "a")
	s.must("spawn", "u-dirty", "--scope", "b")
	s.must("spawn", "u-keep", "--scope", "c")

	// Dirty worktree is refused without --force.
	if err := os.WriteFile(filepath.Join(s.unitDir("u-dirty"), "scratch.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.expect(1, []string{"retire", "u-dirty"}, "has uncommitted changes")

	// Clean unit retires cleanly, removing worktree and branch.
	s.expect(0, []string{"retire", "u-clean", "--reason", "superseded"}, "Retired unit 'u-clean'.")
	if st := s.state(); st.Units["u-clean"].Status != state.UnitRetired {
		t.Fatalf("u-clean status %s, want retired", st.Units["u-clean"].Status)
	}
	if _, err := os.Stat(s.unitDir("u-clean")); !os.IsNotExist(err) {
		t.Fatalf("u-clean worktree still exists")
	}

	g := gitx.New(s.r.Root, nil)
	// --keep-branch preserves local branch while retiring unit.
	s.expect(0, []string{"retire", "u-keep", "--keep-branch", "--reason", "keep ref"}, "Retired unit 'u-keep'.")
	if !g.Verify("refs/heads/unit/u-keep") {
		t.Fatalf("unit/u-keep branch deleted despite --keep-branch")
	}

	// --force retires dirty unit.
	s.expect(0, []string{"retire", "u-dirty", "--force", "--reason", "abandoned"}, "Retired unit 'u-dirty'.")
	if st := s.state(); st.Units["u-dirty"].Status != state.UnitRetired {
		t.Fatalf("u-dirty status %s, want retired", st.Units["u-dirty"].Status)
	}

	// Retiring an empty scratch train marks it retired and clears active_train.
	s.expect(0, []string{"retire", "--train", "1.0", "--reason", "scratch"}, "Retired train train/1.0.", "Active train cleared.")
	if st := s.state(); st.Trains["train/1.0"].Status != state.TrainRetired || st.ActiveTrain != "" {
		t.Fatalf("train/1.0 state: status=%s active=%q", st.Trains["train/1.0"].Status, st.ActiveTrain)
	}
	if g.Verify("refs/heads/train/1.0") {
		t.Fatalf("train/1.0 branch still exists")
	}
}
