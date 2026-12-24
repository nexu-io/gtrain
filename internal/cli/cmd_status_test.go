package cli_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/cli"
	"github.com/nexu-io/gtrain/internal/importer"
	"github.com/nexu-io/gtrain/internal/testutil"
	"github.com/nexu-io/gtrain/internal/testutil/clitest"
)

var update = flag.Bool("update", false, "rewrite the status golden files")

type obj = map[string]any

// pyRepo is a repository whose train state came from a legacy import: every
// status branch (markers, missing tips, stale and sealed trains, unit
// check/review states, moved dependencies, paused sync and replay,
// unmanaged worktrees) has a case. All records are synthetic.
type pyRepo struct {
	r    *testutil.Repo
	shas map[string]string // name → commit
	now  time.Time
}

func newPyRepo(t *testing.T, now time.Time) *pyRepo {
	t.Helper()
	r := testutil.NewRepo(t)
	f := &pyRepo{r: r, now: now, shas: map[string]string{"c0": r.RevParse("HEAD")}}
	at := func(d time.Duration) string { return now.Add(d).UTC().Format(time.RFC3339) }

	seed := r.AddWorktree("seed-fix", "unit/seed-fix", "main")
	f.shas["seed"] = r.Commit(seed, map[string]string{"seed/a.go": "package seed\n"}, "fix(seed): retry once")
	r.Git("worktree", "remove", seed)
	r.Branch("train/0.2.2", f.shas["seed"])
	r.Branch("train/0.2.3", f.shas["seed"])
	rose := r.AddWorktree("rose", "unit/rose", "main")
	f.shas["rose"] = r.Commit(rose, map[string]string{"web/rose.ts": "rose\n"}, "feat(garden): sort rose labels")
	herb := r.AddWorktree("herb", "unit/herb", "main")
	f.shas["herb"] = r.Commit(herb, map[string]string{"web/herb.ts": "herb\n"}, "feat(garden): herb")
	old := r.AddWorktree("old", "unit/old", "main")
	r.AddWorktree("stray", "unit/stray", "main")
	if err := os.MkdirAll(filepath.Join(r.WorktreeBase(), "junk"), 0o755); err != nil {
		t.Fatal(err)
	}
	ghost := filepath.Join(r.WorktreeBase(), "ghost")
	c0, p1 := f.shas["c0"], f.shas["seed"]

	coupling := func(sha, verdict any) obj {
		return obj{"report_path": nil, "sha": sha, "summary": nil, "verdict": verdict}
	}
	pr := obj{"draft": true, "host": nil, "number": nil, "url": nil}
	unit := func(name, status, wt, fork string) obj {
		return obj{"boarded_train": nil, "branch": "unit/" + name, "check": nil, "created_at": at(-48 * time.Hour),
			"depends_on": []any{}, "deps_named": []any{}, "deps_position": []any{}, "fork_point": fork, "name": name,
			"review": nil, "review_history": []any{}, "scopes": []any{}, "spec": nil, "status": status,
			"target_train": "train/0.2.2", "worktree": wt}
	}
	review := func(sha, verdict string) obj {
		return obj{"at": at(-time.Hour), "findings": []any{}, "report_path": "/r.md", "reviewed_sha": sha,
			"reviewer": "codex:gpt-example", "round": 1, "sha": sha, "summary": verdict, "verdict": verdict}
	}
	units := obj{}
	units["seed-fix"] = unit("seed-fix", "boarded", seed, c0)
	units["seed-fix"].(obj)["boarded_train"] = "train/0.2.2"
	units["seed-fix"].(obj)["worktree_removed"] = true
	units["seed-fix"].(obj)["contacts"] = obj{"agent:codex-0000bbbb": obj{"at": at(-3 * time.Hour), "last_cmd": "check", "reach": "codex resume 0000bbbb"}}
	note := func(id int, closed any) obj {
		return obj{"at": at(-2 * time.Hour), "by": "agent:claude-0000aaaa", "closed": closed, "id": id, "reply": false, "seen": nil, "text": "please rebase"}
	}
	units["seed-fix"].(obj)["notes"] = []any{note(1, nil), note(2, nil), note(3, obj{"at": at(-time.Hour), "by": "x", "reason": "done"})}

	units["rose"] = unit("rose", "open", rose, c0)
	u := units["rose"].(obj)
	u["check"] = obj{"at": at(-time.Hour), "commands": []any{}, "log_path": "/l", "ok": true, "reused": []any{}, "sha": f.shas["rose"]}
	u["review"], u["review_history"] = review(f.shas["rose"], "block"), []any{review(f.shas["rose"], "block")}
	u["scopes"] = []any{"garden", "api"}
	u["depends_on"], u["deps_named"], u["dep_heads"] = []any{"seed-fix"}, []any{"seed-fix"}, obj{"seed-fix": c0}

	units["herb"] = unit("herb", "open", herb, c0)
	u = units["herb"].(obj)
	u["check"] = obj{"at": at(-time.Hour), "commands": []any{}, "log_path": "/l", "ok": true, "reused": []any{}, "sha": c0}
	u["review_running"] = obj{"at": at(-5 * time.Minute), "log": "/l", "pid": os.Getpid(), "sha": f.shas["herb"]}
	u["contacts"] = obj{
		"agent:codex-0000bbbb":  obj{"at": at(-2 * time.Hour), "last_cmd": "spawn"},
		"agent:claude-0000aaaa": obj{"at": at(-time.Hour), "last_cmd": "check"},
	}

	units["ghost"] = unit("ghost", "open", ghost, c0)
	u = units["ghost"].(obj)
	u["check"] = obj{"at": at(-time.Hour), "commands": []any{}, "log_path": "/l", "ok": false, "reused": []any{}, "sha": c0}
	u["review"] = review(c0, "incomplete")

	units["old"] = unit("old", "evicted", old, c0)
	units["old"].(obj)["review"] = review(p1, "pass")

	units["done"] = unit("done", "landed", filepath.Join(r.WorktreeBase(), "done"), c0)

	entry := obj{"boarded_at": at(-20 * time.Hour), "depends_on": []any{}, "deps_named": []any{}, "deps_position": []any{},
		"files": []any{"seed/a.go"}, "fix": true, "fork_point": c0, "name": "seed-fix", "resolved_conflict": false,
		"review_rounds": 2, "review_sha": p1, "reviewer": "codex:gpt-example", "source_branch": "unit/seed-fix",
		"source_head": p1, "summary": "fix(seed): retry once", "train_shas": []any{p1}}
	trains := obj{
		"train/0.2.1": obj{"base": "origin/main", "base_sha": c0, "branch": "train/0.2.1", "checked_sha": nil,
			"contract_sha": nil, "coupling": coupling(nil, nil), "created_at": at(-72 * time.Hour), "landed_at": at(-50 * time.Hour),
			"parent_train": nil, "pr": pr, "status": "landed", "units": []any{}},
		"train/0.2.2": obj{"base": "origin/main", "base_sha": c0, "branch": "train/0.2.2", "checked_sha": p1,
			"contract_sha": nil, "coupling": coupling(p1, "pass"), "created_at": at(-49 * time.Hour), "parent_train": "train/0.2.1",
			"pr":     obj{"draft": true, "host": "forgejo", "number": 7, "url": "https://forge.example/o/r/pulls/7"},
			"sync":   obj{"at": at(-30 * time.Hour), "log": "/l", "merge_sha": p1, "vendor_sha": "9999999999999999999999999999999999999999"},
			"status": "assembling", "units": []any{entry}},
		"train/0.2.3": obj{"base": "origin/main", "base_sha": c0, "branch": "train/0.2.3", "checked_sha": nil,
			"contract_sha": nil, "coupling": coupling(c0, "block"), "created_at": at(-10 * time.Hour), "parent_train": "train/0.2.2",
			"pending_sync": obj{"at": at(-time.Hour), "conflicts": []any{"seed/go.mod", "seed/go.sum"}, "pre_sha": p1,
				"worktree": filepath.Join(r.Home, "sync-wt")},
			"pr": pr, "sealed_at": at(-9 * time.Hour), "sealed_by": "agent:claude-0000aaaa", "status": "assembling", "units": []any{}},
		"train/0.2.4": obj{"base": "origin/main", "base_sha": c0, "branch": "train/0.2.4", "checked_sha": nil,
			"contract_sha": nil, "coupling": coupling(nil, nil), "created_at": at(-8 * time.Hour), "parent_train": nil,
			"pr": pr, "sealed_at": at(-7 * time.Hour), "status": "dispatched", "units": []any{}},
	}
	st := obj{"version": 1, "active_train": "train/0.2.2", "trains": trains, "units": units, "pending_board": nil,
		"pending_replay": obj{"train": "train/0.2.4", "worktree": filepath.Join(r.Home, "replay-wt"), "new_base_sha": c0,
			"queue": []any{}, "done": []any{}, "pre_sha": c0}}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	r.WriteFile(r.StateDir, "state.json", string(b)+"\n")
	// An L1 report only the file remembers (its unit was re-spawned).
	r.WriteFile(r.StateDir, "reviews/L1-herb-r1-aaaaaaaaaa.md", "herb list omits basil\n\nVERDICT: BLOCK\n")
	old1 := now.Add(-100 * time.Hour)
	if err := os.Chtimes(filepath.Join(r.StateDir, "reviews/L1-herb-r1-aaaaaaaaaa.md"), old1, old1); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *pyRepo) opts(extraEnv ...string) cli.Options {
	o := clitest.Options(f.r, f.r.Root, extraEnv...)
	o.Prog = "train" // compared with the legacy writer's own strings
	if !f.now.IsZero() {
		o.Now = func() time.Time { return f.now }
	}
	return o
}

// scrub replaces the temporary paths and commit names with stable tokens.
func (f *pyRepo) scrub(s string) string {
	s = strings.ReplaceAll(s, f.r.Home, "$HOME")
	names := make([]string, 0, len(f.shas))
	for n := range f.shas {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s = strings.ReplaceAll(s, f.shas[n][:10], "<"+n+">")
	}
	return s
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("%s differs (go test -run %s -update to rewrite):\n--- got\n%s\n--- want\n%s", name, t.Name(), got, want)
	}
}

var fixedNow = time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)

func TestStatusOfLegacyState(t *testing.T) {
	f := newPyRepo(t, fixedNow)
	res := clitest.MustRun(t, f.opts(), "status")
	golden(t, "status.golden", f.scrub(res.Stdout))

	res = clitest.MustRun(t, f.opts("TRAIN_NAME=0.2.3", "TRAIN_AS=agent:claude-0000aaaa"), "ls")
	golden(t, "status-session.golden", f.scrub(res.Stdout))
}

func TestStatusJSONUsesLegacyLayout(t *testing.T) {
	f := newPyRepo(t, fixedNow)
	out := clitest.MustRun(t, f.opts(), "status", "--json").Stdout
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(out)); err != nil {
		t.Fatal(err)
	}
	want, err := importer.PyIndent(compact.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if out != string(want)+"\n" {
		t.Fatal("status --json is not json.dumps(indent=2) output")
	}
	if doc["active_train"] != "train/0.2.2" || len(doc["trains"].(map[string]any)) != 4 || len(doc["units"].(map[string]any)) != 6 {
		t.Fatalf("status --json: %s", out[:200])
	}
	if !strings.Contains(out, `"spec": null,`) || !strings.Contains(out, `"worktree_removed": true`) || doc["session_train"] != nil {
		t.Fatal("records are not printed in their original layout")
	}
}

func TestWhoLogAndStatsOfLegacyState(t *testing.T) {
	f := newPyRepo(t, fixedNow)
	o := f.opts("TRAIN_AS=agent:claude-0000aaaa")

	who := clitest.MustRun(t, o, "who", "seed-fix").Stdout
	for _, want := range []string{"seed-fix", "agent:codex-0000bbbb", "note #1", "note #2", "please rebase"} {
		if !strings.Contains(who, want) {
			t.Errorf("who seed-fix lacks %q:\n%s", want, who)
		}
	}
	if res := clitest.Run(t, o, "who", "nope"); res.Code != 1 || !strings.Contains(res.Stderr, "unit 'nope' is not registered") {
		t.Errorf("who nope: %d %q", res.Code, res.Stderr)
	}

	logged := clitest.MustRun(t, o, "log", "--unit", "herb", "--type", "review").Stdout
	if !strings.Contains(logged, "review.finished unit:herb level=L1 verdict=block") || !strings.Contains(logged, "L1-herb-r1-aaaaaaaaaa.md") {
		t.Errorf("the file-only review is not in the log:\n%s", logged)
	}
	var evs []map[string]any
	if err := json.Unmarshal([]byte(clitest.MustRun(t, o, "log", "--type", "review", "--json").Stdout), &evs); err != nil {
		t.Fatal(err)
	}
	var reviewed []string
	for _, e := range evs {
		reviewed = append(reviewed, strings.TrimPrefix(e["subject"].(string), "unit:"))
	}
	sort.Strings(reviewed)
	// rose (review_history), ghost and old (review only), herb (the file).
	if strings.Join(reviewed, ",") != "ghost,herb,old,rose" {
		t.Errorf("log --type review: %v", reviewed)
	}
	if res := clitest.Run(t, o, "log", "--since", "yesterday"); res.Code != 64 {
		t.Errorf("log --since yesterday: exit %d", res.Code)
	}

	stats := clitest.MustRun(t, o, "stats").Stdout
	for _, want := range []string{"L1 block rate          : ", "Blocker validity       : no data", "Cost per landed unit   : no data", "Overrides              : no data"} {
		if !strings.Contains(stats, want) {
			t.Errorf("stats lacks %q:\n%s", want, stats)
		}
	}
	var detail importer.BlockerReport
	if err := json.Unmarshal([]byte(clitest.MustRun(t, o, "stats", "--unit", "herb", "--json").Stdout), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Unit != "herb" || detail.Totals.ImportedBlocks != 1 || len(detail.Findings) != 0 {
		t.Fatalf("stats --unit herb: %+v", detail)
	}
	var s importer.Stats
	if err := json.Unmarshal([]byte(clitest.MustRun(t, o, "stats", "--json").Stdout), &s); err != nil {
		t.Fatal(err)
	}
	if s.Metrics.L1BlockRate == nil || s.Metrics.BlockerValidity != nil || s.Metrics.Cost != nil {
		t.Errorf("stats --json: %+v", s.Metrics)
	}
}

// tree lists every path under dir with its size and mtime.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		out[p] = fmt.Sprintf("%s %d", fi.ModTime(), fi.Size())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

var readOnlyRuns = [][]string{
	{"status"}, {"ls"}, {"status", "--json"}, {"who"}, {"who", "rose"}, {"who", "--json"},
	{"log"}, {"log", "--json", "--type", "review"}, {"stats"}, {"stats", "--json"},
}

func TestReadOnlyCommandsWriteNothingAndTakeNoLock(t *testing.T) {
	f := newPyRepo(t, fixedNow)
	o := f.opts("TRAIN_AS=agent:claude-0000aaaa")
	before := tree(t, f.r.StateDir)
	refs := f.r.Git("for-each-ref")
	for _, args := range readOnlyRuns {
		clitest.MustRun(t, o, args...)
	}
	if after := tree(t, f.r.StateDir); len(after) != len(before) {
		t.Fatalf("read-only commands changed the state dir:\nbefore %v\nafter  %v", before, after)
	} else {
		for p, v := range before {
			if after[p] != v {
				t.Fatalf("read-only commands changed %s", p)
			}
		}
	}
	if f.r.Git("for-each-ref") != refs {
		t.Fatal("read-only commands changed refs")
	}

	// A writer holding the ledger lock and the import lock does not block them.
	for _, p := range []string{filepath.Join(f.r.StateDir, "events.lock"), filepath.Join(f.r.StateDir, "projections", "import.lock")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		lf, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer lf.Close()
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, args := range readOnlyRuns {
			if res := clitest.Run(t, o, args...); res.Code != 0 {
				t.Errorf("%v under a held lock: exit %d %s", args, res.Code, res.Stderr)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("a read-only command waited for a lock")
	}
}

// TestStatusMatchesPython runs a reference status reader (writes
// disabled, see testdata/status_harness.py) and `status` against the same
// synthetic state and compares their output byte for byte. It needs the
// reference implementation selected by TRAIN_PARITY_PYTHON. Both read the
// real clock here, so the RUN case (a review started 5 minutes ago by a
// live process) is the same for both; with a fixed clock only the golden
// files above pin it.
func TestStatusMatchesPython(t *testing.T) {
	script := os.Getenv("TRAIN_PARITY_PYTHON")
	if script == "" {
		t.Skip("TRAIN_PARITY_PYTHON is not set")
	}
	f := newPyRepo(t, time.Now())
	f.now = time.Time{} // real clock for both
	harness, err := filepath.Abs(filepath.Join("testdata", "status_harness.py"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		env  []string
		args []string
	}{
		{"plain", nil, nil},
		{"session", []string{"TRAIN_NAME=0.2.3", "TRAIN_AS=agent:claude-0000aaaa"}, nil},
		{"json", nil, []string{"--json"}},
	} {
		cmd := exec.Command("python3", append([]string{"-I", harness, script, f.r.Root, f.r.StateDir}, tc.args...)...)
		cmd.Env = f.r.Env(tc.env...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		py, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: python: %v\n%s", tc.name, err, stderr.String())
		}
		res := clitest.MustRun(t, f.opts(tc.env...), append([]string{"status"}, tc.args...)...)
		if res.Stdout != string(py) {
			t.Errorf("%s: status differs from reference:\n--- go\n%s\n--- python\n%s", tc.name, res.Stdout, py)
		}
	}
}

// TestStatusMatchesPythonOnACopy is the manual acceptance run on real
// state: TRAIN_PARITY_REPO is a repository and TRAIN_PARITY_STATE a copy
// of its train directory (state.json, reviews/). Both versions only read
// them; the test checks the copy is left as it was. Recorded outputs of an
// earlier copy cannot serve as the
// reference: branch tips, worktrees and the clock behind them have moved
// on. The reference is the legacy reader run by the same harness against
// the same copy, the same repository and the same moment.
func TestStatusMatchesPythonOnACopy(t *testing.T) {
	script, repo, copyDir := os.Getenv("TRAIN_PARITY_PYTHON"), os.Getenv("TRAIN_PARITY_REPO"), os.Getenv("TRAIN_PARITY_STATE")
	if script == "" || repo == "" || copyDir == "" {
		t.Skip("TRAIN_PARITY_PYTHON, TRAIN_PARITY_REPO and TRAIN_PARITY_STATE are not all set")
	}
	harness, err := filepath.Abs(filepath.Join("testdata", "status_harness.py"))
	if err != nil {
		t.Fatal(err)
	}
	before := tree(t, copyDir)
	var base []string
	for _, kv := range os.Environ() {
		switch k, _, _ := strings.Cut(kv, "="); k {
		case "TRAIN_NAME", "TRAIN_AS", "GTRAIN_NOTIFY_AS", "TRAIN_STATE_DIR":
		default:
			base = append(base, kv)
		}
	}
	for _, tc := range []struct {
		name string
		env  []string
		args []string
	}{
		{"plain", nil, nil},
		{"session", []string{"TRAIN_NAME=" + os.Getenv("TRAIN_PARITY_SESSION")}, nil},
		{"json", nil, []string{"--json"}},
	} {
		if tc.name == "session" && os.Getenv("TRAIN_PARITY_SESSION") == "" {
			continue
		}
		env := append(append([]string{}, base...), tc.env...)
		cmd := exec.Command("python3", append([]string{"-I", harness, script, repo, copyDir}, tc.args...)...)
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		py, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: python: %v\n%s", tc.name, err, stderr.String())
		}
		o := cli.Options{Prog: "train", Env: append(env, "TRAIN_STATE_DIR="+copyDir), Dir: repo}
		res := clitest.MustRun(t, o, append([]string{"status"}, tc.args...)...)
		if res.Stdout != string(py) {
			t.Errorf("%s: status differs from reference (%d vs %d bytes)", tc.name, len(res.Stdout), len(py))
		}
	}
	after := tree(t, copyDir)
	if len(after) != len(before) {
		t.Fatalf("the copy changed: %d → %d paths", len(before), len(after))
	}
	for p, v := range before {
		if after[p] != v {
			t.Fatalf("the copy changed: %s", p)
		}
	}
}
