package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

const (
	patrolCIHealStateFile   = "patrol-ci-heal.json"
	patrolMaxAutoEvicts     = 2
	patrolRerunStaleMaxWait = 30 * time.Minute
)

// patrolCIHealState tracks per-head auto-reruns and per-train poison-pill
// evictions so patrol never enters an infinite rerun or eviction loop.
type patrolCIHealState struct {
	RerunHeads       map[string]string `json:"rerun_heads,omitempty"`
	RerunPendingSeen map[string]bool   `json:"rerun_pending_seen,omitempty"`
	EvictedCount     map[string]int    `json:"evicted_count,omitempty"`
	EvictedUnits     map[string]bool   `json:"evicted_units,omitempty"`
}

func loadPatrolCIHeal(stateDir string) patrolCIHealState {
	st := patrolCIHealState{
		RerunHeads:       map[string]string{},
		RerunPendingSeen: map[string]bool{},
		EvictedCount:     map[string]int{},
		EvictedUnits:     map[string]bool{},
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, patrolCIHealStateFile))
	if err != nil {
		return st
	}
	_ = json.Unmarshal(raw, &st)
	if st.RerunHeads == nil {
		st.RerunHeads = map[string]string{}
	}
	if st.RerunPendingSeen == nil {
		st.RerunPendingSeen = map[string]bool{}
	}
	if st.EvictedCount == nil {
		st.EvictedCount = map[string]int{}
	}
	if st.EvictedUnits == nil {
		st.EvictedUnits = map[string]bool{}
	}
	return st
}

// patrolNoteRerunPending records that a previously triggered CI rerun on t's
// current head has actually been observed in pending state on the forge, so a
// subsequent failure is known to be a fresh rerun result rather than a stale
// pre-rerun snapshot.
func patrolNoteRerunPending(stateDir string, t *state.Train) {
	snap, ok := patrolCISnapshot(t)
	if !ok || snap.HeadSHA == "" {
		return
	}
	_, _, pend := dlvCount(snap.Checks)
	if pend == 0 {
		return
	}
	heal := loadPatrolCIHeal(stateDir)
	headKey := t.Branch + "@" + snap.HeadSHA
	if heal.RerunHeads[headKey] == "" || heal.RerunPendingSeen[headKey] {
		return
	}
	heal.RerunPendingSeen[headKey] = true
	_ = savePatrolCIHeal(stateDir, heal)
}

func savePatrolCIHeal(stateDir string, st patrolCIHealState) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(stateDir, patrolCIHealStateFile+".tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(stateDir, patrolCIHealStateFile))
}

func patrolCISnapshot(t *state.Train) (forge.Snapshot, bool) {
	if t == nil || t.CI == nil {
		return forge.Snapshot{}, false
	}
	ci := t.CI
	snap := forge.Snapshot{
		Number:    ci.Number,
		URL:       ci.URL,
		State:     ci.State,
		Draft:     ci.Draft,
		Mergeable: ci.Mergeable,
		HeadSHA:   ci.HeadSHA,
		HeadRef:   ci.HeadRef,
		BaseRef:   ci.BaseRef,
	}
	for _, ch := range ci.Checks {
		snap.Checks = append(snap.Checks, forge.Check{
			Name:      ch.Name,
			Bucket:    ch.Bucket,
			State:     ch.State,
			URL:       ch.URL,
			UpdatedAt: ch.UpdatedAt,
		})
	}
	for _, r := range ci.Reviews {
		snap.Reviews = append(snap.Reviews, forge.Review{
			Author: r.Author,
			State:  r.State,
			Bot:    r.Bot,
		})
	}
	return snap, true
}

// patrolCIFailurePureChecks reports whether the recorded CI failure on t is
// strictly from completed failing checks (PR OPEN, no merge conflict, no
// CHANGES_REQUESTED review, no pending checks, and at least one failing check).
func patrolCIFailurePureChecks(snap forge.Snapshot) bool {
	if snap.State != "OPEN" || delivery.Conflicting(snap.Mergeable) {
		return false
	}
	if snap.ReviewDecision == "CHANGES_REQUESTED" {
		return false
	}
	latest := map[string]string{}
	for _, r := range snap.Reviews {
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			latest[r.Author] = r.State
		}
	}
	for _, st := range latest {
		if st == "CHANGES_REQUESTED" {
			return false
		}
	}
	pass, fail, pend := dlvCount(snap.Checks)
	_ = pass
	return fail > 0 && pend == 0
}

// patrolIsAggregateGateCheck reports whether a failing check with no candidate
// unit by scope looks like a workflow summary/gate job (such as "ci-gate").
func patrolIsAggregateGateCheck(name string) bool {
	low := strings.ToLower(name)
	for _, tok := range []string{"ci-gate", "merge-gate", "/ gate", " gate ", "(gate)", "all-checks", "summary"} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	trimmed := strings.TrimSpace(low)
	return trimmed == "gate" || strings.HasSuffix(trimmed, "/gate") || strings.HasSuffix(trimmed, "-gate")
}

// patrolCISolePoisonPills identifies units that can be safely auto-evicted
// after a remote CI failure persists past auto-rerun. It requires:
//   - pure check failures (no conflicts, no changes requested, no pending jobs);
//   - at least one uniquely attributed suspect unit;
//   - every unattributed failing check has 0 scope candidates and looks like an
//     aggregate gate job (no ambiguous multi-unit or unknown-scope failures);
//   - evicting those suspects leaves at least one healthy unit on the train.
func patrolCISolePoisonPills(t *state.Train, snap forge.Snapshot, scopes *policy.Scopes) ([]string, map[string][]string) {
	if t == nil || len(t.Units) <= 1 || !patrolCIFailurePureChecks(snap) {
		return nil, nil
	}
	suspects, unattributed := delivery.Attribute(t, snap, scopes)
	if len(suspects) == 0 {
		return nil, nil
	}
	for _, ua := range unattributed {
		if len(ua.Candidates) > 0 || !patrolIsAggregateGateCheck(ua.Check) {
			return nil, nil
		}
	}
	var units []string
	reasons := map[string][]string{}
	for _, s := range suspects {
		units = append(units, s.Unit)
		reasons[s.Unit] = s.Reasons
	}
	sort.Strings(units)
	if len(units) == 0 || len(units) >= len(t.Units) {
		return nil, nil
	}
	return units, reasons
}

// patrolNeedsRedispatch reports whether a dispatched train's local branch tip
// has moved away from the remote PR head (for example after dropping a
// poison-pill unit) and needs check --train + coupling + dispatch.
func patrolNeedsRedispatch(g *gitx.Git, t *state.Train) bool {
	if t == nil || t.Owner == state.OwnerPython || t.Status != state.TrainDispatched || t.PR.Number == 0 || !t.HasContent() {
		return false
	}
	if t.CI == nil || t.CI.State != "OPEN" || t.CI.HeadSHA == "" {
		return false
	}
	tip, err := g.RevParse(t.Branch)
	if err != nil || tip == "" {
		return false
	}
	return tip != t.CI.HeadSHA
}

// patrolCIFailurePendingSettle reports whether a PR has failing checks while
// other checks are still pending (and no merge conflict or CHANGES_REQUESTED
// review). While auto-rerun has not yet been used on this head, patrol waits
// for the remaining jobs to finish before rerunning or alerting.
func patrolCIFailurePendingSettle(snap forge.Snapshot) (fail, pend int, ok bool) {
	if snap.State != "OPEN" || delivery.Conflicting(snap.Mergeable) {
		return 0, 0, false
	}
	if snap.ReviewDecision == "CHANGES_REQUESTED" {
		return 0, 0, false
	}
	latest := map[string]string{}
	for _, r := range snap.Reviews {
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			latest[r.Author] = r.State
		}
	}
	for _, st := range latest {
		if st == "CHANGES_REQUESTED" {
			return 0, 0, false
		}
	}
	_, fail, pend = dlvCount(snap.Checks)
	return fail, pend, fail > 0 && pend > 0
}

// patrolHealFailedCI attempts bounded self-healing on a dispatched train whose
// remote CI is failing:
//  1. Auto-rerun failed CI jobs once per (train, head SHA) to filter transient flakes.
//  2. If CI is still failing on the same head after auto-rerun and all leaf
//     failures point unambiguously to a strict subset of units, auto-evict
//     those poison-pill units (--restore-worktree), leave notes, and let
//     patrol's advance phase re-check and re-dispatch the healthy remainder.
func patrolHealFailedCI(c *Ctx, pol *policy.Policy, t *state.Train, doCutoff, dryRun bool) (handled bool, action, alert string) {
	snap, ok := patrolCISnapshot(t)
	if !ok {
		return false, "", ""
	}
	tip, err := c.Git().RevParse(t.Branch)
	if err != nil || tip == "" || (snap.HeadSHA != "" && tip != snap.HeadSHA) {
		// Local tip already differs from remote PR head; step 3 will redispatch.
		return false, "", ""
	}

	heal := loadPatrolCIHeal(c.Ledger.Dir)
	headKey := t.Branch + "@" + snap.HeadSHA

	if fail, pend, settling := patrolCIFailurePendingSettle(snap); settling &&
		pol.Schedule.AutoRerunFailedCIEnabled() && heal.RerunHeads[headKey] == "" {
		return true, fmt.Sprintf("waiting-ci-fail-settle %s (PR #%d): %d check(s) failed while %d still pending; deferring auto-rerun and alert",
			t.Branch, t.PR.Number, fail, pend), ""
	}
	if !patrolCIFailurePureChecks(snap) {
		return false, "", ""
	}

	// Step 1: auto-rerun once per (train, head SHA).
	if pol.Schedule.AutoRerunFailedCIEnabled() && heal.RerunHeads[headKey] == "" {
		fg, ferr := dlvForge(c, "", 0)
		if ferr == nil {
			if runner, ok := fg.(forge.CIRerunner); ok {
				if dryRun {
					return true, fmt.Sprintf("would-ci-rerun %s (PR #%d, head %s)", t.Branch, t.PR.Number, delivery.Short(snap.HeadSHA)), ""
				}
				n, rerr := runner.RerunFailed(c.Context, t.PR.Number, snap.HeadSHA)
				if rerr == nil && n > 0 {
					heal.RerunHeads[headKey] = c.Now().UTC().Format(time.RFC3339)
					_ = savePatrolCIHeal(c.Ledger.Dir, heal)
					return true, fmt.Sprintf("ci-rerun %s (PR #%d, head %s): triggered %d failed job/run rerun(s)", t.Branch, t.PR.Number, delivery.Short(snap.HeadSHA), n), ""
				}
				if rerr != nil {
					fmt.Fprintf(c.Stderr, "  patrol: auto-rerun %s (PR #%d) failed: %v\n", t.Branch, t.PR.Number, rerr)
				}
			}
		}
	}

	// Step 1b: if we already triggered a rerun on this head, wait while the
	// forge may still be serving the pre-rerun failure snapshot:
	//   - Once we observe pending checks on this head (RerunPendingSeen), a
	//     subsequent failure is known to be fresh.
	//   - Otherwise, if failing checks report UpdatedAt timestamps, wait (up to
	//     patrolRerunStaleMaxWait) until at least one failing check updates past
	//     rerunAt; if timestamps are absent, wait for pol.Schedule.RerunGraceDuration().
	if rerunStamp := heal.RerunHeads[headKey]; rerunStamp != "" && !heal.RerunPendingSeen[headKey] {
		if rerunAt, perr := time.Parse(time.RFC3339, rerunStamp); perr == nil {
			elapsed := c.Now().Sub(rerunAt)
			if patrolRerunSnapshotStale(snap, rerunAt, elapsed, pol.Schedule.RerunGraceDuration()) {
				return true, fmt.Sprintf("waiting-ci-rerun %s (PR #%d, head %s): rerun triggered %s ago; waiting for forge status refresh",
					t.Branch, t.PR.Number, delivery.Short(snap.HeadSHA), formatPatrolDur(elapsed)), ""
			}
		}
	}

	// Step 2: after rerun has already been attempted (or auto-rerun is disabled),
	// auto-evict uniquely attributed poison pills when safe.
	if !doCutoff || !pol.Schedule.AutoEvictFailedCIEnabled() {
		return false, "", ""
	}
	if pol.Schedule.AutoRerunFailedCIEnabled() && heal.RerunHeads[headKey] == "" {
		// Auto-rerun did not run (e.g. forge has no CIRerunner or API error):
		// do not evict blindly without at least one rerun when rerun is enabled,
		// unless the forge does not implement CIRerunner at all.
		fg, ferr := dlvForge(c, "", 0)
		if ferr != nil {
			return false, "", ""
		}
		if _, supportsRerun := fg.(forge.CIRerunner); supportsRerun {
			return false, "", ""
		}
	}

	evict, reasons := patrolCISolePoisonPills(t, snap, &pol.Scopes)
	if len(evict) == 0 {
		return false, "", ""
	}
	if heal.EvictedCount[t.Branch]+len(evict) > patrolMaxAutoEvicts {
		return false, "", ""
	}
	for _, u := range evict {
		if heal.EvictedUnits[t.Branch+":"+u] {
			return false, "", ""
		}
	}
	if dryRun {
		return true, fmt.Sprintf("would-ci-auto-evict %s (PR #%d): drop %s", t.Branch, t.PR.Number, strings.Join(evict, ", ")), ""
	}

	var dropped []string
	for _, u := range evict {
		if derr := patrolRunSub(c, "drop", u, "--train", t.Branch, "--restore-worktree"); derr != nil {
			fmt.Fprintf(c.Stderr, "  patrol: auto-evict %s from %s failed: %v\n", u, t.Branch, derr)
			break
		}
		dropped = append(dropped, u)
		heal.EvictedCount[t.Branch]++
		heal.EvictedUnits[t.Branch+":"+u] = true
		why := strings.Join(reasons[u], "; ")
		note := fmt.Sprintf("patrol auto-evicted from %s (PR #%d %s) after remote CI failed repeatedly: %s. Fix in restored worktree and re-board.", t.Branch, t.PR.Number, snap.URL, why)
		_ = patrolRunSub(c, "note", u, note)
	}
	if len(dropped) == 0 {
		return false, "", ""
	}
	_ = savePatrolCIHeal(c.Ledger.Dir, heal)
	msg := fmt.Sprintf("ci-auto-evicted %s (PR #%d): dropped %s and restored worktree(s); re-checking remaining %d unit(s)",
		t.Branch, t.PR.Number, strings.Join(dropped, ", "), len(t.Units)-len(dropped))
	return true, msg, msg
}

// patrolRerunSnapshotStale reports whether a failing CI snapshot after rerunAt
// is still likely the pre-rerun status rather than a fresh rerun failure.
func patrolRerunSnapshotStale(snap forge.Snapshot, rerunAt time.Time, elapsed, grace time.Duration) bool {
	if elapsed < 0 {
		return true
	}
	hasTimestamp := false
	for _, ch := range snap.Checks {
		if ch.Bucket != forge.BucketFail || strings.TrimSpace(ch.UpdatedAt) == "" {
			continue
		}
		if updatedAt, err := time.Parse(time.RFC3339, ch.UpdatedAt); err == nil {
			hasTimestamp = true
			if updatedAt.After(rerunAt) {
				return false
			}
		}
	}
	if hasTimestamp {
		return elapsed < patrolRerunStaleMaxWait
	}
	return elapsed < grace
}

// patrolAutoEvictCheckCulprits drops bisect-confirmed culprit units from a
// sealed train whose local train check failed, using the same per-train cap
// and no-repeat guards as remote CI auto-eviction.
func patrolAutoEvictCheckCulprits(c *Ctx, t *state.Train, culprits []string, summary string) (dropped []string, msg string) {
	if t == nil || len(culprits) == 0 || len(culprits) >= len(t.Units) {
		return nil, ""
	}
	heal := loadPatrolCIHeal(c.Ledger.Dir)
	if heal.EvictedCount[t.Branch]+len(culprits) > patrolMaxAutoEvicts {
		return nil, ""
	}
	for _, u := range culprits {
		if heal.EvictedUnits[t.Branch+":"+u] {
			return nil, ""
		}
	}
	for _, u := range culprits {
		if derr := patrolRunSub(c, "drop", u, "--train", t.Branch, "--restore-worktree"); derr != nil {
			fmt.Fprintf(c.Stderr, "  patrol: auto-evict %s from %s failed: %v\n", u, t.Branch, derr)
			break
		}
		dropped = append(dropped, u)
		heal.EvictedCount[t.Branch]++
		heal.EvictedUnits[t.Branch+":"+u] = true
		note := fmt.Sprintf("patrol auto-evicted from %s after local train check bisect confirmed this unit as culprit (%s). Fix in restored worktree and re-board.", t.Branch, summary)
		_ = patrolRunSub(c, "note", u, note)
	}
	if len(dropped) == 0 {
		return nil, ""
	}
	_ = savePatrolCIHeal(c.Ledger.Dir, heal)
	msg = fmt.Sprintf("check-auto-evicted %s: dropped %s and restored worktree(s); re-checking remaining %d unit(s)",
		t.Branch, strings.Join(dropped, ", "), len(t.Units)-len(dropped))
	return dropped, msg
}
