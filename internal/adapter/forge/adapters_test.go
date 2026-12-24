package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// script writes an executable shell script named name into dir.
func script(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// pathEnv is an environment whose PATH is only dir (no real tea/gh/forge-helper).
func pathEnv(dir string) []string { return []string{"PATH=" + dir, "HOME=" + dir} }

func defaultForge() policy.Forge {
	p := policy.Default()
	return p.Forge
}

func TestRoute(t *testing.T) {
	helperJSON := t.TempDir()
	script(t, helperJSON, "forge-helper", `[ "$4" = "--json" ] && echo '{"repositories":[{"full_name":"acme/governed"}]}'`)
	helperText := t.TempDir()
	script(t, helperText, "forge-helper", `if [ "$4" = "--json" ]; then echo '[]'; else printf 'acme/listed  enabled\nNAME STATUS\n'; fi`)
	none := t.TempDir()
	forced := defaultForge()
	forced.Kind, forced.Login, forced.Host = "forgejo", "corp", "https://code.example.test"

	for _, tc := range []struct {
		name, url string
		pol       policy.Forge
		env       []string
		kind      Kind
		slug      string
		host      string
	}{
		{"forgejo by name", "ssh://git@forgejo.example.test/demo/sample.git", defaultForge(), pathEnv(none), Forgejo, "demo/sample", ""},
		{"github", "https://github.com/acme/app.git", defaultForge(), pathEnv(none), GitHub, "acme/app", "https://github.com"},
		{"github scp form", "git@github.com:acme/app.git", defaultForge(), pathEnv(none), GitHub, "acme/app", ""},
		{"managed from json", "git@github.com:acme/governed.git", defaultForge(), pathEnv(helperJSON), Managed, "acme/governed", ""},
		{"github not enrolled", "git@github.com:acme/other.git", defaultForge(), pathEnv(helperJSON), GitHub, "acme/other", ""},
		{"managed from text", "https://github.com/acme/listed", defaultForge(), pathEnv(helperText), Managed, "acme/listed", "https://github.com"},
		{"policy kind wins", "ssh://git@ssh.code.example.test/demo/herbarium.git", forced, pathEnv(none), Forgejo, "demo/herbarium", "https://code.example.test"},
		{"unknown host", "ssh://git@ssh.code.example.test/demo/herbarium.git", defaultForge(), pathEnv(none), Unknown, "demo/herbarium", ""},
		{"local path", "/tmp/x/origin.git", defaultForge(), pathEnv(none), Unknown, "x/origin", ""},
		{"credentials dropped", "https://user:tok@forgejo.example.test/demo/sample.git", defaultForge(), pathEnv(none), Forgejo, "demo/sample", "https://forgejo.example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Route("origin", tc.url, tc.pol, tc.env)
			if err != nil {
				t.Fatal(err)
			}
			if r.Kind != tc.kind || r.Slug != tc.slug || r.Host != tc.host || r.Remote != "origin" {
				t.Fatalf("got %+v, want kind %s slug %s host %q", r, tc.kind, tc.slug, tc.host)
			}
		})
	}
	if _, err := Route("origin", "nowhere", forced, pathEnv(none)); err == nil || !strings.Contains(err.Error(), "names no owner/repository") {
		t.Fatalf("forced kind without slug: %v", err)
	}
}

func TestExecRunMissingCLITimeoutAndFailure(t *testing.T) {
	dir := t.TempDir()
	repo := Repo{Kind: Forgejo, Slug: "demo/sample", Remote: "origin"}
	pol := defaultForge()
	pol.Timeout = policy.Duration(300 * time.Millisecond)

	f, err := New(repo, pol, dir, pathEnv(dir))
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.ListOpen(context.Background())
	if err == nil || err.Error() != "tea pr list failed: the tea CLI is not installed (not found on PATH)" {
		t.Fatalf("missing CLI: %v", err)
	}
	var ce *CmdError
	if !errors.As(err, &ce) {
		t.Fatalf("not a CmdError: %T", err)
	}

	script(t, dir, "tea", "exec /bin/sleep 5")
	start := time.Now()
	_, err = f.ListOpen(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tea pr list timed out after 300ms") || time.Since(start) > 4*time.Second {
		t.Fatalf("timeout: %v after %s", err, time.Since(start))
	}

	script(t, dir, "tea", "echo 'login expired' >&2; exit 3")
	pol.Timeout = policy.Duration(20 * time.Second) // a fresh script may be scanned before its first run
	if f, err = New(repo, pol, dir, pathEnv(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err = f.ListOpen(context.Background()); err == nil || err.Error() != "tea pr list failed: login expired" {
		t.Fatalf("failure: %v", err)
	}
	if _, err := f.Snapshot(context.Background(), 7); err == nil || err.Error() != "tea api pulls/7 failed: login expired" {
		t.Fatalf("snapshot failure: %v", err)
	}
}

// fakeRun answers calls by the longest matching argv prefix and records
// every call.
type fakeRun struct {
	out   map[string]string
	err   map[string]error
	calls []call
}

func (f *fakeRun) run(ctx context.Context, c call) (string, error) {
	f.calls = append(f.calls, c)
	line := strings.Join(c.argv, " ")
	best, bestLen := "", -1
	for k := range f.out {
		if strings.HasPrefix(line, k) && len(k) > bestLen {
			best, bestLen = k, len(k)
		}
	}
	for k, e := range f.err { // an error wins over an output of the same prefix
		if strings.HasPrefix(line, k) && len(k) >= bestLen {
			return "", e
		}
	}
	return f.out[best], nil
}

func (f *fakeRun) argv() []string {
	var out []string
	for _, c := range f.calls {
		out = append(out, strings.Join(c.argv, " "))
	}
	return out
}

func newFake(t *testing.T, kind Kind, pol policy.Forge, fr *fakeRun) Forge {
	t.Helper()
	f, err := New(Repo{Kind: kind, Slug: "demo/sample", Remote: "origin", Login: pol.Login, Host: pol.Host}, pol, "/main", nil)
	if err != nil {
		t.Fatal(err)
	}
	switch x := f.(type) {
	case *forgejo:
		x.run = fr.run
	case *github:
		x.run = fr.run
	case *managed:
		x.run = fr.run
	case *unknown:
		x.run = fr.run
	}
	return f
}

func TestForgejo(t *testing.T) {
	ctx := context.Background()
	pol := defaultForge()
	pol.Login = "corp"
	fr := &fakeRun{out: map[string]string{
		"tea pr list --login corp --repo demo/sample --state open --page 1 ": "12 fix(api): retry train/0.7.4 main\n13 chore: bump deps renovate/go main\n14 docs spaced title here feature/x main\n",
		"tea pr create": "Created \x1b]8;;https://forgejo.test/demo/sample/pulls/17\x07https://forgejo.test/demo/sample/pulls/17\x1b]8;;\x07\n",
	}}
	f := newFake(t, Forgejo, pol, fr)
	prs, err := f.ListOpen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []PR{{Number: 12, Title: "fix(api): retry", Head: "train/0.7.4", Base: "main"}, {Number: 14, Title: "docs spaced title here", Head: "feature/x", Base: "main"}}
	if !reflect.DeepEqual(prs, want) {
		t.Fatalf("list: %+v", prs)
	}
	if got := fr.argv()[0]; got != "tea pr list --login corp --repo demo/sample --state open --page 1 --limit 50 --output simple --fields index,title,head,base" || len(fr.calls) != 2 {
		t.Fatalf("argv: %v", fr.argv())
	}

	pr, err := f.Create(ctx, CreateRequest{Head: "train/0.7.5", Base: "main", Title: "t", BodyFile: "/b.md", Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 17 || pr.URL != "https://forgejo.test/demo/sample/pulls/17" || !pr.Draft {
		t.Fatalf("create parsed %+v (escape leaked into the URL?)", pr)
	}
	if c := fr.calls[len(fr.calls)-1]; strings.Join(c.argv, " ") != "tea pr create --login corp --repo demo/sample --head train/0.7.5 --base main --title t --description-file /b.md --draft" || c.timeout != pol.MutateTimeout.D() {
		t.Fatalf("create call %+v", c)
	}

	// No URL printed: the PR is found by its head.
	fr.out["tea pr create"] = "done\n"
	if pr, err := f.Create(ctx, CreateRequest{Head: "feature/x", Base: "main", Title: "t", BodyFile: "/b.md"}); err != nil || pr.Number != 14 {
		t.Fatalf("fallback: %+v %v", pr, err)
	}

	// Body updates and ready report failures; a failed GET never blanks the title.
	fr.err = map[string]error{"tea api --login corp -X PATCH": &CmdError{"tea api", "403 forbidden"}}
	body := filepath.Join(t.TempDir(), "b.md")
	os.WriteFile(body, []byte("hello \"body\"\n"), 0o644)
	if err := f.UpdateBody(ctx, 9, body); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("update failure swallowed: %v", err)
	}
	fr.err = map[string]error{"tea api --login corp /repos/demo/sample/pulls/9": &CmdError{"tea api /repos/demo/sample/pulls/9", "timeout"}}
	n := len(fr.calls)
	if err := f.Ready(ctx, 9); err == nil {
		t.Fatal("ready went on after a failed GET")
	}
	for _, c := range fr.calls[n:] {
		if strings.Contains(strings.Join(c.argv, " "), "PATCH") {
			t.Fatal("ready patched the title after a failed GET")
		}
	}
	fr.err = nil
	fr.out["tea api --login corp /repos/demo/sample/pulls/9"] = `{"title": "[WIP] feat: x"}`
	if err := f.Ready(ctx, 9); err != nil {
		t.Fatal(err)
	}
	if got := fr.argv()[len(fr.calls)-1]; got != `tea api --login corp -X PATCH /repos/demo/sample/pulls/9 -d {"title":"feat: x"}` {
		t.Fatalf("ready patch: %s", got)
	}

	if err := f.Merge(ctx, MergeRequest{Number: 9, Style: "squash"}); err == nil {
		t.Fatal("squash accepted")
	}
	if err := f.Merge(ctx, MergeRequest{Number: 9, Style: "rebase"}); err != nil {
		t.Fatal(err)
	}
	if got := fr.argv()[len(fr.calls)-1]; got != "tea pr merge --login corp --repo demo/sample --style rebase 9" {
		t.Fatalf("merge: %s", got)
	}
}

// TestForgejoListsEveryPage: the WIP gate counts every open PR, not the
// first page of 50.
func TestForgejoListsEveryPage(t *testing.T) {
	var page1, page2 strings.Builder
	for n := 1; n <= 50; n++ {
		fmt.Fprintf(&page1, "%d feat: pr %d feature/p%d main\n", n, n, n)
	}
	page2.WriteString("51 feat: last feature/p51 main\n52 chore: bot renovate/x main\n")
	pol := defaultForge()
	fr := &fakeRun{out: map[string]string{ // page 3 and later are empty
		"tea pr list --repo demo/sample --state open --page 1 ": page1.String(),
		"tea pr list --repo demo/sample --state open --page 2 ": page2.String(),
	}}
	prs, err := newFake(t, Forgejo, pol, fr).ListOpen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 51 || prs[50].Number != 51 || len(fr.calls) != 3 {
		t.Fatalf("got %d PRs in %d calls: %v", len(prs), len(fr.calls), fr.argv())
	}
	// A server capping pages at 2 rows: a short page is not the last.
	fr = &fakeRun{out: map[string]string{
		"tea pr list --repo demo/sample --state open --page 1 ": "1 a feature/a main\n2 b feature/b main\n",
		"tea pr list --repo demo/sample --state open --page 2 ": "3 c feature/c main\n",
	}}
	if prs, err = newFake(t, Forgejo, pol, fr).ListOpen(context.Background()); err != nil || len(prs) != 3 || len(fr.calls) != 3 {
		t.Fatalf("capped pages: %d PRs in %d calls, %v", len(prs), len(fr.calls), err)
	}
	// A tea that ignores --page repeats page 1: the count fails closed.
	fr = &fakeRun{out: map[string]string{"tea pr list": page1.String()}}
	if prs, err = newFake(t, Forgejo, pol, fr).ListOpen(context.Background()); err == nil || !strings.Contains(err.Error(), "page 2 repeats earlier PRs") || prs != nil {
		t.Fatalf("repeated page: %d PRs, %v", len(prs), err)
	}
}

func TestForgejoSnapshot(t *testing.T) {
	head := strings.Repeat("a", 40)
	fr := &fakeRun{out: map[string]string{
		"tea api /repos/demo/sample/pulls/5": fmt.Sprintf(`{"html_url":"https://forgejo.test/demo/sample/pulls/5","state":"open","merged":false,"title":"WIP: feat",
			"mergeable":false,"head":{"sha":%q,"ref":"train/1"},"base":{"ref":"main"}}`, head),
		"tea api /repos/demo/sample/commits/" + head + "/status": `{"statuses":[
			{"context":"ci/test","status":"failure","target_url":"/demo/sample/actions/runs/1","updated_at":"2026-01-01T00:00:01Z"},
			{"context":"ci/test","status":"success","target_url":"/old","updated_at":"2026-01-01T00:00:00Z"},
			{"context":"ci/lint","status":"pending","updated_at":"2026-01-01T00:00:00Z"},
			{"context":"ci/image","status":"skipped","updated_at":"2026-01-01T00:00:00Z"}]}`,
		"tea api /repos/demo/sample/pulls/5/reviews": fmt.Sprintf(`[{"user":{"login":"alice"},"state":"REQUEST_CHANGES","body":"no","commit_id":%q},
			{"user":{"login":"ci-bot","type":"Bot"},"state":"APPROVED"}]`, head),
		"tea api /repos/demo/sample/pulls/5/comments": `[{"user":{"login":"alice"},"path":"a.go","line":0,"original_line":3,"body":"x\ny"},{"resolved":true,"path":"b.go"}]`,
	}}
	snap, err := newFake(t, Forgejo, defaultForge(), fr).Snapshot(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	want := Snapshot{Host: Forgejo, Repo: "demo/sample", Number: 5, URL: "https://forgejo.test/demo/sample/pulls/5", State: "OPEN", Draft: true,
		Mergeable: "", HeadSHA: head, HeadRef: "train/1", BaseRef: "main", // a draft's mergeable=false says nothing
		Checks: []Check{
			{Name: "ci/test", Bucket: BucketFail, State: "failure", URL: "https://forgejo.test/demo/sample/actions/runs/1", UpdatedAt: "2026-01-01T00:00:01Z"},
			{Name: "ci/lint", Bucket: BucketPending, State: "pending", UpdatedAt: "2026-01-01T00:00:00Z"},
			{Name: "ci/image", Bucket: BucketPass, State: "skipped", UpdatedAt: "2026-01-01T00:00:00Z"},
		},
		Reviews: []Review{
			{Author: "alice", State: "CHANGES_REQUESTED", Body: "no", Commit: head},
			{Author: "ci-bot", State: "APPROVED", Bot: true},
		},
		Comments: []Comment{{Author: "alice", Path: "a.go", Line: 3, Body: "x y"}},
	}
	if !reflect.DeepEqual(snap, want) {
		t.Fatalf("snapshot\n got %+v\nwant %+v", snap, want)
	}
	// Ready for review, mergeable=false is a conflict again.
	fr.out["tea api /repos/demo/sample/pulls/5"] = fmt.Sprintf(`{"state":"open","title":"feat","mergeable":false,"head":{"sha":%q}}`, head)
	if snap, err := newFake(t, Forgejo, defaultForge(), fr).Snapshot(context.Background(), 5); err != nil || snap.Draft || snap.Mergeable != "false" {
		t.Fatalf("ready PR: %v %+v", err, snap)
	}
	fr.err = map[string]error{"tea api /repos/demo/sample/pulls/5/reviews": &CmdError{"tea api", "502"}}
	if _, err := newFake(t, Forgejo, defaultForge(), fr).Snapshot(context.Background(), 5); err == nil || err.Error() != "tea api pulls/5/reviews failed: 502" {
		t.Fatalf("unreadable reviews must not give a snapshot: %v", err)
	}
}

func TestGitHub(t *testing.T) {
	ctx := context.Background()
	pol := defaultForge()
	pol.AlwaysDraft = true
	head := strings.Repeat("b", 40)
	fr := &fakeRun{out: map[string]string{
		"gh api graphql": `{"data":{"repository":{"pullRequests":{"totalCount":2,"pageInfo":{"hasNextPage":false},"nodes":[{"number":3,"title":"x","isCrossRepository":false,"headRefName":"train/2","baseRefName":"main","url":"https://github.com/demo/sample/pull/3","isDraft":true},{"number":4,"isCrossRepository":false,"headRefName":"dependabot/x","baseRefName":"main"}]}}}}`,
		"gh pr create":   "Warning: 1 uncommitted change\nhttps://github.com/demo/sample/pull/41\n",
		"gh pr view": fmt.Sprintf(`{"number":41,"url":"https://github.com/demo/sample/pull/41","state":"OPEN","isDraft":false,"mergeable":"MERGEABLE",
			"reviewDecision":"APPROVED","headRefName":"train/2","headRefOid":%q,"baseRefName":"main",
			"statusCheckRollup":[{"name":"build","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://ci/1"},{"context":"lint","state":"PENDING"},{"name":"e2e","conclusion":"TIMED_OUT"}],
			"reviews":[{"author":{"login":"bob"},"state":"APPROVED","commit":{"oid":%q}},{"author":{"login":"renovate[bot]"},"state":"APPROVED"}]}`, head, head),
		"gh api": `[{"user":{"login":"bob"},"path":"x.go","line":4,"body":"nit"}]`,
	}}
	f := newFake(t, GitHub, pol, fr)
	prs, err := f.ListOpen(ctx)
	if err != nil || len(prs) != 1 || prs[0] != (PR{Number: 3, Title: "x", Head: "train/2", Base: "main", URL: "https://github.com/demo/sample/pull/3", Draft: true}) {
		t.Fatalf("list %+v %v", prs, err)
	}
	pr, err := f.Create(ctx, CreateRequest{Head: "train/2", Base: "main", Title: "t", BodyFile: "/b"})
	if err != nil || pr.Number != 41 || pr.URL != "https://github.com/demo/sample/pull/41" || !pr.Draft {
		t.Fatalf("create %+v %v", pr, err)
	}
	if got := fr.argv()[1]; got != "gh pr create --repo demo/sample --head train/2 --base main --title t --body-file /b --draft" {
		t.Fatalf("create argv %s (policy always_draft)", got)
	}
	if err := f.Merge(ctx, MergeRequest{Number: 41, Style: "merge"}); err != nil {
		t.Fatal(err)
	}
	if got := fr.argv()[2]; got != "gh pr merge 41 --repo demo/sample --merge --delete-branch" {
		t.Fatalf("merge argv %s", got)
	}
	snap, err := f.Snapshot(ctx, 41)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Checks) != 3 || snap.Checks[0].Bucket != BucketPass || snap.Checks[1] != (Check{Name: "lint", Bucket: BucketPending, State: "PENDING"}) || snap.Checks[2].Bucket != BucketFail {
		t.Fatalf("checks %+v", snap.Checks)
	}
	if snap.Reviews[0] != (Review{Author: "bob", State: "APPROVED", Commit: head}) || !snap.Reviews[1].Bot {
		t.Fatalf("reviews %+v", snap.Reviews)
	}
	if snap.HeadSHA != head || snap.Mergeable != "MERGEABLE" || snap.ReviewDecision != "APPROVED" || len(snap.Comments) != 1 {
		t.Fatalf("snapshot %+v", snap)
	}
}

func TestManaged(t *testing.T) {
	ctx := context.Background()
	fr := &fakeRun{out: map[string]string{
		"gh api graphql --paginate": `{"data":{"repository":{"pullRequests":{"totalCount":1,"pageInfo":{"hasNextPage":false},"nodes":[{"number":8,"isCrossRepository":false,"headRefName":"train/3","baseRefName":"main"}]}}}}`,
		"forge-helper gh pr create": "creating...\nhttps://github.com/demo/sample/pull/77\n",
		"forge-helper gh pr view": `{"pull_request":{"html_url":"https://github.com/demo/sample/pull/77","state":"open","draft":true,"head":{"sha":"c0ffee","ref":"train/3"},"base":{"ref":"main"},
			"reviewDecision":"CHANGES_REQUESTED","reviews":[{"user":{"login":"alice"},"state":"APPROVED","commit_id":"c0ffee"},{"author":{"login":"example-review[bot]"},"state":"CHANGES_REQUESTED","commit":{"oid":"c0ffee"}}]}}`,
		"forge-helper gh pr checks": `{"checks":[{"name":"ci","bucket":"PASS"},{"name":"e2e","conclusion":"FAIL"}]}`,
	}}
	f := newFake(t, Managed, defaultForge(), fr)
	if prs, err := f.ListOpen(ctx); err != nil || len(prs) != 1 || prs[0].Head != "train/3" || prs[0].Number != 8 {
		t.Fatalf("list %+v %v", prs, err)
	}
	if err := f.Push(ctx, PushRequest{Branch: "train/3", Dir: "/wt"}); err != nil || len(fr.calls) != 1 {
		t.Fatalf("push before the PR exists must be a no-op: %v %v", err, fr.argv())
	}
	pr, err := f.Create(ctx, CreateRequest{Head: "train/3", Base: "main", Title: "t", BodyFile: "/b", Draft: true, Dir: "/wt"})
	if err != nil || pr.Number != 77 || pr.URL != "https://github.com/demo/sample/pull/77" {
		t.Fatalf("create %+v %v", pr, err)
	}
	if c := fr.calls[1]; c.dir != "/wt" || strings.Join(c.argv, " ") != "forge-helper gh pr create --base main --title t --body-file /b --draft" {
		t.Fatalf("create call %+v", c)
	}
	if err := f.Push(ctx, PushRequest{Branch: "train/3", Number: 77, Dir: "/wt"}); err != nil {
		t.Fatal(err)
	}
	if c := fr.calls[2]; c.dir != "/wt" || strings.Join(c.argv, " ") != "forge-helper gh pr push 77 --force-with-lease" {
		t.Fatalf("push call %+v", c)
	}
	if !errors.Is(f.Ready(ctx, 77), ErrUnsupported) || !errors.Is(f.Merge(ctx, MergeRequest{Number: 77, Style: "rebase"}), ErrUnsupported) {
		t.Fatal("managed ready/merge must be unsupported")
	}
	snap, err := f.Snapshot(ctx, 77)
	if err != nil || snap.State != "OPEN" || !snap.Draft || snap.HeadSHA != "c0ffee" || snap.HeadRef != "train/3" ||
		len(snap.Checks) != 2 || snap.Checks[0].Bucket != BucketPass || snap.Checks[1].Bucket != BucketFail {
		t.Fatalf("snapshot %+v %v", snap, err)
	}
	wantReviews := []Review{{Author: "alice", State: "APPROVED", Commit: "c0ffee"}, {Author: "example-review[bot]", State: "CHANGES_REQUESTED", Bot: true, Commit: "c0ffee"}}
	if !reflect.DeepEqual(snap.Reviews, wantReviews) || snap.ReviewDecision != "CHANGES_REQUESTED" {
		t.Fatalf("managed reviews %+v decision %q", snap.Reviews, snap.ReviewDecision)
	}
}

func TestGitPushToBareOrigin(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Branch("train/9", "main")
	r.Git("checkout", "-q", "train/9")
	tip := r.Commit(r.Root, map[string]string{"x.txt": "x\n"}, "feat: x")
	r.Git("checkout", "-q", "main")
	f, err := New(Repo{Kind: Forgejo, Slug: "demo/sample", Remote: "origin"}, defaultForge(), r.Root, r.Env())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Push(context.Background(), PushRequest{Branch: "train/9"}); err != nil {
		t.Fatal(err)
	}
	if got := r.GitIn(r.Origin, "rev-parse", "refs/heads/train/9"); got != tip {
		t.Fatalf("origin train/9 = %s, want %s", got, tip)
	}
	if up := r.Git("rev-parse", "--abbrev-ref", "train/9@{upstream}"); up != "origin/train/9" {
		t.Fatalf("upstream %q", up)
	}
}

func TestUnknownForge(t *testing.T) {
	f := newFake(t, Unknown, defaultForge(), &fakeRun{})
	if _, err := f.Snapshot(context.Background(), 1); err == nil || err.Error() != "unsupported remote forge 'unknown' for PR inspection" {
		t.Fatalf("snapshot: %v", err)
	}
	if _, err := f.Create(context.Background(), CreateRequest{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("create: %v", err)
	}
	if prs, err := f.ListOpen(context.Background()); err != nil || prs != nil {
		t.Fatalf("list: %v %v", prs, err)
	}
}

func TestForgejoRerunFailedTargetsLeafJobs(t *testing.T) {
	fr := &fakeRun{out: map[string]string{
		"tea api /repos/demo/sample/actions/runs?head_sha=deadbeef": `{"workflow_runs":[{"id":100,"event":"pull_request","status":"failure"},{"id":90,"event":"pull_request","status":"failure"}]}`,
		"tea api /repos/demo/sample/actions/runs/100/jobs":          `[{"id":11,"name":"orchard-verify","status":"success"},{"id":12,"name":"garden-test (spring)","status":"failure"},{"id":13,"name":"sample-gate","status":"failure"}]`,
		"tea api -X POST /repos/demo/sample/actions/jobs/12/rerun":  "",
	}}
	f := newFake(t, Forgejo, defaultForge(), fr)
	runner, ok := f.(CIRerunner)
	if !ok {
		t.Fatal("forgejo adapter does not implement CIRerunner")
	}
	n, err := runner.RerunFailed(context.Background(), 23, "deadbeef")
	if err != nil || n != 1 {
		t.Fatalf("RerunFailed = (%d, %v), want (1, nil)", n, err)
	}
	if len(fr.calls) != 3 || !strings.Contains(strings.Join(fr.calls[2].argv, " "), "/actions/jobs/12/rerun") {
		t.Fatalf("calls = %+v", fr.calls)
	}
}

func TestForgejoAPIRetriesTransientTransportError(t *testing.T) {
	prevDelay := forgejoRetryDelay
	forgejoRetryDelay = time.Millisecond
	t.Cleanup(func() { forgejoRetryDelay = prevDelay })

	dir := t.TempDir()
	marker := filepath.Join(dir, "attempt1")
	script(t, dir, "tea", fmt.Sprintf(`
if [ ! -f %q ]; then
  : > %q
  echo 'Error: request failed: Get "https://code.example.test/api/v1/repos/demo/sample/pulls/1": net/http: TLS handshake timeout' >&2
  exit 1
fi
echo '{"ok":true}'
`, marker, marker))

	fg, err := New(Repo{Kind: Forgejo, Slug: "demo/sample"}, defaultForge(), dir, pathEnv(dir))
	if err != nil {
		t.Fatal(err)
	}
	f := fg.(*forgejo)
	out, err := f.api(context.Background(), "/repos/demo/sample/pulls/1")
	if err != nil {
		t.Fatalf("expected transient TLS error to retry and succeed, got err=%v", err)
	}
	if strings.TrimSpace(out) != `{"ok":true}` {
		t.Fatalf("unexpected output: %q", out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected first attempt marker to exist: %v", err)
	}
}

func TestForgejoListOpenRetriesTransientTransportError(t *testing.T) {
	prevDelay := forgejoRetryDelay
	forgejoRetryDelay = time.Millisecond
	t.Cleanup(func() { forgejoRetryDelay = prevDelay })

	dir := t.TempDir()
	marker := filepath.Join(dir, "attempt1")
	script(t, dir, "tea", fmt.Sprintf(`
if [ ! -f %q ]; then
  : > %q
  echo 'Error: request failed: Get "https://code.example.test/api/v1/repos/demo/sample/pulls": net/http: TLS handshake timeout' >&2
  exit 1
fi
case "$*" in
  *"--page 1"*) printf '37  test(catalog): add samples  train/demo  main\n' ;;
  *) ;;
esac
`, marker, marker))

	fg, err := New(Repo{Kind: Forgejo, Slug: "demo/sample"}, defaultForge(), dir, pathEnv(dir))
	if err != nil {
		t.Fatal(err)
	}
	prs, err := fg.ListOpen(context.Background())
	if err != nil {
		t.Fatalf("expected ListOpen to retry transient TLS error, got err=%v", err)
	}
	if len(prs) != 1 || prs[0].Number != 37 || prs[0].Head != "train/demo" {
		t.Fatalf("prs = %+v, want PR #37 train/demo", prs)
	}
}

func TestGitHubOpenPagination(t *testing.T) {
	var pages []string
	for start := 0; start < 250; start += 100 {
		var rows []string
		for i := start + 1; i <= min(start+100, 250); i++ {
			rows = append(rows, fmt.Sprintf(`{"number":%d,"isCrossRepository":false,"headRefName":"feature/%d","baseRefName":"main"}`, i, i))
		}
		pages = append(pages, fmt.Sprintf(`{"data":{"repository":{"pullRequests":{"totalCount":250,"pageInfo":{"hasNextPage":%t},"nodes":[%s]}}}}`, start < 200, strings.Join(rows, ",")))
	}
	for i := 1; i <= 3; i++ {
		fr := &fakeRun{out: map[string]string{"gh api graphql": strings.Join(pages[:i], "\n")}}
		prs, err := newFake(t, GitHub, defaultForge(), fr).ListOpen(t.Context())
		if i < 3 && (err == nil || prs != nil) || i == 3 && (err != nil || len(prs) != 250 || !strings.Contains(fr.argv()[0], "--paginate")) {
			t.Fatalf("pages=%d count=%d err=%v", i, len(prs), err)
		}
	}
}

func TestSquashGitHub(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		queue, in, waiting, deny, fail bool
	}{
		{"direct", false, false, false, false, false}, {"head-race", false, false, false, true, true},
		{"enqueue", true, false, false, false, false}, {"waiting", true, true, true, false, false}, {"evicted", true, false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRun{out: map[string]string{
				"gh api graphql":                   fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"id":"id1","headRefOid":"head","baseRefName":"main","baseRefOid":"old","baseRef":{"target":{"oid":"base"}},"state":"OPEN","isDraft":false,"isMergeQueueEnabled":%t,"isInMergeQueue":%t,"mergeQueueEntry":{"id":"entry","state":"AWAITING_CHECKS","position":1,"baseCommit":{"oid":"base"}},"mergeQueue":{"entries":{"totalCount":%d},"configuration":{"mergeMethod":"SQUASH","maximumEntriesToMerge":1}}}}}}`, tc.queue, tc.in, map[bool]int{true: 1}[tc.in]),
				"gh api graphql -f query=mutation": `{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"pullRequest":{"headRefOid":"head","baseRefName":"main","baseRef":{"target":{"oid":"base"}}},"id":"entry","state":"AWAITING_CHECKS","position":1,"baseCommit":{"oid":"base"}}}}}`,
				"gh api -X PUT":                    `{"merged":true}`,
			}}
			if tc.deny {
				fr.err = map[string]error{"gh api -X PUT": errors.New("409 head changed")}
			}
			pol := defaultForge()
			pol.PerPRSquash = true
			f := newFake(t, GitHub, pol, fr).(*github)
			queued, err := f.Squash(t.Context(), 7, "head", "main", "base", tc.waiting)
			if (err != nil) != tc.fail || queued != (tc.queue && !tc.fail) {
				t.Fatalf("queued %v error %v", queued, err)
			}
			if tc.waiting {
				if len(fr.calls) != 1 {
					t.Fatal(fr.argv())
				}
				return
			}
			if len(fr.calls) != 2 {
				t.Fatal(fr.argv())
			}
			args := fr.argv()[1]
			if strings.Contains(args, "--admin") || tc.queue && (!strings.Contains(args, "expectedHeadOid") || !strings.Contains(args, "head=head")) || !tc.queue && (!strings.Contains(args, "sha=head") || !strings.Contains(args, "merge_method=squash")) {
				t.Fatal(args)
			}
		})
	}
}

func TestOpenForkIdentity(t *testing.T) {
	for _, kind := range []Kind{GitHub, Managed} {
		for _, cross := range []string{"true", "false", "null"} {
			fr := &fakeRun{out: map[string]string{"gh api graphql --paginate": fmt.Sprintf(`{"data":{"repository":{"pullRequests":{"totalCount":1,"pageInfo":{"hasNextPage":false},"nodes":[{"number":7,"headRefName":"train/3","baseRefName":"main","isCrossRepository":%s}]}}}}`, cross)}}
			prs, err := newFake(t, kind, defaultForge(), fr).ListOpen(t.Context())
			if (err != nil) != (cross == "null") || (len(prs) == 1) != (cross == "false") || !strings.Contains(fr.argv()[0], "isCrossRepository") {
				t.Errorf("%s cross %s: %v %v", kind, cross, prs, err)
			}
		}
	}
}

func TestSquashQueueSafety(t *testing.T) {
	for _, tc := range []struct {
		name, count, entry   string
		waiting, failDequeue bool
		calls                int
	}{
		{"busy", "1", "", false, false, 1}, {"unknown", "null", "", false, false, 1},
		{"lost-race", "0", `{"id":"e","state":"QUEUED","position":2,"baseCommit":{"oid":"base"}}`, false, false, 3},
		{"wrong-base", "0", `{"id":"e","state":"QUEUED","position":1,"baseCommit":{"oid":"other"}}`, false, false, 3},
		{"missing-base", "0", `{"id":"e","state":"AWAITING_CHECKS","position":1,"baseCommit":null}`, false, false, 3},
		{"dequeue-failed", "0", `{"id":"e","state":"QUEUED","position":2}`, false, true, 3},
		{"waiting-moved", "2", `{"id":"e","state":"QUEUED","position":2,"baseCommit":{"oid":"base"}}`, true, false, 2},
		{"waiting-drift", "1", `{"id":"e","state":"QUEUED","position":1,"baseCommit":{"oid":"other"}}`, true, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.entry = strings.Replace(tc.entry, `"id":"e"`, `"id":"e","pullRequest":{"headRefOid":"head","baseRefName":"main","baseRef":{"target":{"oid":"base"}}}`, 1)
			entry := "null"
			if tc.waiting {
				entry = tc.entry
			}
			fr := &fakeRun{out: map[string]string{
				"gh api graphql":                           fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"id":"p","state":"OPEN","headRefOid":"head","baseRefName":"main","baseRef":{"target":{"oid":"base"}},"isDraft":false,"isInMergeQueue":%t,"isMergeQueueEnabled":true,"mergeQueueEntry":%s,"mergeQueue":{"entries":{"totalCount":%s},"configuration":{"mergeMethod":"SQUASH","maximumEntriesToMerge":1}}}}}}`, tc.waiting, entry, tc.count),
				"gh api graphql -f query=mutation":         `{"data":{"enqueuePullRequest":{"mergeQueueEntry":` + tc.entry + `}}}`,
				"gh api graphql -f query=mutation Dequeue": `{"data":{"dequeuePullRequest":{"mergeQueueEntry":{"id":"e"}}}}`,
			}}
			if tc.failDequeue {
				fr.err = map[string]error{"gh api graphql -f query=mutation Dequeue": errors.New("denied")}
			}
			pol := defaultForge()
			pol.PerPRSquash = true
			queued, err := newFake(t, GitHub, pol, fr).(*github).Squash(t.Context(), 7, "head", "main", "base", tc.waiting)
			if queued || err == nil || len(fr.calls) != tc.calls || tc.calls > 1 && !strings.Contains(fr.argv()[tc.calls-1], "dequeuePullRequest") || tc.failDequeue && !strings.Contains(err.Error(), "dequeue failed") {
				t.Fatalf("%v %v %v", queued, err, fr.argv())
			}
		})
	}
}

func TestQueueEntryStates(t *testing.T) {
	for _, tc := range []struct {
		name, state, base, head, target, tip string
		wait, remove                         bool
	}{
		{"forming", "QUEUED", "", "head", "main", "base", true, false},
		{"queued", "QUEUED", "base", "head", "main", "base", true, false},
		{"checks", "AWAITING_CHECKS", "base", "head", "main", "base", true, false},
		{"ready", "MERGEABLE", "base", "head", "main", "base", true, false},
		{"locked", "LOCKED", "base", "head", "main", "base", true, false},
		{"conflict", "UNMERGEABLE", "base", "head", "main", "base", false, true},
		{"unknown", "FUTURE", "base", "head", "main", "base", false, true},
		{"no-state", "", "base", "head", "main", "base", false, true},
		{"checks-no-base", "AWAITING_CHECKS", "", "head", "main", "base", false, true},
		{"ready-no-base", "MERGEABLE", "", "head", "main", "base", false, true},
		{"locked-no-base", "LOCKED", "", "head", "main", "base", false, true},
		{"moved-tip", "QUEUED", "", "head", "main", "other", false, true},
		{"changed-head", "AWAITING_CHECKS", "other", "new", "main", "base", false, false},
		{"retargeted", "AWAITING_CHECKS", "other", "head", "dev", "base", false, false},
	} {
		for _, poll := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/poll=%t", tc.name, poll), func(t *testing.T) {
				base := "null"
				if tc.base != "" {
					base = fmt.Sprintf(`{"oid":%q}`, tc.base)
				}
				refs := fmt.Sprintf(`"headRefOid":%q,"baseRefName":%q,"baseRef":{"target":{"oid":%q}}`, tc.head, tc.target, tc.tip)
				entry := fmt.Sprintf(`{"id":"e","state":%q,"position":1,"baseCommit":%s,"pullRequest":{%s}}`, tc.state, base, refs)
				current, count := "null", 0
				if poll {
					current, count = entry, 1
				} else {
					refs = `"headRefOid":"head","baseRefName":"main","baseRef":{"target":{"oid":"base"}}`
				}
				fr := &fakeRun{out: map[string]string{
					"gh api graphql":                           fmt.Sprintf(`{"data":{"repository":{"pullRequest":{"id":"p","state":"OPEN",%s,"isDraft":false,"isInMergeQueue":%t,"isMergeQueueEnabled":true,"mergeQueueEntry":%s,"mergeQueue":{"entries":{"totalCount":%d},"configuration":{"mergeMethod":"SQUASH","maximumEntriesToMerge":1}}}}}}`, refs, poll, current, count),
					"gh api graphql -f query=mutation":         `{"data":{"enqueuePullRequest":{"mergeQueueEntry":` + entry + `}}}`,
					"gh api graphql -f query=mutation Dequeue": `{"data":{"dequeuePullRequest":{"mergeQueueEntry":{"id":"e"}}}}`,
				}}
				pol := defaultForge()
				pol.PerPRSquash = true
				queued, err := newFake(t, GitHub, pol, fr).(*github).Squash(t.Context(), 7, "head", "main", "base", poll)
				for _, call := range fr.argv() {
					if !strings.Contains(call, "dequeuePullRequest") && !strings.Contains(call, "position state baseCommit") {
						t.Fatalf("missing queue entry fields: %s", call)
					}
				}
				removed := strings.Contains(strings.Join(fr.argv(), " "), "dequeuePullRequest")
				if queued != tc.wait || (err == nil) != tc.wait || removed != tc.remove {
					t.Fatalf("queued=%v removed=%v err=%v", queued, removed, err)
				}
			})
		}
	}
}
