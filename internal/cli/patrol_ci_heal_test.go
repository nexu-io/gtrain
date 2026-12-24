package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
)

func TestPatrolCIFailedAutoRerunOnceAndMergeOnRecovery(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("orchard-a", "orchard/a.go")
	p.must("board", "orchard-a")
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	p.must("patrol", "--cutoff")

	const branch = "train/main-1119-08"
	head := p.r.Git("rev-parse", branch)
	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: branch,
		HeadSHA: head,
		Checks: []forge.Check{
			{Name: "Sample suite / orchard-verify (pull_request)", Bucket: forge.BucketFail, State: "failure"},
		},
	}

	// First failed CI tick triggers exactly one auto-rerun and suppresses alert.
	alertsFile := filepath.Join(t.TempDir(), "alerts.log")
	t.Setenv("TRAIN_PATROL_ALERT_CMD", "cat >> "+alertsFile)
	out := p.must("patrol", "--cutoff", "--merge")
	if !strings.Contains(out, "ci-rerun "+branch) {
		t.Fatalf("expected auto-rerun on first CI failure, got:\n%s", out)
	}
	if len(p.forge.Reruns) != 1 {
		t.Fatalf("reruns=%v, want 1", p.forge.Reruns)
	}
	if data, err := os.ReadFile(alertsFile); err == nil && len(data) > 0 {
		t.Fatalf("unexpected alert on first auto-rerun: %s", string(data))
	}

	// Immediate tick within patrolRerunGrace waits for forge status refresh
	// without re-running or alerting.
	p.now = p.now.Add(2 * time.Minute)
	out = p.must("patrol", "--cutoff", "--merge")
	if len(p.forge.Reruns) != 1 {
		t.Fatalf("reruns=%v, must not rerun same head twice", p.forge.Reruns)
	}
	if !strings.Contains(out, "waiting-ci-rerun "+branch) {
		t.Fatalf("expected waiting-ci-rerun within grace period, got:\n%s", out)
	}

	// Once the grace period elapses and CI is still failing, a single-unit
	// train reports ci-failed without emptying the train.
	p.now = p.now.Add(policy.DefaultRerunGracePeriod)
	out = p.must("patrol", "--cutoff", "--merge")
	if len(p.forge.Reruns) != 1 {
		t.Fatalf("reruns=%v, must not rerun same head twice", p.forge.Reruns)
	}
	if !strings.Contains(out, "ci-failed "+branch) {
		t.Fatalf("expected ci-failed after rerun exhausted on single-unit train, got:\n%s", out)
	}

	// Once CI recovers after rerun, patrol merges normally.
	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: branch,
		HeadSHA: head,
		Checks: []forge.Check{
			{Name: "Sample suite / orchard-verify (pull_request)", Bucket: forge.BucketPass, State: "success"},
		},
	}
	out = p.must("patrol", "--cutoff", "--merge")
	if !strings.Contains(out, "merged "+branch) {
		t.Fatalf("expected merge once rerun passed, got:\n%s", out)
	}
}

func TestPatrolCIFailedAutoEvictsSolePoisonPillAndRedispatches(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	// Configure distinct scopes for two components (garden vs orchard).
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": strings.Join([]string{
			"version: 1",
			"checks:",
			"  unit:",
			"    - {name: ok, run: 'true'}",
			"  train:",
			"    - {name: ok, run: 'true'}",
			"scopes:",
			"  rules:",
			"    - {match: site/garden/, scopes: [garden]}",
			"    - {match: orchard/, scopes: [orchard]}",
			"schedule:",
			"  interval: 4h",
			"  cutoff_action: dispatch",
			"  empty_train: retire",
		}, "\n") + "\n",
	}, "chore(train): add scopes policy")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("orchard-ok", "orchard/ok.go")
	p.makeReadyUnit("garden-bad", "site/garden/bad.ts")
	p.must("board", "orchard-ok", "garden-bad")

	// Seal & dispatch train/main-1119-08 as PR #1 (with L2 pass on the 2-unit tip).
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	p.must("seal")
	p.must("check", "--train")
	const branch = "train/main-1119-08"
	tipBefore := p.r.Git("rev-parse", branch)
	p.must("coupling", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", tipBefore, "--summary", "ok")
	p.must("dispatch")

	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: branch,
		HeadSHA: tipBefore,
		Checks: []forge.Check{
			{Name: "Sample suite / orchard-verify (pull_request)", Bucket: forge.BucketPass, State: "success"},
			{Name: "Sample suite / garden-integration (east west) (pull_request)", Bucket: forge.BucketFail, State: "failure"},
			{Name: "Sample suite / summary (pull_request)", Bucket: forge.BucketFail, State: "failure"},
		},
	}

	// Tick 1: triggers auto-rerun first.
	out1 := p.must("patrol", "--cutoff", "--merge")
	if !strings.Contains(out1, "ci-rerun "+branch) {
		t.Fatalf("tick 1: expected ci-rerun, got:\n%s", out1)
	}

	// Tick 1b (2m later, stale failure still shown on forge): must wait, NOT evict!
	p.now = p.now.Add(2 * time.Minute)
	outGrace := p.must("patrol", "--cutoff", "--merge")
	if !strings.Contains(outGrace, "waiting-ci-rerun "+branch) || strings.Contains(outGrace, "ci-auto-evicted") {
		t.Fatalf("tick 1b: expected waiting-ci-rerun without eviction during grace window, got:\n%s", outGrace)
	}
	if tr := p.state().Train(branch); tr == nil || len(tr.Units) != 2 {
		t.Fatalf("tick 1b: must not evict during rerun grace window, got %+v", tr)
	}

	// Tick 1c (3m later): forge transitions rerun check to pending -> recorded.
	p.now = p.now.Add(time.Minute)
	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: branch,
		HeadSHA: tipBefore,
		Checks: []forge.Check{
			{Name: "Sample suite / orchard-verify (pull_request)", Bucket: forge.BucketPass, State: "success"},
			{Name: "Sample suite / garden-integration (east west) (pull_request)", Bucket: forge.BucketPending, State: "pending"},
			{Name: "Sample suite / summary (pull_request)", Bucket: forge.BucketPending, State: "pending"},
		},
	}
	outPend := p.must("patrol", "--cutoff", "--merge")
	if strings.Contains(outPend, "ci-auto-evicted") {
		t.Fatalf("tick 1c: must not evict while pending, got:\n%s", outPend)
	}

	// Tick 2 (still within grace window, but pending was observed and now failed
	// again): auto-evicts sole poison pill garden-bad immediately, restores its
	// worktree, leaves a note, and re-checks + redispatches orchard-ok.
	p.now = p.now.Add(time.Minute)
	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: branch,
		HeadSHA: tipBefore,
		Checks: []forge.Check{
			{Name: "Sample suite / orchard-verify (pull_request)", Bucket: forge.BucketPass, State: "success"},
			{Name: "Sample suite / garden-integration (east west) (pull_request)", Bucket: forge.BucketFail, State: "failure"},
			{Name: "Sample suite / summary (pull_request)", Bucket: forge.BucketFail, State: "failure"},
		},
	}
	out2 := p.must("patrol", "--cutoff", "--merge")
	if !strings.Contains(out2, "ci-auto-evicted "+branch) || !strings.Contains(out2, "garden-bad") {
		t.Fatalf("tick 2: expected ci-auto-evicted garden-bad, got:\n%s", out2)
	}
	if !strings.Contains(out2, "dispatched "+branch+" (PR #1)") {
		t.Fatalf("tick 2: expected healthy remainder to redispatch PR #1, got:\n%s", out2)
	}
	st := p.state()
	tr := st.Train(branch)
	if tr == nil || len(tr.Units) != 1 || tr.Units[0].Name != "orchard-ok" {
		t.Fatalf("expected only orchard-ok on train after auto-evict, got %+v", tr)
	}
	if tipAfter := p.r.Git("rev-parse", branch); tipAfter == tipBefore {
		t.Fatalf("train branch tip did not change after auto-eviction")
	}
	restoredWT := filepath.Join(p.r.WorktreeBase(), "garden-bad")
	if _, err := os.Stat(restoredWT); err != nil {
		t.Fatalf("expected restored worktree for garden-bad at %s: %v", restoredWT, err)
	}
	u := st.Units["garden-bad"]
	if u == nil || len(u.Notes) == 0 || !strings.Contains(u.Notes[len(u.Notes)-1].Text, "auto-evicted") {
		t.Fatalf("expected auto-evict note on garden-bad, got %+v", u)
	}
}

func TestPatrolCIFailedAmbiguousMultiUnitDoesNotAutoEvict(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": strings.Join([]string{
			"version: 1",
			"checks:",
			"  unit:",
			"    - {name: ok, run: 'true'}",
			"  train:",
			"    - {name: ok, run: 'true'}",
			"scopes:",
			"  rules:",
			"    - {match: orchard/, scopes: [orchard]}",
			"schedule:",
			"  interval: 4h",
			"  cutoff_action: dispatch",
			"  empty_train: retire",
		}, "\n") + "\n",
	}, "chore(train): add orchard scope policy")
	p.r.Git("push", "-q", "origin", "main")

	p.makeReadyUnit("orchard-one", "orchard/one.go")
	p.makeReadyUnit("orchard-two", "orchard/two.go")
	p.must("board", "orchard-one", "orchard-two")
	p.must("seal")
	p.must("check", "--train")
	const branch = "train/main-1119-08"
	tip := p.r.Git("rev-parse", branch)
	p.must("coupling", "--record", "pass", "--reviewer", "opus", "--reviewed-sha", tip, "--summary", "ok")
	p.must("dispatch")

	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: branch,
		HeadSHA: tip,
		Checks: []forge.Check{
			{Name: "Sample suite / orchard-verify (pull_request)", Bucket: forge.BucketFail, State: "failure"},
		},
	}

	// First tick reruns; after grace period elapses, second tick sees ambiguous
	// failure (2 orchard candidates) and refuses to auto-evict either unit.
	_ = p.must("patrol", "--cutoff", "--merge")
	p.now = p.now.Add(policy.DefaultRerunGracePeriod + time.Minute)
	out := p.must("patrol", "--cutoff", "--merge")
	if !strings.Contains(out, "ci-failed "+branch) || strings.Contains(out, "ci-auto-evicted") {
		t.Fatalf("expected ci-failed without auto-eviction on ambiguous failure, got:\n%s", out)
	}
	if tr := p.state().Train(branch); tr == nil || len(tr.Units) != 2 {
		t.Fatalf("expected both units to remain aboard, got %+v", tr)
	}
}

func TestPatrolRerunSnapshotStaleWithUpdatedAt(t *testing.T) {
	rerunAt := time.Date(2030, 4, 10, 9, 0, 0, 0, time.UTC)
	staleSnap := forge.Snapshot{
		Checks: []forge.Check{
			{Name: "garden-test", Bucket: forge.BucketFail, UpdatedAt: rerunAt.Add(-3 * time.Minute).Format(time.RFC3339)},
		},
	}
	// Pre-rerun UpdatedAt stays stale past default 5m grace up to patrolRerunStaleMaxWait.
	if !patrolRerunSnapshotStale(staleSnap, rerunAt, 12*time.Minute, policy.DefaultRerunGracePeriod) {
		t.Fatal("expected pre-rerun UpdatedAt to be treated as stale within patrolRerunStaleMaxWait")
	}
	if patrolRerunSnapshotStale(staleSnap, rerunAt, patrolRerunStaleMaxWait+time.Minute, policy.DefaultRerunGracePeriod) {
		t.Fatal("expected stale wait to expire after patrolRerunStaleMaxWait")
	}
	// Fresh UpdatedAt after rerunAt confirms a new failure immediately.
	freshSnap := forge.Snapshot{
		Checks: []forge.Check{
			{Name: "garden-test", Bucket: forge.BucketFail, UpdatedAt: rerunAt.Add(90 * time.Second).Format(time.RFC3339)},
		},
	}
	if patrolRerunSnapshotStale(freshSnap, rerunAt, 2*time.Minute, policy.DefaultRerunGracePeriod) {
		t.Fatal("expected post-rerun UpdatedAt to be treated as a fresh failure immediately")
	}
}

func TestPatrolDoesNotPrewarmWhenDispatchedParentCIFails(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 8, 30, 0, 0, time.Local))
	marker := filepath.Join(t.TempDir(), "t2-checked")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": strings.Join([]string{
			"version: 1",
			"checks:",
			"  unit:",
			"    - {name: ok, run: 'true'}",
			"  train:",
			"    - {name: gate, reuse: none, run: 'if test -e b.txt; then touch " + marker + "; fi; true'}",
			"schedule:",
			"  interval: 2h",
			"  seal_at_units: 1",
			"  cutoff_action: dispatch",
			"  empty_train: retire",
			"  auto_rerun_failed_ci: false",
			"  auto_evict_failed_ci: false",
		}, "\n") + "\n",
	}, "chore(train): prewarm guard policy")
	p.r.Git("push", "-q", "origin", "main")

	// Dispatch parent train t1 first.
	p.makeReadyUnit("u1", "a.txt")
	p.must("board", "u1")
	p.must("patrol", "--cutoff")
	const parent = "train/main-1119-08"
	parentHead := p.r.Git("rev-parse", parent)

	// Mark parent remote CI as FAILING, then board & seal child train t2.
	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: parent,
		HeadSHA: parentHead,
		Checks: []forge.Check{
			{Name: "ci/test", Bucket: forge.BucketFail, State: "failure"},
		},
	}
	p.makeReadyUnit("u2", "b.txt")
	p.must("board", "u2")

	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "waiting-parent train/main-1119-08-2 (stacked on unlanded "+parent+")") {
		t.Fatalf("expected child train to wait while parent CI is red, got:\n%s", out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("child train should not prewarm while dispatched parent CI is failing")
	}
}

func TestPatrolCheckAutoEvictsBisectCulpritWhenEnabled(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": strings.Join([]string{
			"version: 1",
			"checks:",
			"  unit:",
			"    - {name: ok, run: 'true'}",
			"  train:",
			"    - {name: ok, run: 'true'}",
			"    - {name: no b, run: '! test -f b.txt'}",
			"schedule:",
			"  interval: 4h",
			"  cutoff_action: dispatch",
			"  empty_train: retire",
			"  auto_evict_failed_check: true",
		}, "\n") + "\n",
	}, "chore(train): enable auto_evict_failed_check")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}

	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	const branch = "train/main-1119-08"
	if !strings.Contains(out, "check-auto-evicted "+branch+": dropped u2") {
		t.Fatalf("expected bisect culprit u2 to be auto-evicted, got:\n%s", out)
	}
	if !strings.Contains(out, "dispatched "+branch+" (PR #1)") {
		t.Fatalf("expected healthy remainder (u1) to check and dispatch, got:\n%s", out)
	}
	st := p.state()
	tr := st.Train(branch)
	if tr == nil || len(tr.Units) != 1 || tr.Units[0].Name != "u1" {
		t.Fatalf("expected u1 aboard after auto-evict, got %+v", tr)
	}
	if _, err := os.Stat(filepath.Join(p.r.WorktreeBase(), "u2")); err != nil {
		t.Fatalf("expected u2 worktree to be restored: %v", err)
	}
	if u := st.Units["u2"]; u == nil || len(u.Notes) == 0 || !strings.Contains(u.Notes[len(u.Notes)-1].Text, "auto-evicted") {
		t.Fatalf("expected auto-evict note on u2, got %+v", u)
	}
}

func TestPatrolCIFailedWhilePendingDefersAlertForAutoRerun(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.makeReadyUnit("orchard-a", "orchard/a.go")
	p.must("board", "orchard-a")
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	p.must("patrol", "--cutoff")

	const branch = "train/main-1119-08"
	head := p.r.Git("rev-parse", branch)
	p.forge.Snapshots[1] = forge.Snapshot{
		Number:  1,
		URL:     "https://forge.test/demo/sample/pulls/1",
		State:   "OPEN",
		HeadRef: branch,
		HeadSHA: head,
		Checks: []forge.Check{
			{Name: "Sample suite / garden-preview (pull_request)", Bucket: forge.BucketFail, State: "failure"},
			{Name: "Sample suite / orchard-verify (pull_request)", Bucket: forge.BucketPending, State: "pending"},
		},
	}

	alertsFile := filepath.Join(t.TempDir(), "alerts.log")
	t.Setenv("TRAIN_PATROL_ALERT_CMD", "cat >> "+alertsFile)
	out := p.must("patrol", "--cutoff", "--merge")
	if !strings.Contains(out, "waiting-ci-fail-settle "+branch) {
		t.Fatalf("expected waiting-ci-fail-settle while pending checks remain, got:\n%s", out)
	}
	if strings.Contains(out, "ci-failed "+branch) {
		t.Fatalf("unexpected premature ci-failed while pending checks remain:\n%s", out)
	}
	if len(p.forge.Reruns) != 0 {
		t.Fatalf("reruns=%v, want 0 while jobs still pending", p.forge.Reruns)
	}
	if data, err := os.ReadFile(alertsFile); err == nil && len(data) > 0 {
		t.Fatalf("unexpected premature alert while pending checks remain: %s", string(data))
	}
}

func makeFakeReviewerPATH(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	codex := filepath.Join(bin, "codex")
	if err := os.WriteFile(codex, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + bin + ":" + os.Getenv("PATH")
}

// TestPatrolAutoEvictsConfirmedSlottedCheckCulpritByDefaultAndUnblocksStack
// checks the default policy (no explicit
// schedule.auto_evict_failed_check opt-in): a 3-unit sealed train fails a
// slotted train check due to u3 while a stacked child train waits behind it.
// Bisect confirms u3 with an independent head rerun, patrol drops u3 with
// --restore-worktree (recording unit.dropped), sends an alert through
// TRAIN_PATROL_ALERT_CMD, dispatches the healthy remainder, and unblocks the
// stacked child train.
func TestPatrolAutoEvictsConfirmedSlottedCheckCulpritByDefaultAndUnblocksStack(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2030, 4, 11, 22, 30, 0, 0, time.Local))
	p.runner = &runner.Fake{}
	p.extraEnv = []string{makeFakeReviewerPATH(t)}

	headHits := filepath.Join(t.TempDir(), "head-hits")
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": strings.Join([]string{
			"version: 1",
			"checks:",
			"  unit:",
			"    - {name: ok, run: 'true'}",
			"  train:",
			"    - {name: ok, run: 'true'}",
			"    - name: sort sample seeds",
			"      run: 'if test -f c.txt; then echo hit >> " + headHits + "; exit 1; fi'",
			"      slot: {name: test-sample-slot, max: 4}",
			"schedule:",
			"  interval: 2h",
			"  cutoff_action: dispatch",
			"  empty_train: retire",
		}, "\n") + "\n",
	}, "chore(train): slotted train check without explicit auto_evict_failed_check")
	p.r.Git("push", "-q", "origin", "main")

	// Parent train train/main-0411-22 carries 3 units; u3 breaks the slotted check.
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}, {"u3", "c.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	const parent = "train/main-0411-22"
	const child = "train/main-0412-00"

	// Seal parent at 00:00 cutoff and stack child train carrying u4.
	p.now = time.Date(2030, 4, 12, 0, 5, 0, 0, time.Local)
	p.makeReadyUnit("u4", "d.txt")
	p.must("board", "u4")
	// Advance past child's 02:00 cutoff so both parent and child are sealed.
	p.now = time.Date(2030, 4, 12, 2, 5, 0, 0, time.Local)

	alertsFile := filepath.Join(t.TempDir(), "alerts.log")
	t.Setenv("TRAIN_PATROL_ALERT_CMD", "cat >> "+alertsFile)

	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "check-auto-evicted "+parent+": dropped u3") {
		t.Fatalf("expected u3 to be auto-evicted by default, got:\n%s", out)
	}
	if !strings.Contains(out, "dispatched "+parent+" (PR #1)") {
		t.Fatalf("expected healthy remainder [u1, u2] to dispatch, got:\n%s", out)
	}
	if !strings.Contains(out, "waiting-parent "+child+" (prewarmed; stacked on unlanded "+parent+")") {
		t.Fatalf("expected stacked child %s to restack and prewarm, got:\n%s", child, out)
	}

	// Slotted step must have run at head at least 3 times: train check + bisect
	// first probe + bisect independent head rerun.
	hitData, err := os.ReadFile(headHits)
	if err != nil {
		t.Fatalf("read headHits: %v", err)
	}
	if hits := len(strings.Split(strings.TrimSpace(string(hitData)), "\n")); hits < 3 {
		t.Fatalf("expected >= 3 head executions (train check + bisect probe + head rerun), got %d", hits)
	}

	// Verify unit.dropped event with Restored=true and restored worktree on disk.
	l, err := ledger.Open(p.r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	foundDrop := false
	for _, ev := range evs {
		if ev.Type == model.TypeUnitDropped && ev.Subject == model.UnitSubject("u3") {
			dp, derr := model.Decode[model.UnitDropped](ev)
			if derr != nil {
				t.Fatal(derr)
			}
			if dp.Train == parent && dp.Restored {
				foundDrop = true
			}
		}
	}
	if !foundDrop {
		t.Fatal("expected unit.dropped event with Restored=true for u3")
	}
	if _, err := os.Stat(filepath.Join(p.r.WorktreeBase(), "u3")); err != nil {
		t.Fatalf("expected u3 worktree to be restored on disk: %v", err)
	}

	st := p.state()
	tr := st.Train(parent)
	if tr == nil || len(tr.Units) != 2 || tr.Units[0].Name != "u1" || tr.Units[1].Name != "u2" {
		t.Fatalf("expected parent remainder [u1, u2], got %+v", tr)
	}
	if u3 := st.Units["u3"]; u3 == nil || len(u3.Notes) == 0 || !strings.Contains(u3.Notes[len(u3.Notes)-1].Text, "auto-evicted") {
		t.Fatalf("expected auto-evict note on u3, got %+v", u3)
	}

	// Verify alert went through TRAIN_PATROL_ALERT_CMD.
	alertBytes, err := os.ReadFile(alertsFile)
	if err != nil {
		t.Fatalf("expected alert via TRAIN_PATROL_ALERT_CMD: %v", err)
	}
	if !strings.Contains(string(alertBytes), "check-auto-evicted "+parent+": dropped u3") {
		t.Fatalf("unexpected alert payload:\n%s", string(alertBytes))
	}

	// Once parent PR #1 lands on main, stacked child dispatches PR #2.
	p.r.Git("checkout", "-q", "main")
	p.r.Git("merge", "-q", "--ff-only", parent)
	p.r.Git("push", "-q", "origin", "main")
	p.must("land", "--train", "main-0411-22")
	out2 := p.must("patrol", "--cutoff")
	if !strings.Contains(out2, "dispatched "+child+" (PR #2)") {
		t.Fatalf("expected child dispatch after parent landed, got:\n%s", out2)
	}
}

// TestPatrolKeepsAlertOnlyForUnconfirmedOrFlakyCheckCulprit verifies that
// under the default policy, neither an unconfirmed slotted flake (where the
// head rerun passes) nor a previously-passing reusable flake (refused by
// bisect as undecided) triggers auto-eviction: patrol alerts only.
func TestPatrolKeepsAlertOnlyForUnconfirmedOrFlakyCheckCulprit(t *testing.T) {
	t.Run("slotted head rerun passes (unconfirmed flake)", func(t *testing.T) {
		p := newPatrolEnv(t, time.Date(2030, 4, 11, 22, 30, 0, 0, time.Local))
		counter := filepath.Join(t.TempDir(), "runs")
		// Runs 1 (train check) and 2 (bisect head probe 1) fail; run 3 (bisect
		// independent head rerun) passes, proving the failure did not confirm.
		script := fmt.Sprintf("n=$(cat %q 2>/dev/null || echo 0); n=$((n+1)); echo $n > %q; if test -f c.txt && [ $n -le 2 ]; then exit 1; fi", counter, counter)
		p.r.Commit(p.r.Root, map[string]string{
			".train/policy": strings.Join([]string{
				"version: 1",
				"checks:",
				"  unit:",
				"    - {name: ok, run: 'true'}",
				"  train:",
				"    - {name: ok, run: 'true'}",
				"    - name: sort sample seeds",
				"      run: '" + script + "'",
				"      reuse: none",
				"      slot: {name: test-sample-slot, max: 4}",
				"schedule:",
				"  interval: 2h",
				"  cutoff_action: dispatch",
				"  empty_train: retire",
			}, "\n") + "\n",
		}, "chore(train): flaky slotted check")
		p.r.Git("push", "-q", "origin", "main")

		for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}, {"u3", "c.txt"}} {
			p.makeReadyUnit(u[0], u[1])
			p.must("board", u[0])
		}
		p.now = time.Date(2030, 4, 12, 0, 5, 0, 0, time.Local)
		alertsFile := filepath.Join(t.TempDir(), "alerts.log")
		t.Setenv("TRAIN_PATROL_ALERT_CMD", "cat >> "+alertsFile)

		out := p.must("patrol", "--cutoff")
		if strings.Contains(out, "check-auto-evicted") {
			t.Fatalf("unconfirmed flake must not auto-evict:\n%s", out)
		}
		if !strings.Contains(out, "flaky or order-dependent") {
			t.Fatalf("expected flake diagnosis, got:\n%s", out)
		}
		if tr := p.state().Train("train/main-0411-22"); tr == nil || len(tr.Units) != 3 {
			t.Fatalf("expected all 3 units to stay aboard, got %+v", tr)
		}
		alertBytes, err := os.ReadFile(alertsFile)
		if err != nil || !strings.Contains(string(alertBytes), "flaky or order-dependent") {
			t.Fatalf("expected alert via TRAIN_PATROL_ALERT_CMD, err=%v body=%q", err, string(alertBytes))
		}
	})

	t.Run("previously passing reusable step refused by bisect as undecided", func(t *testing.T) {
		p := newPatrolEnv(t, time.Date(2030, 4, 11, 22, 30, 0, 0, time.Local))
		failFlag := filepath.Join(t.TempDir(), "flake-on")
		// Reusable step (default reuse != none): passes when failFlag is absent,
		// fails deterministically when failFlag is present (simulating an
		// environmental flake after an earlier PASS receipt on identical inputs).
		script := fmt.Sprintf("if test -f c.txt && test -f %q; then exit 1; fi", failFlag)
		p.r.Commit(p.r.Root, map[string]string{
			".train/policy": strings.Join([]string{
				"version: 1",
				"checks:",
				"  unit:",
				"    - {name: ok, run: 'true'}",
				"  train:",
				"    - {name: ok, run: 'true'}",
				"    - name: sort sample seeds",
				"      run: '" + script + "'",
				"      reuse: input-files",
				"      inputs: ['*']",
				"      slot: {name: test-sample-slot, max: 4}",
				"schedule:",
				"  interval: 2h",
				"  cutoff_action: dispatch",
				"  empty_train: retire",
			}, "\n") + "\n",
		}, "chore(train): reusable slotted check")
		p.r.Git("push", "-q", "origin", "main")

		for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}, {"u3", "c.txt"}} {
			p.makeReadyUnit(u[0], u[1])
			p.must("board", u[0])
		}
		// Record an earlier PASS receipt at the train head on identical inputs.
		p.must("check", "--train", "main-0411-22", "--fresh")

		// Now flip the environmental flake on and force a fresh failing train check.
		if err := os.WriteFile(failFlag, []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := p.run("check", "--train", "main-0411-22", "--fresh"); code != 1 {
			t.Fatalf("expected failing fresh train check, got exit %d", code)
		}

		p.now = time.Date(2030, 4, 12, 0, 5, 0, 0, time.Local)
		alertsFile := filepath.Join(t.TempDir(), "alerts.log")
		t.Setenv("TRAIN_PATROL_ALERT_CMD", "cat >> "+alertsFile)

		out := p.must("patrol", "--cutoff")
		if strings.Contains(out, "check-auto-evicted") {
			t.Fatalf("flaky culprit refused by bisect must not auto-evict:\n%s", out)
		}
		if !strings.Contains(out, "cutoff-blocked train/main-0411-22") || !strings.Contains(out, "bisect could not decide") {
			t.Fatalf("expected undecided alert-only outcome, got:\n%s", out)
		}
		if tr := p.state().Train("train/main-0411-22"); tr == nil || len(tr.Units) != 3 {
			t.Fatalf("expected all 3 units to stay aboard, got %+v", tr)
		}
		alertBytes, err := os.ReadFile(alertsFile)
		if err != nil || !strings.Contains(string(alertBytes), "bisect could not decide") {
			t.Fatalf("expected alert via TRAIN_PATROL_ALERT_CMD, err=%v body=%q", err, string(alertBytes))
		}
	})
}
