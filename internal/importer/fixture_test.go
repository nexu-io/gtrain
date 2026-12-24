package importer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
)

// A synthetic legacy state directory with mixed review sources:
// a landed train with one boarded unit reviewed three times, an assembling
// train stacked on it, an open unit with one blocking review, a unit that
// was re-spawned (its two earlier reviews survive only as report files), a
// report file whose unit no longer exists, and a report written just now
// that the legacy writer has not recorded yet.

var fixtureNow = mustTimeT("2026-11-12T12:00:00Z")

func mustTimeT(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

const (
	sha1 = "1111111111111111111111111111111111111111"
	sha2 = "2222222222222222222222222222222222222222"
	sha3 = "3333333333333333333333333333333333333333"
	sha4 = "4444444444444444444444444444444444444444"
	sha5 = "5555555555555555555555555555555555555555"
	sha6 = "6666666666666666666666666666666666666666"
)

type obj = map[string]any

func review(dir, unit string, round int, sha, verdict, at string) obj {
	return obj{
		"round": round, "sha": sha, "reviewed_sha": sha, "verdict": verdict, "reviewer": "codex:gpt-example",
		"summary": "round " + verdict, "findings": []any{obj{"p": "P1", "where": "a.go:1", "title": "t"}},
		"report_path": filepath.Join(dir, "reviews", reportName(unit, round, sha)), "at": at,
	}
}

func reportName(unit string, round int, sha string) string {
	return "L1-" + unit + "-r" + string(rune('0'+round)) + "-" + sha[:10] + ".md"
}

func fixtureState(dir string) obj {
	seedHistory := []any{
		review(dir, "seed-fix", 1, sha4, "block", "2026-01-02T08:30:00Z"),
		review(dir, "seed-fix", 2, sha4, "block", "2026-01-02T08:40:00Z"),
		review(dir, "seed-fix", 3, sha4, "pass", "2026-01-02T08:50:00Z"),
	}
	roseHist := []any{review(dir, "garden-labels", 1, sha5, "block", "2026-01-02T12:05:00Z")}
	return obj{
		"version":      1,
		"active_train": "train/0.2.2",
		"trains": obj{
			"train/0.2.1": obj{
				"base": "origin/main", "base_sha": sha1, "branch": "train/0.2.1", "checked_sha": sha3,
				"contract_sha": sha2, "created_at": "2026-01-02T08:00:00Z", "landed_at": "2026-01-02T20:00:00Z",
				"sealed_at": "2026-01-02T11:00:00Z", "sealed_by": "agent:claude-0000aaaa", "status": "landed",
				"parent_train": nil, "last_check_log": "/repo/.git/train/logs/train-0.2.1.log",
				"check_steps": obj{"seed vet": obj{"at": "2026-01-02T10:00:00Z", "cmd": "go vet", "elapsed": 12.4, "sha": sha3}},
				"coupling": obj{"at": "2026-01-02T10:30:00Z", "report_path": "/repo/.git/train/reviews/L2-0.2.1-3333333333.md",
					"sha": sha3, "summary": "Cross-unit coupling clean", "verdict": "pass"},
				"pr": obj{"draft": false, "host": "forgejo", "number": 42, "url": "https://forge.example/org/repo/pulls/42"},
				"sync": obj{"at": "2026-01-02T08:10:00Z", "log": "/repo/.git/train/logs/sync.log", "merge_sha": sha2,
					"replayed_conflict": false, "resolved": []any{"seed/go.mod"}, "vendor_sha": "9999999999999999999999999999999999999999"},
				"units": []any{obj{
					"boarded_at": "2026-01-02T09:00:00Z", "depends_on": []any{}, "deps_named": []any{}, "deps_position": []any{},
					"files": []any{"seed/internal/a.go"}, "fix": true, "fork_point": sha2, "name": "seed-fix",
					"resolved_conflict": false, "review_rounds": 3, "review_sha": sha4, "reviewer": "codex:gpt-example",
					"source_branch": "unit/seed-fix", "source_head": sha4, "summary": "fix(seed): retry once",
					"train_shas": []any{sha3},
				}},
			},
			"train/0.2.2": obj{
				"base": "origin/main", "base_sha": sha3, "branch": "train/0.2.2", "checked_sha": nil, "contract_sha": nil,
				"coupling":   obj{"report_path": nil, "sha": nil, "summary": nil, "verdict": nil},
				"created_at": "2026-01-02T11:05:00Z", "parent_train": "train/0.2.1",
				"pr": obj{"draft": true, "host": nil, "number": nil, "url": nil}, "status": "assembling", "units": []any{},
			},
		},
		"units": obj{
			"seed-fix": obj{
				"boarded_train": "train/0.2.1", "branch": "unit/seed-fix", "created_at": "2026-01-02T08:20:00Z",
				"depends_on": []any{}, "fork_point": sha2, "name": "seed-fix", "review": seedHistory[2], "review_history": seedHistory,
				"scopes": []any{"seed"}, "spec": nil, "status": "landed", "target_train": "train/0.2.1",
				"worktree": "/home/example/code/.worktree/repo/seed-fix", "worktree_removed": true,
				"check": obj{"at": "2026-01-02T08:45:00Z", "commands": []any{}, "log_path": "/l", "ok": true, "reused": []any{}, "sha": sha4},
			},
			"garden-labels": obj{
				"boarded_train": nil, "branch": "unit/garden-labels", "created_at": "2026-01-02T11:10:00Z",
				"depends_on": []any{"seed-fix"}, "deps_named": []any{"seed-fix"}, "deps_position": []any{},
				"dep_heads": obj{"seed-fix": sha4}, "fork_point": sha4, "name": "garden-labels",
				"review": roseHist[0], "review_history": roseHist, "scopes": []any{"garden"},
				"spec": "Sort seed packets by planting depth", "status": "open", "target_train": "train/0.2.2",
				"worktree": "/home/example/code/.worktree/repo/garden-labels", "check": nil,
				"contacts": obj{"agent:codex-0000bbbb": obj{"at": "2026-01-02T12:00:00Z", "last_cmd": "check", "reach": "codex resume 0000bbbb"}},
				"notes": []any{obj{"at": "2026-01-02T12:05:00Z", "by": "review:codex:gpt-example", "closed": nil, "id": 1,
					"reply": false, "seen": nil, "text": "L1 review of 5555555555: BLOCK"}},
				"review_running": obj{"at": "2026-01-02T12:10:00Z", "log": "/l2", "pid": 4242, "sha": sha6},
			},
			"herb": obj{
				"boarded_train": nil, "branch": "unit/herb", "created_at": "2026-01-03T09:00:00Z", "depends_on": []any{},
				"fork_point": sha3, "name": "herb", "review": nil, "review_history": []any{}, "scopes": []any{},
				"spec": "herb", "status": "open", "target_train": "train/0.2.2", "worktree": "/home/example/code/.worktree/repo/herb",
				"check": nil,
			},
		},
	}
}

type reviewFile struct {
	name, body string
	mtime      time.Time
}

func fixtureReviews(dir string) []reviewFile {
	var out []reviewFile
	// Files referenced by state entries.
	for _, r := range []struct {
		unit  string
		round int
		sha   string
	}{{"seed-fix", 1, sha4}, {"seed-fix", 2, sha4}, {"seed-fix", 3, sha4}, {"garden-labels", 1, sha5}} {
		out = append(out, reviewFile{reportName(r.unit, r.round, r.sha), "ok\n\nVERDICT: PASS\n", mustTimeT("2026-01-02T09:00:00Z")})
	}
	return append(out,
		// herb was re-spawned at 2026-01-03T09:00Z; its two earlier reviews remain as files.
		reviewFile{"L1-herb-r1-aaaaaaaaaa.md", "herb list omits basil\n\n**VERDICT: BLOCK**\n", mustTimeT("2026-01-02T15:00:00Z")},
		reviewFile{"L1-herb-r2-bbbbbbbbbb.md", "# L1 Review Round 2 (herb @ bbbb)\n\nReviewer: opus\nReviewed commit: bbbb\nSummary: fine now\n\nVERDICT: PASS\n", mustTimeT("2026-01-02T16:00:00Z")},
		// A unit that no longer exists, in the legacy naming.
		reviewFile{"L1-gone-cccccccccc.md", "", mustTimeT("2026-01-01T10:00:00Z")},
		// Written a minute ago: the legacy writer has not recorded it yet.
		reviewFile{"L1-garden-labels-r2-dddddddddd.md", "VERDICT: PASS\n", fixtureNow.Add(-time.Minute)},
		// Not reviews of their own.
		reviewFile{"L1-herb-r1-aaaaaaaaaa.1.md", "VERDICT: BLOCK\n", mustTimeT("2026-01-02T15:00:00Z")},
		reviewFile{"L2-0.2.1-3333333333.md", "VERDICT: PASS\n", mustTimeT("2026-01-02T10:30:00Z")},
		reviewFile{"worker-herb-20260102-000000.md", "done\n", mustTimeT("2026-01-02T10:30:00Z")},
	)
}

// The fixture's L1 count after deduplication: 4 state entries plus
// the unreferenced L1 files (herb ×2, gone, the recent garden-labels one).
const (
	fixtureL1Entries = 4
	fixtureL1Orphans = 4
)

// writeFixture writes state.json (sorted keys, two-space indent
// saves it) and reviews/ into dir.
func writeFixture(t *testing.T, dir string, st obj) {
	t.Helper()
	writeState(t, dir, st)
	if err := os.MkdirAll(filepath.Join(dir, "reviews"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtureReviews(dir) {
		p := filepath.Join(dir, "reviews", f.name)
		if err := os.WriteFile(p, []byte(f.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, f.mtime, f.mtime); err != nil {
			t.Fatal(err)
		}
	}
}

func writeState(t *testing.T, dir string, st obj) {
	t.Helper()
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "state.json.tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "state.json")); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) (*ledger.Ledger, obj) {
	t.Helper()
	dir := t.TempDir()
	st := fixtureState(dir)
	writeFixture(t, dir, st)
	l, err := ledger.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return l, st
}

func countTypes(events []model.Event) map[string]int {
	out := map[string]int{}
	for _, ev := range Flatten(events) {
		out[ev.Type]++
		if ev.Type == model.TypeReviewFinished {
			var p model.ReviewFinished
			_ = json.Unmarshal(ev.Data, &p)
			out[ev.Type+"/"+p.Level]++
		}
	}
	return out
}
