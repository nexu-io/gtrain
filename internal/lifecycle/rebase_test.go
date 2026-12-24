package lifecycle_test

import (
	"strings"
	"testing"
)

func TestRebaseUnitOntoContractAndMovedDep(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1", "--scope", "seed", "--spec", "add seed file")
	wt1 := s.r.WorktreeBase() + "/u1"
	s.r.Commit(wt1, map[string]string{"seed/a.go": "package seed\n"}, "feat(seed): a")

	// Seal a contract commit on the train after u1 forked.
	s.must("contract", "--open")
	cwt := s.r.WorktreeBase() + "/_contract-1.0"
	contractSHA := s.r.Commit(cwt, map[string]string{"contract.txt": "v1\n"}, "chore: contract")
	s.must("contract", "--seal")

	res := s.must("rebase", "u1")
	if !strings.Contains(res.Stdout, "Rebased unit 'u1' onto train/1.0 contract") {
		t.Fatalf("rebase output: %q", res.Stdout)
	}
	st := s.state()
	if st.Units["u1"].ForkPoint != contractSHA {
		t.Fatalf("fork_point = %s, want %s", st.Units["u1"].ForkPoint, contractSHA)
	}
	// Running again is a no-op.
	res = s.must("rebase", "u1")
	if !strings.Contains(res.Stdout, "nothing to rebase") {
		t.Fatalf("second rebase output: %q", res.Stdout)
	}

	// Spawn u2 --on u1, then advance u1 -> rebase u2 moves u2 onto u1's new tip.
	s.must("spawn", "u2", "--scope", "orchard", "--on", "u1", "--spec", "use seed data")
	wt2 := s.r.WorktreeBase() + "/u2"
	s.r.Commit(wt2, map[string]string{"orchard/b.go": "package orchard\n"}, "feat(orchard): b")
	u1New := s.r.Commit(wt1, map[string]string{"seed/a2.go": "package seed\n"}, "feat(seed): a2")

	res = s.must("rebase", "u2")
	if !strings.Contains(res.Stdout, "Rebased unit 'u2' onto unit:u1") {
		t.Fatalf("rebase u2 output: %q", res.Stdout)
	}
	if st := s.state(); st.Units["u2"].ForkPoint != u1New || st.Units["u2"].DepHeads["u1"] != u1New {
		t.Fatalf("u2 after rebase: fork=%s dep_heads=%v want %s", st.Units["u2"].ForkPoint, st.Units["u2"].DepHeads, u1New)
	}
}

func TestStartAutoFetchesOriginMain(t *testing.T) {
	s := newSandbox(t)
	// Advance origin/main via a temporary clone so the main checkout's remote-tracking
	// ref origin/main lags behind the bare origin.
	tmp := t.TempDir()
	s.r.Git("clone", "-q", s.r.Origin, tmp)
	s.r.GitIn(tmp, "config", "user.name", "Test")
	s.r.GitIn(tmp, "config", "user.email", "t@example.com")
	remoteTip := s.r.Commit(tmp, map[string]string{"upstream.txt": "fresh\n"}, "chore: upstream advance")
	s.r.GitIn(tmp, "push", "-q", "origin", "main")

	if s.r.RevParse("origin/main") == remoteTip {
		t.Fatal("fixture: local origin/main should lag before start")
	}
	s.must("start", "fresh")
	if got := s.r.RevParse("train/fresh"); got != remoteTip {
		t.Fatalf("train/fresh started at %s, want fetched remote tip %s", got, remoteTip)
	}
}
