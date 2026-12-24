package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/testutil"
)

const tryPolicy = `version: 1
checks:
  unit:
    - name: alpha
      run: echo unit-alpha
      paths: [src/]
      reuse: input-files
      inputs: [src/]
    - name: beta
      run: echo beta >> "$HOME/beta-runs"
      paths: [docs/]
      reuse: input-files
      inputs: [docs/]
    - name: disabled
      run: echo unit-disabled
  quick:
    - name: alpha
      run: echo quick-alpha >> "$HOME/alpha-runs"; printf '%s\n' args
      paths: [src/]
      reuse: input-files
      inputs: [src/]
    - name: disabled
      disable: true
`

func TestTryDirtyIteration(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": tryPolicy, "src/a": "old", "docs/b": "old"}, "chore: add policy")
	r.Git("update-ref", "refs/remotes/origin/main", r.RevParse("HEAD"))
	r.WriteFile(r.Root, "src/a", "dirty")
	r.WriteFile(r.Root, "docs/new", "untracked")
	l, err := ledger.Open(r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	before, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(args ...string) result { return run(t, r, r.Root, nil, append([]string{"try"}, args...)...) }
	expect := func(res result, wants ...string) {
		t.Helper()
		mustCode(t, res, 0, "try")
		for _, w := range wants {
			if !strings.Contains(res.stdout, w) {
				t.Fatalf("missing %q: %+v", w, res)
			}
		}
	}
	expect(invoke(), "PASS ", "alpha", "beta", "2 passed, 0 reused, 0 failed")
	expect(invoke(), "0 passed, 2 reused, 0 failed")
	r.WriteFile(r.Root, "src/a", "changed")
	expect(invoke(), "PASS ", "REUSED ", "1 passed, 1 reused, 0 failed")
	count := func(name string) int {
		t.Helper()
		b, e := os.ReadFile(filepath.Join(r.Home, name))
		if e != nil {
			t.Fatal(e)
		}
		return strings.Count(string(b), "\n")
	}
	if count("alpha-runs") != 2 || count("beta-runs") != 1 {
		t.Fatal("reused commands executed")
	}
	expect(invoke("--only", "alph*", "--fresh"), "1 passed, 0 reused, 0 failed")
	draft := &ledger.Receipts{Dir: filepath.Join(r.Root, ".git", "train", "draft-receipts", "v2")}
	passthrough := invoke("--json", "--only", "alpha", "--", "a b", "'quoted'", "--json")
	mustCode(t, passthrough, 0, "passthrough")
	var j tryResult
	if err := json.Unmarshal([]byte(passthrough.stdout), &j); err != nil || len(j.Steps) != 1 || j.Steps[0].Status != "PASS" {
		t.Fatalf("passthrough: %+v (%v)", j, err)
	}
	log, err := os.ReadFile(j.Log)
	if err != nil || !strings.Contains(string(log), "args\na b\n'quoted'\n--json\n") {
		t.Fatalf("argument output: %s (%v)", log, err)
	}
	receipts, err := draft.List(j.Content)
	if err != nil || len(receipts) != 3 {
		t.Fatalf("passthrough wrote a receipt: %d (%v)", len(receipts), err)
	}
	expect(invoke("--only", "alpha"), "0 passed, 1 reused, 0 failed")
	expect(invoke("--level", "unit"), "disabled", "2 passed, 1 reused, 0 failed") // beta is reused from quick (same definition)
	after, err := l.Read()
	if err != nil || len(after) != len(before) {
		t.Fatalf("events changed: %d -> %d (%v)", len(before), len(after), err)
	}
}

func TestTryDraftIsolation(t *testing.T) {
	r, wt := checkRepo(t)
	r.WriteFile(wt, "src/state.txt", "ok dirty\n")
	dirtyBefore := run(t, r, wt, nil, "verdict")
	res := run(t, r, wt, nil, "try", "--level", "unit")
	mustCode(t, res, 0, "try")
	if dirtyAfter := run(t, r, wt, nil, "verdict"); dirtyBefore != dirtyAfter {
		t.Fatalf("dirty try changed verdict: %+v -> %+v", dirtyBefore, dirtyAfter)
	}
	r.Commit(wt, map[string]string{"src/state.txt": "ok dirty\n"}, "feat: update state")
	before := run(t, r, wt, nil, "verdict")
	if !strings.Contains(before.stdout, "no receipt for this content") {
		t.Fatalf("draft leaked into verdict: %+v", before)
	}
	res = run(t, r, wt, nil, "try", "--level", "unit")
	mustCode(t, res, 0, "try clean")
	after := run(t, r, wt, nil, "verdict")
	if before != after {
		t.Fatalf("verdict changed: %+v -> %+v", before, after)
	}
	res = run(t, r, wt, nil, "check", "--no-review")
	mustCode(t, res, 0, "check")
	if !strings.Contains(res.stdout, "[OK] state is ok") || strings.Contains(res.stdout, "[SKIP]") {
		t.Fatalf("gate reused draft: %+v", res)
	}
}

func TestTryJSONFailureAndQuickPolicy(t *testing.T) {
	r := testutil.NewRepo(t)
	r.WriteFile(r.Root, ".train/policy", `version: 1
checks:
  unit:
    - {name: override, run: 'echo unit'}
    - {name: fallback, run: 'true'}
    - {name: removed, run: 'true'}
  quick:
    - {name: override, run: 'echo failure-detail; false'}
    - {name: removed, disable: true}
`)
	res := run(t, r, r.Root, nil, "policy", "check", "--quick", "--json")
	mustCode(t, res, 0, "policy check --quick")
	var p policyJSON
	if err := json.Unmarshal([]byte(res.stdout), &p); err != nil || p.Level != "quick" || len(p.Steps) != 2 || p.Steps[0].Run != "echo failure-detail; false" || p.Steps[1].Name != "fallback" {
		t.Fatalf("plan: %+v (%v)", p, err)
	}
	res = run(t, r, r.Root, nil, "--json", "try")
	mustCode(t, res, 1, "try failure")
	var j tryResult
	if err := json.Unmarshal([]byte(res.stdout), &j); err != nil || j.OK || len(j.Steps) != 2 || j.Steps[0].Status != "FAIL" || j.Steps[1].Status != "PASS" || !strings.Contains(j.Excerpt, "failure-detail") || !strings.Contains(res.stderr, j.Log) {
		t.Fatalf("result: %+v (%v): %+v", j, err, res)
	}
	if _, err := os.Stat(j.Log); err != nil {
		t.Fatal(err)
	}
	for _, level := range []string{"unit", "quick"} {
		_, err := policy.Parse([]byte("version: 1\nchecks:\n  "+level+":\n    - {name: bad, reuse: input-files}\n"), "test", true)
		if err == nil || !strings.Contains(err.Error(), "checks."+level) || !strings.Contains(err.Error(), "needs inputs") {
			t.Fatalf("validation %s: %v", level, err)
		}
	}
}

func TestTryGenericDetection(t *testing.T) {
	r := testutil.NewRepo(t)
	r.WriteFile(r.Root, "Makefile", "test:\n\t@echo generic-check\n")
	res := run(t, r, r.Root, nil, "try", "--json")
	mustCode(t, res, 0, "generic try")
	var j tryResult
	if err := json.Unmarshal([]byte(res.stdout), &j); err != nil || len(j.Steps) != 1 || j.Steps[0].Name != "make test" || j.Steps[0].Status != "PASS" {
		t.Fatalf("generic test: %+v (%v)", j, err)
	}
	mustCode(t, run(t, r, r.Root, nil, "try", "unexpected"), 64, "missing separator")
}

// Drafts are a cache with a lifetime: receipts and logs older than tryKeep go
// at the next daily pruning, the step runs again, and newer ones stay.
func TestTryPrunesOldDrafts(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: only, run: 'true', reuse: input-files, inputs: [src/]}\n", "src/a": "x"}, "chore: add policy")
	mustCode(t, run(t, r, r.Root, nil, "try"), 0, "first try")
	train := filepath.Join(r.Root, ".git", "train")
	stamp := filepath.Join(train, "draft-receipts", ".pruned")
	files := func() (out []string) {
		for _, d := range []string{"draft-receipts", "draft-logs"} {
			_ = filepath.WalkDir(filepath.Join(train, d), func(p string, e os.DirEntry, err error) error {
				if err == nil && !e.IsDir() && p != stamp {
					out = append(out, p)
				}
				return nil
			})
		}
		return out
	}
	first := files()
	if len(first) < 3 { // receipt, its index entry, the log
		t.Fatalf("drafts after one try: %v", first)
	}
	old := time.Now().Add(-tryKeep - time.Hour)
	for _, p := range first {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	res := run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "try the same day"); !strings.Contains(res.stdout, "0 passed, 1 reused") {
		t.Fatalf("pruned again within a day: %+v", res)
	}
	for _, p := range files() {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	res = run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "try after expiry"); !strings.Contains(res.stdout, "1 passed, 0 reused") {
		t.Fatalf("expired draft reused: %+v", res)
	}
	for _, p := range first { // a log of this second may bear an expired log's name: tell them by age
		if fi, err := os.Stat(p); err == nil && fi.ModTime().Before(time.Now().Add(-time.Hour)) {
			t.Fatalf("expired draft kept: %s", p)
		}
	}
	if len(files()) < 3 {
		t.Fatalf("new drafts missing: %v", files())
	}
}

// An unregistered checkout forks from the remote's default branch, whatever
// its name. Without one try refuses: comparing HEAD with itself would hide
// every committed change and skip the steps scoped to them.
func TestTryBase(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: scoped, run: 'false', paths: [src/]}\n"}, "chore: add policy")
	base := r.RevParse("HEAD")
	r.Git("update-ref", "-d", "refs/remotes/origin/main")
	r.Git("update-ref", "refs/remotes/origin/master", base)
	r.Git("switch", "-q", "-c", "feature")
	r.Git("branch", "-D", "main")
	r.Commit(r.Root, map[string]string{"src/a": "changed"}, "feat: change")
	scoped := func(res result, what string) {
		t.Helper()
		if mustCode(t, res, 1, what); !strings.Contains(res.stdout, "FAIL ") || !strings.Contains(res.stdout, "scoped") {
			t.Fatalf("%s: committed change not checked: %+v", what, res)
		}
	}
	scoped(run(t, r, r.Root, nil, "try"), "origin/master")
	r.Git("update-ref", "-d", "refs/remotes/origin/master")
	res := run(t, r, r.Root, nil, "try")
	if res.code == 0 || !strings.Contains(res.stderr, "--base") {
		t.Fatalf("no base, yet: %+v", res)
	}
	scoped(run(t, r, r.Root, nil, "try", "--base", base), "--base")
	res = run(t, r, r.Root, nil, "try", "--base", "HEAD")
	if mustCode(t, res, 0, "--base HEAD"); strings.Contains(res.stdout, "scoped") {
		t.Fatalf("nothing changed since HEAD: %+v", res)
	}
	res = run(t, r, r.Root, nil, "try", "--base", "no-such-rev")
	if res.code == 0 || !strings.Contains(res.stderr, "does not resolve") {
		t.Fatalf("bad --base: %+v", res)
	}
}

// A run whose files changed under it keeps nothing: the later step ran on
// content other than the one its receipt would name.
func TestTryDoesNotCacheMovingContent(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": `version: 1
checks:
  unit:
    - {name: prepare, run: 'echo good > src/a'}
    - {name: verify, run: 'grep -qx good src/a', reuse: input-files, inputs: [src/]}
`, "src/a": "initial\n"}, "chore: add policy")
	r.WriteFile(r.Root, "src/a", "bad\n")
	res := run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "try"); !strings.Contains(res.stdout, "Not cached: files changed while the checks ran") {
		t.Fatalf("moving content not reported: %+v", res)
	}
	r.WriteFile(r.Root, "src/a", "bad\n")
	res = run(t, r, r.Root, nil, "try", "--only", "verify")
	if mustCode(t, res, 1, "verify on the bad content"); !strings.Contains(res.stdout, "FAIL ") {
		t.Fatalf("pass of other content reused: %+v", res)
	}
}

// The steps to reuse are chosen before any step runs. When a step then
// changes what a reused step reads, that step is run for real.
func TestTryRerunsReusedStepsOnMovedContent(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": `version: 1
checks:
  unit:
    - {name: prepare, run: 'echo bad > src/a'}
    - {name: verify, run: 'grep -qx good src/a', reuse: input-files, inputs: [src/]}
`, "src/a": "initial\n"}, "chore: add policy")
	r.WriteFile(r.Root, "src/a", "good\n")
	mustCode(t, run(t, r, r.Root, nil, "try", "--only", "verify"), 0, "verify alone")
	res := run(t, r, r.Root, nil, "try", "--only", "verify")
	if mustCode(t, res, 0, "verify again"); !strings.Contains(res.stdout, "REUSED ") {
		t.Fatalf("pass not kept: %+v", res)
	}
	res = run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 1, "prepare breaks what verify reads"); !strings.Contains(res.stdout, "FAIL 0.0s verify") || strings.Contains(res.stdout, "REUSED") ||
		!strings.Contains(res.stdout, "Not cached: files changed while the checks ran") {
		t.Fatalf("stale pass reported: %+v", res)
	}
}

func TestTryRechecksBetweenMutationAndRestore(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": `version: 1
checks:
  unit:
    - {name: mutate, run: 'echo bad > src/a'}
    - {name: verify, run: 'grep -qx good src/a', reuse: input-files, inputs: [src/]}
    - {name: transient, run: 'grep -qx bad src/a', reuse: input-files, inputs: [src/]}
    - {name: restore, run: 'echo good > src/a'}
    - {name: verify-restored, run: 'grep -qx good src/a', reuse: input-files, inputs: [src/]}
`, "src/a": "good\n"}, "chore: add policy")
	mustCode(t, run(t, r, r.Root, nil, "try", "--only", "verify*"), 0, "prime both checks")
	res := run(t, r, r.Root, nil, "try")
	mustCode(t, res, 1, "verify between mutate and restore")
	if !strings.Contains(res.stdout, "Failed step: verify") || !strings.Contains(res.stdout, "3 passed, 1 reused, 1 failed") {
		t.Fatalf("unexpected result: %+v", res)
	}
	mustCode(t, run(t, r, r.Root, nil, "try", "--only", "transient"), 1, "discard pass from transient content")
}

// The content check at each step's turn does not make lanes take turns: each
// of these two steps passes only while the other one runs.
func TestTryRunsLanesSideBySide(t *testing.T) {
	r := testutil.NewRepo(t)
	d := t.TempDir()
	meet := func(mine, other string) string {
		return "touch " + d + "/" + mine + "; for i in $(seq 100); do [ -e " + d + "/" + other + " ] && exit 0; sleep 0.1; done; exit 1"
	}
	r.Commit(r.Root, map[string]string{".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: a, run: '" + meet("a", "b") + "', lane: a}\n    - {name: b, run: '" + meet("b", "a") + "', lane: b}\n"}, "chore: add policy")
	res := run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "lanes"); !strings.Contains(res.stdout, "2 passed, 0 reused, 0 failed") {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestTryNumericAutocrlf(t *testing.T) {
	for _, value := range []string{"2", "-1", "0"} {
		t.Run(value, func(t *testing.T) {
			r := testutil.NewRepo(t)
			r.Commit(r.Root, map[string]string{".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: verify, run: 'grep -qx good src/a', reuse: input-files, inputs: [src/]}\n", "src/a": "good\n"}, "chore: add policy")
			r.Git("config", "core.autocrlf", value)
			res := run(t, r, r.Root, nil, "try")
			mustCode(t, res, 0, "LF")
			r.WriteFile(r.Root, "src/a", "good\r\n")
			mustCode(t, run(t, r, r.Root, nil, "try"), 1, "CRLF")
			if strings.Contains(res.stdout, "Not cached") != (value != "0") {
				t.Fatalf("unexpected LF cacheability: %+v", res)
			}
		})
	}
}

// git hashes a file after its conversions: two files that differ only in
// line endings git rewrites share a tree. Such a checkout is not cached.
func TestTryDoesNotCacheRewrittenLineEndings(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: verify, run: 'grep -qx good src/a', reuse: input-files, inputs: [src/]}\n",
		".gitattributes": "src/a text eol=lf\n", "src/a": "initial\n"}, "chore: add policy")
	r.WriteFile(r.Root, "src/a", "good\n")
	res := run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "lf"); strings.Contains(res.stdout, "Not cached") {
		t.Fatalf("plain checkout not cached: %+v", res)
	}
	res = run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "lf again"); !strings.Contains(res.stdout, "REUSED ") {
		t.Fatalf("not reused: %+v", res)
	}
	r.WriteFile(r.Root, "src/a", "good\r\n")
	res = run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 1, "crlf"); !strings.Contains(res.stdout, "FAIL ") || !strings.Contains(res.stdout, "Not cached: git rewrites the line endings of src/a") {
		t.Fatalf("crlf file took the lf file's pass: %+v", res)
	}
}

// The same tree under another conversion setup is other files: an lf file
// and its crlf twin under eol=crlf do not share a pass.
func TestTryKeepsConversionSetupsApart(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: verify, run: 'grep -qx good src/a', reuse: input-files, inputs: [src/]}\n",
		".gitattributes": "src/a text eol=lf\n", "src/a": "initial\n"}, "chore: add policy")
	r.WriteFile(r.Root, "src/a", "good\n")
	mustCode(t, run(t, r, r.Root, nil, "try"), 0, "eol=lf")
	r.WriteFile(r.Root, ".gitattributes", "src/a text eol=crlf\n")
	r.WriteFile(r.Root, "src/a", "good\r\n")
	res := run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 1, "eol=crlf"); !strings.Contains(res.stdout, "FAIL ") || strings.Contains(res.stdout, "Not cached") {
		t.Fatalf("crlf checkout took the lf checkout's pass: %+v", res)
	}
	r.WriteFile(r.Root, ".gitattributes", "src/a text eol=lf\n")
	r.WriteFile(r.Root, "src/a", "good\n")
	res = run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "back to eol=lf"); !strings.Contains(res.stdout, "REUSED ") {
		t.Fatalf("own pass lost: %+v", res)
	}
}

// try is no gate evidence on a registered unit either: it starts no L1
// review although auto review is on, writes no event and no receipt the gate
// reads, and board still refuses the unit.
func TestTryIsNoGateEvidence(t *testing.T) {
	r, wt := checkRepo(t)
	l, err := ledger.Open(r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	before, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	var out, errb strings.Builder
	code := Main(Options{Prog: "gtrain", Env: r.Env("TRAIN_AUTO_REVIEW=1"), Dir: wt, Stdout: &out, Stderr: &errb, Sink: &sink.Fake{}}, []string{"try", "--level", "unit"})
	if code != 0 || !strings.Contains(out.String(), "PASS ") {
		t.Fatalf("try: %d %s %s", code, out.String(), errb.String())
	}
	if all := strings.ToLower(out.String() + errb.String()); strings.Contains(all, "review") {
		t.Fatalf("try mentions a review: %s", all)
	}
	after, err := l.Read()
	if err != nil || len(after) != len(before) {
		t.Fatalf("events changed: %d -> %d (%v)", len(before), len(after), err)
	}
	tree := r.GitIn(wt, "rev-parse", "HEAD^{tree}")
	if got, err := l.Receipts().List(strings.TrimSpace(tree)); err != nil || len(got) != 0 {
		t.Fatalf("try left gate receipts: %+v (%v)", got, err)
	}
	res := run(t, r, wt, nil, "board", "u1")
	if res.code == 0 || !strings.Contains(strings.ToLower(res.stdout+res.stderr), "check") {
		t.Fatalf("board took a unit that was only tried: %+v", res)
	}
}

// The plan follows staged changes too, and a path whose staged change the
// worktree reverted: either is a change of the checkout against its base.
func TestTryPlansStagedPaths(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{".train/policy": `version: 1
checks:
  unit:
    - {name: src step, run: 'true', paths: [src/]}
    - {name: docs step, run: 'true', paths: [docs/]}
`, "src/a": "old\n", "docs/b": "old\n"}, "chore: add policy")
	r.Git("update-ref", "refs/remotes/origin/main", r.RevParse("HEAD"))
	planned := func(what string) {
		t.Helper()
		res := run(t, r, r.Root, nil, "try", "--fresh")
		if mustCode(t, res, 0, what); !strings.Contains(res.stdout, "docs step") || strings.Contains(res.stdout, "src step") {
			t.Fatalf("%s: %+v", what, res)
		}
	}
	r.WriteFile(r.Root, "docs/b", "staged\n")
	r.Git("add", "docs/b")
	planned("staged only")
	r.WriteFile(r.Root, "docs/b", "old\n")
	planned("staged, then reverted in the worktree")
}

// git reads core.autocrlf in any case and spelling; so does the check for
// line endings git rewrites.
func TestTrySeesAutocrlfInAnySpelling(t *testing.T) {
	for _, v := range []string{"TRUE", "Yes", "on", "Input"} {
		r := testutil.NewRepo(t)
		r.Commit(r.Root, map[string]string{".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: verify, run: 'true', reuse: input-files, inputs: [src/]}\n", "src/a": "initial\n"}, "chore: add policy")
		r.Git("config", "core.autocrlf", v)
		r.WriteFile(r.Root, "src/a", "one\r\ntwo\n")
		res := run(t, r, r.Root, nil, "try")
		if mustCode(t, res, 0, v); !strings.Contains(res.stdout, "Not cached: git rewrites the line endings of ") {
			t.Fatalf("core.autocrlf=%s not seen: %+v", v, res)
		}
	}
}

// A submodule with uncommitted files changes the checkout though its entry
// in the snapshot does not move: its path is planned for and nothing is kept.
func TestTryPlansDirtySubmodules(t *testing.T) {
	r := testutil.NewRepo(t)
	sub := filepath.Join(r.Home, "sub")
	r.GitIn(r.Home, "init", "-q", sub)
	r.Commit(sub, map[string]string{"f": "clean\n"}, "chore: initial commit")
	r.Git("-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "vendor/sub")
	r.Commit(r.Root, map[string]string{".train/policy": `version: 1
checks:
  unit:
    - {name: sub step, run: 'grep -qx clean vendor/sub/f', paths: [vendor/sub], reuse: input-files, inputs: [vendor/]}
    - {name: other step, run: 'true', paths: [src/]}
`}, "chore: add policy and submodule")
	r.Git("update-ref", "refs/remotes/origin/main", r.RevParse("HEAD"))
	res := run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "clean submodule"); strings.Contains(res.stdout, "sub step") {
		t.Fatalf("nothing changed: %+v", res)
	}
	r.WriteFile(r.Root, "vendor/sub/f", "dirty\n")
	for i := 0; i < 2; i++ {
		res = run(t, r, r.Root, nil, "try")
		if mustCode(t, res, 1, "dirty submodule"); !strings.Contains(res.stdout, "FAIL 0.0s sub step") || strings.Contains(res.stdout, "other step") ||
			!strings.Contains(res.stdout, "Not cached: submodule vendor/sub has uncommitted files") {
			t.Fatalf("dirty submodule not planned for: %+v", res)
		}
	}
	r.WriteFile(r.Root, "vendor/sub/f", "clean\n")
	r.WriteFile(r.Root, "vendor/sub/new", "untracked\n")
	res = run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "untracked file in the submodule"); !strings.Contains(res.stdout, "PASS 0.0s sub step") || !strings.Contains(res.stdout, "Not cached: submodule") {
		t.Fatalf("untracked submodule file not planned for: %+v", res)
	}
	if err := os.Remove(filepath.Join(r.Root, ".gitmodules")); err != nil {
		t.Fatal(err)
	}
	res = run(t, r, r.Root, nil, "try")
	if mustCode(t, res, 0, "deleted .gitmodules"); !strings.Contains(res.stdout, "sub step") || !strings.Contains(res.stdout, "Not cached: submodule") {
		t.Fatalf("untracked submodule file missed without .gitmodules: %+v", res)
	}
}
