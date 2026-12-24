package lifecycle_test

import (
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
)

func TestStartSyncsTheConfiguredUpstream(t *testing.T) {
	s := newSandbox(t)
	vendor := s.upstreamBranch(map[string]string{"vendor/lib.go": "package lib\n"})
	s.policy("upstream:\n  sync_cmd: git merge --no-ff --no-commit upstream\n")
	s.r.Commit(s.r.Root, nil, "chore: add the policy")
	s.r.Git("push", "-q", "origin", "main")
	s.r.Git("fetch", "-q", "origin")

	s.expect(0, []string{"start", "1.0"}, "Syncing upstream into train/1.0 ...", "  [OK] upstream sync (")
	if len(s.syncer.Runs) != 1 || s.syncer.Runs[0].Source != "policy" {
		t.Fatalf("sync runs %+v", s.syncer.Runs)
	}
	st := s.state()
	tr := st.Trains["train/1.0"]
	if tr.Sync == nil || tr.Sync.VendorSHA != vendor || tr.PendingSync != nil {
		t.Fatalf("train sync %+v pending %+v", tr.Sync, tr.PendingSync)
	}
	head := s.r.RevParse("train/1.0")
	if parents := strings.Fields(s.r.Git("rev-list", "--parents", "-n", "1", head)); len(parents) != 3 || parents[2] != vendor {
		t.Fatalf("train head %v is not the upstream merge", parents)
	}
	if exists(s.r.WorktreeBase() + "/_sync-1.0") {
		t.Fatal("sync worktree left behind")
	}
	s.expect(1, []string{"sync"}, "train/1.0 already carries an upstream sync (")

	// Units fork above the merge.
	s.must("spawn", "u1", "--spec", "x")
	if st := s.state(); st.Units["u1"].ForkPoint != head {
		t.Fatalf("fork %s, want %s", st.Units["u1"].ForkPoint, head)
	}

	// --no-sync leaves the next train empty.
	s.must("seal")
	s.must("start", "1.1", "--stack", "--no-sync")
	if len(s.syncer.Runs) != 1 {
		t.Fatal("--no-sync ran the sync")
	}
}

func TestStartLeavesAConflictingUpstreamOut(t *testing.T) {
	s := newSandbox(t)
	s.upstreamBranch(map[string]string{"README.md": "# upstream\n"})
	s.policy("upstream:\n  sync_cmd: git merge --no-ff --no-commit upstream\n")
	s.r.Commit(s.r.Root, map[string]string{"README.md": "# ours\n"}, "chore: diverge")
	s.r.Git("push", "-q", "origin", "main")
	s.r.Git("fetch", "-q", "origin")
	base := s.r.RevParse("origin/main")

	s.expect(0, []string{"start", "1.0"}, "Upstream sync left out of train/1.0: 1 conflict(s) need a person:\n  README.md",
		"The train is unchanged. To take it on before anything boards: gtrain sync   (log: ")
	tr := s.state().Trains["train/1.0"]
	if tr.PendingSync != nil || tr.Sync != nil || s.r.RevParse("train/1.0") != base {
		t.Fatalf("train %+v", tr)
	}
	if ab := s.events(model.TypeSyncAborted); len(ab) != 1 {
		t.Fatalf("sync.aborted %d", len(ab))
	}

	// A subsequent train started while the same upstream commit still conflicts
	// skips redundant auto-sync worktree churn; manual `gtrain sync` still runs.
	s.must("seal")
	s.expect(0, []string{"start", "1.1", "--stack"}, "Upstream sync skipped on train/1.1:", "already conflicted (1 file(s))")
	if len(s.syncer.Runs) != 1 {
		t.Fatalf("expected second start to skip cached conflicting auto-sync, got %d runs", len(s.syncer.Runs))
	}
	if ab := s.events(model.TypeSyncAborted); len(ab) != 1 {
		t.Fatalf("expected no extra sync.aborted event, got %d", len(ab))
	}
	s.expect(1, []string{"sync"}, "Upstream merge prepared with 1 conflict(s)")
	if len(s.syncer.Runs) != 2 {
		t.Fatalf("expected manual sync to run despite cache, got %d runs", len(s.syncer.Runs))
	}
	s.must("sync", "--abort")
}

func TestSyncPausesOnConflictsAndResumes(t *testing.T) {
	s := newSandbox(t)
	vendor := s.upstreamBranch(map[string]string{"README.md": "# upstream\n"})
	s.r.Commit(s.r.Root, map[string]string{"README.md": "# ours\n"}, "chore: diverge")
	s.r.Git("push", "-q", "origin", "main")
	s.r.Git("fetch", "-q", "origin")
	s.must("start", "1.0")
	base := s.r.RevParse("train/1.0")

	s.expect(1, []string{"sync"}, "this repository has no upstream sync configured. Pass `--ref <upstream ref>` for a plain merge, `--cmd '<command>'`, or set upstream.sync_cmd in .train/policy")
	s.expect(1, []string{"sync", "--continue"}, "no upstream sync is open on train/1.0")

	wt := s.r.WorktreeBase() + "/_sync-1.0"
	s.expect(1, []string{"sync", "--ref", "upstream"}, "Upstream merge prepared with 1 conflict(s) in "+wt+":\n  README.md",
		"then: gtrain sync --continue   (or `gtrain sync --abort`)")
	if s.syncer.Runs[0].Cmd != "git merge --no-ff --no-commit upstream" {
		t.Fatalf("cmd %q", s.syncer.Runs[0].Cmd)
	}
	if p := s.state().Trains["train/1.0"].PendingSync; p == nil || p.Worktree != wt || len(p.Conflicts) != 1 {
		t.Fatalf("pending %+v", p)
	}
	s.expect(1, []string{"spawn", "u1"}, "an upstream sync is open on train/1.0 in "+wt+"; finish it with `gtrain sync --continue`")
	s.expect(1, []string{"seal"}, "an upstream sync is open on train/1.0")
	s.expect(1, []string{"sync", "--continue"}, "1 conflict(s) still unresolved in "+wt)

	// --abort puts the train back.
	s.expect(0, []string{"sync", "--abort"}, "Aborted the upstream sync; train/1.0 is unchanged.")
	if exists(wt) || s.r.RevParse("train/1.0") != base || s.state().Trains["train/1.0"].PendingSync != nil {
		t.Fatal("abort left the sync behind")
	}

	// Resolve and continue.
	s.expect(1, []string{"sync", "--ref", "upstream"}, "conflict(s)")
	s.r.WriteFile(wt, "README.md", "# merged\n")
	s.r.GitIn(wt, "add", "README.md")
	s.expect(0, []string{"sync", "--continue"})
	tr := s.state().Trains["train/1.0"]
	if tr.Sync == nil || tr.Sync.VendorSHA != vendor || len(tr.Sync.Resolved) != 1 || tr.PendingSync != nil || exists(wt) {
		t.Fatalf("sync %+v pending %+v", tr.Sync, tr.PendingSync)
	}
	synced := s.events(model.TypeTrainSynced)
	if len(synced) != 1 || synced[0].Content != s.r.Git("rev-parse", "train/1.0^{tree}") {
		t.Fatalf("train.synced %+v", synced)
	}
}

func TestSyncWithNothingToMerge(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.expect(0, []string{"sync", "--ref", "main"}, "Upstream is already merged into train/1.0; nothing to sync.")
	s.expect(1, []string{"sync", "--cmd", "false"}, "the upstream sync command failed and merged nothing (log: ", "Failed step: upstream sync")
	if tr := s.state().Trains["train/1.0"]; tr.PendingSync != nil || tr.Sync != nil {
		t.Fatalf("train %+v", tr)
	}
}

func TestStartReportsAFailedUpstreamSync(t *testing.T) {
	s := newSandbox(t)
	s.policy("upstream:\n  sync_cmd: tools/sync --broken\n")
	s.expect(0, []string{"start", "1.0"}, "Upstream sync skipped: the upstream sync command failed and merged nothing (log: ",
		"Failed step: upstream sync\nCommand: tools/sync --broken", "Next: spawn isolated domain units")
	if tr := s.state().Trains["train/1.0"]; tr.PendingSync != nil || tr.Sync != nil {
		t.Fatalf("train %+v", tr)
	}
}
