package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// forgejo drives Forgejo through `tea`.
type forgejo struct{ base }

// forgejoRetryDelay is the pause before a single retry of a transient read-only
// Forgejo API transport failure; tests may shorten it.
var forgejoRetryDelay = 2 * time.Second

func isTransientTransportErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	for _, tok := range []string{
		"tls handshake timeout",
		"unexpected eof",
		"connection reset by peer",
		"i/o timeout",
	} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

// tea builds `tea <sub…> [--login L] <rest…>`; the login comes from policy
// forge.login.
func (f *forgejo) tea(sub []string, rest ...string) []string {
	argv := append([]string{"tea"}, sub...)
	if f.repo.Login != "" {
		argv = append(argv, "--login", f.repo.Login)
	}
	return append(argv, rest...)
}

func (f *forgejo) getRetry(ctx context.Context, dir, label string, argv ...string) (string, error) {
	out, err := f.get(ctx, dir, label, argv...)
	if err == nil || !isTransientTransportErr(err) || ctx.Err() != nil {
		return out, err
	}
	if forgejoRetryDelay > 0 {
		timer := time.NewTimer(forgejoRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return out, err
		case <-timer.C:
		}
	}
	return f.get(ctx, dir, label, argv...)
}

func (f *forgejo) api(ctx context.Context, path string) (string, error) {
	return f.getRetry(ctx, "", "tea api "+path, f.tea([]string{"api"}, path)...)
}

func (f *forgejo) patch(ctx context.Context, n int, payload map[string]string) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("/repos/%s/pulls/%d", f.repo.Slug, n)
	_, err = f.set(ctx, "", "tea api PATCH "+path, f.tea([]string{"api"}, "-X", "PATCH", path, "-d", string(data))...)
	return err
}

// teaPage is the page size of `tea pr list`.
const teaPage = 50

// ListOpen pages through every open PR. Paging stops
// at an empty page: a server may cap a page below the requested limit, so a
// short page is not the last. A page that brings no new PR (a tea that
// ignores --page) cannot reach the rest, so the count fails closed.
func (f *forgejo) ListOpen(ctx context.Context) ([]PR, error) {
	var prs []PR
	seen := map[int]bool{}
	for page := 1; ; page++ {
		out, err := f.getRetry(ctx, "", "tea pr list", f.tea([]string{"pr", "list"},
			"--repo", f.repo.Slug, "--state", "open", "--page", strconv.Itoa(page), "--limit", strconv.Itoa(teaPage),
			"--output", "simple", "--fields", "index,title,head,base")...)
		if err != nil {
			return nil, err
		}
		rows, fresh := 0, 0
		for _, line := range strings.Split(out, "\n") {
			parts := strings.Fields(line)
			if len(parts) == 0 {
				continue
			}
			if len(parts) < 4 {
				return nil, fmt.Errorf("tea pr list: incomplete row on page %d", page)
			}
			n, err := strconv.Atoi(parts[0])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("tea pr list: invalid number on page %d", page)
			}
			rows++
			if seen[n] {
				continue
			}
			seen[n] = true
			fresh++
			head, base := parts[len(parts)-2], parts[len(parts)-1]
			if automation(head, f.pol.AutomationPrefixes) {
				continue
			}
			prs = append(prs, PR{Number: n, Title: strings.Join(parts[1:len(parts)-2], " "), Head: head, Base: base})
		}
		switch {
		case rows == 0:
			return prs, nil
		case fresh != rows:
			return nil, fmt.Errorf("tea pr list: page %d repeats earlier PRs; cannot count every open PR", page)
		}
	}
}

func (f *forgejo) Push(ctx context.Context, req PushRequest) error { return f.gitPush(ctx, req) }

// Terminal escapes tea may print around links (OSC 8 hyperlinks, colours).
var (
	oscRe    = regexp.MustCompile("\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
	csiRe    = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")
	pullsURL = regexp.MustCompile(`https?://[^\s\x00-\x1f\x7f]+/pulls/(\d+)`)
)

// stripEscapes removes terminal escape sequences, so a URL printed as an
// OSC 8 hyperlink is read once and without the BEL.
func stripEscapes(s string) string {
	return csiRe.ReplaceAllString(oscRe.ReplaceAllString(s, ""), "")
}

func (f *forgejo) Create(ctx context.Context, req CreateRequest) (PR, error) {
	rest := []string{"--repo", f.repo.Slug, "--head", req.Head, "--base", req.Base, "--title", req.Title, "--description-file", req.BodyFile}
	if req.Draft || f.pol.AlwaysDraft {
		rest = append(rest, "--draft")
	}
	out, err := f.set(ctx, "", "tea pr create", f.tea([]string{"pr", "create"}, rest...)...)
	if err != nil {
		return PR{}, err
	}
	pr := PR{Title: req.Title, Head: req.Head, Base: req.Base, Draft: req.Draft || f.pol.AlwaysDraft}
	if m := pullsURL.FindStringSubmatch(stripEscapes(out)); m != nil {
		pr.URL = m[0]
		pr.Number, _ = strconv.Atoi(m[1])
		return pr, nil
	}
	// No URL printed: find the PR tea just opened by its head branch.
	prs, lerr := f.ListOpen(ctx)
	for _, p := range prs {
		if p.Head == req.Head {
			pr.Number = p.Number
			return pr, nil
		}
	}
	if lerr != nil {
		return PR{}, fmt.Errorf("tea pr create printed no PR URL and the PR list failed: %w", lerr)
	}
	return PR{}, fmt.Errorf("tea pr create printed no PR URL: %s", strings.TrimSpace(stripEscapes(out)))
}

func (f *forgejo) UpdateBody(ctx context.Context, number int, bodyFile string) error {
	body, err := os.ReadFile(bodyFile)
	if err != nil {
		return err
	}
	return f.patch(ctx, number, map[string]string{"body": string(body)})
}

var wipPrefix = regexp.MustCompile(`(?i)^(?:wip:|\[wip\])\s*`)

func (f *forgejo) Ready(ctx context.Context, number int) error {
	out, err := f.api(ctx, fmt.Sprintf("/repos/%s/pulls/%d", f.repo.Slug, number))
	if err != nil {
		return err // Preserve the title if lookup fails.
	}
	var pr struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(out), &pr); err != nil {
		return fmt.Errorf("tea api pulls/%d: %w", number, err)
	}
	return f.patch(ctx, number, map[string]string{"title": wipPrefix.ReplaceAllString(pr.Title, "")})
}

func (f *forgejo) Merge(ctx context.Context, req MergeRequest) error {
	if err := checkStyle(req.Style); err != nil {
		return err
	}
	_, err := f.set(ctx, "", "tea pr merge", f.tea([]string{"pr", "merge"}, "--repo", f.repo.Slug, "--style", req.Style, strconv.Itoa(req.Number))...)
	return err
}

// reviewState maps Forgejo review states onto the GitHub names the gates
// use (Forgejo says REQUEST_CHANGES and COMMENT).
func reviewState(s string) string {
	switch s = strings.ToUpper(s); s {
	case "REQUEST_CHANGES":
		return "CHANGES_REQUESTED"
	case "COMMENT":
		return "COMMENTED"
	}
	return s
}

func (f *forgejo) Snapshot(ctx context.Context, number int) (Snapshot, error) {
	snap := Snapshot{Host: Forgejo, Repo: f.repo.Slug, Number: number, State: "UNKNOWN", Checks: []Check{}, Reviews: []Review{}, Comments: []Comment{}}
	out, err := f.api(ctx, fmt.Sprintf("/repos/%s/pulls/%d", f.repo.Slug, number))
	if err != nil {
		return snap, fmt.Errorf("tea api pulls/%d failed: %s", number, cmdMsg(err))
	}
	var pr map[string]any
	if err := json.Unmarshal([]byte(out), &pr); err != nil {
		return snap, fmt.Errorf("tea api pulls/%d: %w", number, err)
	}
	snap.URL = str(pr["html_url"])
	if truthy(pr["merged"]) {
		snap.State = "MERGED"
	} else if st := str(pr["state"]); st != "" {
		snap.State = strings.ToUpper(st)
	} else {
		snap.State = "OPEN"
	}
	title := strings.ToLower(str(pr["title"]))
	snap.Draft = truthy(pr["draft"]) || strings.HasPrefix(title, "wip:") || strings.HasPrefix(title, "[wip]")
	snap.Mergeable = mergeable(pr["mergeable"])
	if snap.Draft && snap.Mergeable == "false" {
		// Forgejo reports every draft (WIP) PR unmergeable, conflicts or
		// not; it says nothing about the base until the PR is ready.
		snap.Mergeable = ""
	}
	snap.HeadSHA = str(obj(pr["head"])["sha"])
	snap.MergeCommit = str(pr["merge_commit_sha"])
	snap.HeadRef = str(obj(pr["head"])["ref"])
	snap.BaseRef = str(obj(pr["base"])["ref"])

	if snap.HeadSHA != "" {
		if out, err := f.api(ctx, fmt.Sprintf("/repos/%s/commits/%s/status", f.repo.Slug, snap.HeadSHA)); err == nil && strings.TrimSpace(out) != "" {
			snap.Checks = f.statuses(out, snap.URL)
		}
	}
	// Without the reviews, requested changes would go unseen: no snapshot.
	out, err = f.api(ctx, fmt.Sprintf("/repos/%s/pulls/%d/reviews", f.repo.Slug, number))
	if err != nil {
		return snap, fmt.Errorf("tea api pulls/%d/reviews failed: %s", number, cmdMsg(err))
	}
	{
		for _, r := range jsonItems([]byte(out)) {
			user := obj(r["user"])
			author := str(user["login"])
			if author == "" {
				author = "reviewer"
			}
			snap.Reviews = append(snap.Reviews, Review{Author: author, State: reviewState(str(r["state"])),
				Body: clip(strings.TrimSpace(str(r["body"])), 240), Bot: isBot(user), Commit: str(r["commit_id"])})
		}
	}
	if out, err := f.api(ctx, fmt.Sprintf("/repos/%s/pulls/%d/comments", f.repo.Slug, number)); err == nil {
		for _, c := range jsonItems([]byte(out)) {
			if truthy(c["resolved"]) {
				continue
			}
			author := str(obj(c["user"])["login"])
			if author == "" {
				author = "reviewer"
			}
			line := num(c["line"])
			if line == 0 {
				line = num(c["original_line"])
			}
			body := strings.ReplaceAll(strings.TrimSpace(str(c["body"])), "\n", " ")
			snap.Comments = append(snap.Comments, Comment{Author: author, Path: str(c["path"]), Line: line, Body: clip(body, 200)})
		}
	}
	return snap, nil
}

// statuses keeps the newest status per context; a relative target URL is
// made absolute with the PR's web origin (or policy forge.host).
func (f *forgejo) statuses(out, prURL string) []Check {
	var data struct {
		Statuses []map[string]any `json:"statuses"`
	}
	checks := []Check{}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		return checks
	}
	origin := webOrigin(prURL)
	if origin == "" {
		origin = strings.TrimRight(f.repo.Host, "/")
	}
	list := data.Statuses
	sort.SliceStable(list, func(i, j int) bool { return str(list[i]["updated_at"]) > str(list[j]["updated_at"]) })
	seen := map[string]bool{}
	for _, s := range list {
		name := str(s["context"])
		if name == "" {
			name = "status"
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		raw := strings.ToLower(firstOf(s, "status", "state"))
		bucket := BucketPending
		switch raw {
		case "success", "skipped":
			// A job its workflow skips (an `if:` false on this event)
			// will not run: like GitHub's SKIPPED, it does not hold CI.
			bucket = BucketPass
		case "failure", "error":
			bucket = BucketFail
		}
		url := str(s["target_url"])
		if strings.HasPrefix(url, "/") {
			url = origin + url
		}
		checks = append(checks, Check{Name: name, Bucket: bucket, State: raw, URL: url, Description: str(s["description"]), UpdatedAt: str(s["updated_at"])})
	}
	return checks
}

// cmdMsg is the message of a CmdError without its label.
func cmdMsg(err error) string {
	if ce, ok := err.(*CmdError); ok {
		return ce.Msg
	}
	return err.Error()
}

// isForgejoGateJob reports whether a job name looks like an aggregate gate
// job that depends on leaf jobs and will automatically rerun with them.
func isForgejoGateJob(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return low == "ci-gate" || low == "gate" || strings.HasSuffix(low, "/ci-gate") || strings.HasSuffix(low, "-gate")
}

// RerunFailed reruns failed Forgejo Actions jobs (falling back to the latest
// failed workflow run) for headSHA. It prefers leaf failed jobs over aggregate
// gate jobs because Forgejo reruns dependent jobs automatically.
func (f *forgejo) RerunFailed(ctx context.Context, _ int, headSHA string) (int, error) {
	if strings.TrimSpace(headSHA) == "" {
		return 0, fmt.Errorf("forgejo rerun: empty head SHA")
	}
	runsPath := fmt.Sprintf("/repos/%s/actions/runs?head_sha=%s&limit=50", f.repo.Slug, headSHA)
	out, err := f.api(ctx, runsPath)
	if err != nil {
		return 0, fmt.Errorf("tea api actions/runs failed: %s", cmdMsg(err))
	}
	var runsResp struct {
		Runs []struct {
			ID     int64  `json:"id"`
			Event  string `json:"event"`
			Status string `json:"status"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal([]byte(out), &runsResp); err != nil {
		return 0, fmt.Errorf("tea api actions/runs: %w", err)
	}
	var prRunID, anyRunID int64
	for _, r := range runsResp.Runs {
		if strings.ToLower(r.Status) != "failure" || r.ID <= 0 {
			continue
		}
		if r.Event == "pull_request" && r.ID > prRunID {
			prRunID = r.ID
		}
		if r.ID > anyRunID {
			anyRunID = r.ID
		}
	}
	runID := prRunID
	if runID == 0 {
		runID = anyRunID
	}
	if runID == 0 {
		return 0, nil
	}

	jobsPath := fmt.Sprintf("/repos/%s/actions/runs/%d/jobs", f.repo.Slug, runID)
	jobsOut, err := f.api(ctx, jobsPath)
	if err != nil {
		return 0, fmt.Errorf("tea api actions/runs/%d/jobs failed: %s", runID, cmdMsg(err))
	}
	var jobs []struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(jobsOut), &jobs); err != nil {
		return 0, fmt.Errorf("tea api actions/runs/%d/jobs: %w", runID, err)
	}
	var leafIDs, allFailIDs []int64
	for _, j := range jobs {
		if strings.ToLower(j.Status) != "failure" || j.ID <= 0 {
			continue
		}
		allFailIDs = append(allFailIDs, j.ID)
		if !isForgejoGateJob(j.Name) {
			leafIDs = append(leafIDs, j.ID)
		}
	}
	post204 := func(path string) error {
		resp, err := f.set(ctx, "", "tea api POST "+path, f.tea([]string{"api"}, "-X", "POST", path)...)
		if err != nil {
			return err
		}
		if msg := strings.TrimSpace(resp); msg != "" {
			return fmt.Errorf("tea api POST %s returned unexpected body: %s", path, clip(msg, 200))
		}
		return nil
	}
	targetJobs := leafIDs
	if len(targetJobs) == 0 {
		targetJobs = allFailIDs
	}
	if len(targetJobs) == 0 {
		if err := post204(fmt.Sprintf("/repos/%s/actions/runs/%d/rerun", f.repo.Slug, runID)); err != nil {
			return 0, err
		}
		return 1, nil
	}
	reran := 0
	for _, jid := range targetJobs {
		if err := post204(fmt.Sprintf("/repos/%s/actions/jobs/%d/rerun", f.repo.Slug, jid)); err != nil {
			return reran, err
		}
		reran++
	}
	return reran, nil
}
