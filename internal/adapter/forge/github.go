package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

var pullNum = regexp.MustCompile(`/pull/(\d+)`)

// prFromURL reads the PR URL from CLI output: the last line naming /pull/
// (or the last line), and its number.
func prFromURL(out string) (string, int) {
	lines := strings.Split(strings.TrimSpace(stripEscapes(out)), "\n")
	url := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], "/pull/") {
			url = strings.TrimSpace(lines[i])
			break
		}
	}
	if url == "" && len(lines) > 0 {
		url = strings.TrimSpace(lines[len(lines)-1])
	}
	n := 0
	if m := pullNum.FindStringSubmatch(url); m != nil {
		n, _ = strconv.Atoi(m[1])
	}
	return url, n
}

// parseReviews reads PR reviews as `gh pr view --json reviews` gives them
// ({author: {login}, state, commit: {oid}}) or as the REST API does ({user:
// {login}, state, commit_id}).
func parseReviews(v any) []Review {
	out := []Review{}
	list, _ := v.([]any)
	for _, it := range list {
		r := obj(it)
		if r == nil {
			continue
		}
		author := obj(r["author"])
		if author == nil {
			author = obj(r["user"])
		}
		login := str(author["login"])
		if login == "" {
			login = "reviewer"
		}
		commit := str(obj(r["commit"])["oid"])
		if commit == "" {
			commit = str(r["commit_id"])
		}
		out = append(out, Review{Author: login, State: strings.ToUpper(str(r["state"])),
			Body: clip(strings.TrimSpace(str(r["body"])), 240), Bot: isBot(author), Commit: commit})
	}
	return out
}

// github drives GitHub through `gh`.
type github struct{ base }

func (f *github) ListOpen(ctx context.Context) ([]PR, error) {
	owner, name, _ := strings.Cut(f.repo.Slug, "/")
	const query = `query($owner:String!, $name:String!, $endCursor:String) {
 repository(owner:$owner,name:$name) {
 pullRequests(states:OPEN,first:100,after:$endCursor) {
 totalCount pageInfo { hasNextPage endCursor }
 nodes { number title headRefName baseRefName url isDraft isCrossRepository }
 }
 }
 }`
	out, err := f.get(ctx, f.dir, "gh api graphql", "gh", "api", "graphql", "--paginate", "-f", "query="+query, "-f", "owner="+owner, "-f", "name="+name)
	if err != nil {
		return nil, err
	}
	type response struct {
		Errors []any
		Data   struct {
			Repository struct {
				PullRequests struct {
					TotalCount *int
					PageInfo   struct{ HasNextPage *bool }
					Nodes      []struct {
						Number                               int
						Title, HeadRefName, BaseRefName, URL string
						IsDraft                              bool
						IsCrossRepository                    *bool
					}
				}
			}
		}
	}
	dec := json.NewDecoder(strings.NewReader(out))
	var pages []response
	for {
		var page response
		if err := dec.Decode(&page); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("invalid GitHub page: %w", err)
		}
		pages = append(pages, page)
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("invalid GitHub PR list")
	}
	var prs []PR
	seen := map[int]bool{}
	total := -1
	for i, page := range pages {
		p := page.Data.Repository.PullRequests
		if len(page.Errors) > 0 || p.Nodes == nil || p.TotalCount == nil || p.PageInfo.HasNextPage == nil || *p.PageInfo.HasNextPage != (i < len(pages)-1) || i > 0 && total != *p.TotalCount {
			return nil, fmt.Errorf("incomplete GitHub PR page %d", i+1)
		}
		total = *p.TotalCount
		for _, n := range p.Nodes {
			if n.Number <= 0 || seen[n.Number] || n.HeadRefName == "" || n.BaseRefName == "" || n.IsCrossRepository == nil {
				return nil, fmt.Errorf("invalid or duplicate GitHub PR #%d", n.Number)
			}
			seen[n.Number] = true
			// Only local heads can identify a train or a source branch. Count
			// forks toward page completeness but never return them for adoption.
			if !*n.IsCrossRepository && !automation(n.HeadRefName, f.pol.AutomationPrefixes) {
				prs = append(prs, PR{Number: n.Number, Title: n.Title, Head: n.HeadRefName, Base: n.BaseRefName, URL: n.URL, Draft: n.IsDraft})
			}
		}
	}
	if len(seen) != total {
		return nil, fmt.Errorf("read %d of %d GitHub PRs", len(seen), total)
	}
	return prs, nil
}

func (f *github) Push(ctx context.Context, req PushRequest) error { return f.gitPush(ctx, req) }

func (f *github) Create(ctx context.Context, req CreateRequest) (PR, error) {
	argv := []string{"gh", "pr", "create", "--repo", f.repo.Slug, "--head", req.Head, "--base", req.Base, "--title", req.Title, "--body-file", req.BodyFile}
	draft := req.Draft || f.pol.AlwaysDraft
	if draft {
		argv = append(argv, "--draft")
	}
	out, err := f.set(ctx, "", "gh pr create", argv...)
	if err != nil {
		return PR{}, err
	}
	url, n := prFromURL(out)
	if n == 0 {
		return PR{}, fmt.Errorf("gh pr create printed no PR URL: %s", strings.TrimSpace(out))
	}
	return PR{Number: n, URL: url, Title: req.Title, Head: req.Head, Base: req.Base, Draft: draft}, nil
}

func (f *github) UpdateBody(ctx context.Context, number int, bodyFile string) error {
	_, err := f.set(ctx, "", "gh pr edit", "gh", "pr", "edit", strconv.Itoa(number), "--repo", f.repo.Slug, "--body-file", bodyFile)
	return err
}

func (f *github) Ready(ctx context.Context, number int) error {
	_, err := f.set(ctx, "", "gh pr ready", "gh", "pr", "ready", strconv.Itoa(number), "--repo", f.repo.Slug)
	return err
}

func (f *github) Merge(ctx context.Context, req MergeRequest) error {
	if err := checkStyle(req.Style); err != nil {
		return err
	}
	_, err := f.set(ctx, "", "gh pr merge", "gh", "pr", "merge", strconv.Itoa(req.Number), "--repo", f.repo.Slug, "--"+req.Style, "--delete-branch")
	return err
}

// RerunFailed reruns failed jobs of the latest failed completed workflow run
// on headSHA via `gh run rerun --failed`.
func (f *github) RerunFailed(ctx context.Context, _ int, headSHA string) (int, error) {
	if strings.TrimSpace(headSHA) == "" {
		return 0, fmt.Errorf("github rerun: empty head SHA")
	}
	out, err := f.get(ctx, f.dir, "gh run list", "gh", "run", "list", "--repo", f.repo.Slug, "--commit", headSHA,
		"--json", "databaseId,status,conclusion,event")
	if err != nil {
		return 0, err
	}
	var runs []struct {
		ID         int64  `json:"databaseId"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		Event      string `json:"event"`
	}
	if err := json.Unmarshal([]byte(out), &runs); err != nil {
		return 0, fmt.Errorf("gh run list: %w", err)
	}
	var prRunID, anyRunID int64
	for _, r := range runs {
		if strings.ToLower(r.Status) != "completed" || strings.ToLower(r.Conclusion) != "failure" || r.ID <= 0 {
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
	if _, err := f.set(ctx, f.dir, "gh run rerun", "gh", "run", "rerun", strconv.FormatInt(runID, 10), "--repo", f.repo.Slug, "--failed"); err != nil {
		return 0, err
	}
	return 1, nil
}

const ghViewFields = "number,url,state,isDraft,mergeable,reviewDecision,headRefName,headRefOid,mergeCommit,baseRefName,statusCheckRollup,reviews"

func (f *github) Snapshot(ctx context.Context, number int) (Snapshot, error) {
	snap := Snapshot{Host: GitHub, Repo: f.repo.Slug, Number: number, State: "UNKNOWN", Checks: []Check{}, Reviews: []Review{}, Comments: []Comment{}}
	out, err := f.get(ctx, f.dir, "gh pr view", "gh", "pr", "view", strconv.Itoa(number), "--repo", f.repo.Slug, "--json", ghViewFields)
	if err != nil {
		return snap, fmt.Errorf("pr view #%d failed: %s", number, cmdMsg(err))
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		return snap, fmt.Errorf("pr view #%d: %w", number, err)
	}
	snap.URL = str(data["url"])
	snap.State = strings.ToUpper(str(data["state"]))
	if snap.State == "" {
		snap.State = "OPEN"
	}
	snap.Draft = truthy(data["isDraft"])
	snap.Mergeable = mergeable(data["mergeable"])
	snap.ReviewDecision = str(data["reviewDecision"])
	snap.HeadSHA = str(data["headRefOid"])
	snap.MergeCommit = str(obj(data["mergeCommit"])["oid"])
	snap.HeadRef = str(data["headRefName"])
	snap.BaseRef = str(data["baseRefName"])
	if roll, ok := data["statusCheckRollup"].([]any); ok {
		for _, it := range roll {
			item := obj(it)
			if item == nil {
				continue
			}
			name := firstOf(item, "name", "context")
			if name == "" {
				name = "check"
			}
			status := strings.ToUpper(str(item["status"]))
			conc := strings.ToUpper(firstOf(item, "conclusion", "state"))
			state := conc
			if state == "" {
				state = status
			}
			snap.Checks = append(snap.Checks, Check{Name: name, Bucket: checkBucket(conc, false), State: state, URL: firstOf(item, "detailsUrl", "targetUrl")})
		}
	}
	snap.Reviews = parseReviews(data["reviews"])
	if out, err := f.get(ctx, "", "gh api", "gh", "api", fmt.Sprintf("repos/%s/pulls/%d/comments?per_page=50", f.repo.Slug, number)); err == nil {
		for _, c := range jsonItems([]byte(out)) {
			login := str(obj(c["user"])["login"])
			if login == "" {
				login = "reviewer"
			}
			line := num(c["line"])
			if line == 0 {
				line = num(c["original_line"])
			}
			body := strings.ReplaceAll(strings.TrimSpace(str(c["body"])), "\n", " ")
			snap.Comments = append(snap.Comments, Comment{Author: login, Path: str(c["path"]), Line: line, Body: clip(body, 200)})
		}
	}
	return snap, nil
}

// managed drives Managed-governed GitHub repositories through `forge-helper gh`. The
// Managed bot App opens and updates PRs from a checkout of the branch; it
// cannot mark them ready or merge them.
type managed struct{ base }

func (f *managed) ListOpen(ctx context.Context) ([]PR, error) {
	// The helper's list can silently truncate and has neither a total nor
	// fork identity. Use the same paginated, read-only query as GitHub.
	return (&github{f.base}).ListOpen(ctx)
}

// Push publishes an existing PR's branch from a checkout of it; before the
// PR exists `forge-helper gh pr create` pushes on its own.
func (f *managed) Push(ctx context.Context, req PushRequest) error {
	if req.Number == 0 {
		return nil
	}
	if req.Dir == "" {
		return fmt.Errorf("forge-helper gh pr push needs a checkout of %s", req.Branch)
	}
	_, err := f.set(ctx, req.Dir, "forge-helper gh pr push", "forge-helper", "gh", "pr", "push", strconv.Itoa(req.Number), "--force-with-lease")
	return err
}

func (f *managed) Create(ctx context.Context, req CreateRequest) (PR, error) {
	if req.Dir == "" {
		return PR{}, fmt.Errorf("forge-helper gh pr create needs a checkout of %s", req.Head)
	}
	argv := []string{"forge-helper", "gh", "pr", "create", "--base", req.Base, "--title", req.Title, "--body-file", req.BodyFile}
	draft := req.Draft || f.pol.AlwaysDraft
	if draft {
		argv = append(argv, "--draft")
	}
	out, err := f.set(ctx, req.Dir, "forge-helper gh pr create", argv...)
	if err != nil {
		return PR{}, err
	}
	url, n := prFromURL(out)
	if n == 0 {
		return PR{}, fmt.Errorf("forge-helper gh pr create printed no PR URL: %s", strings.TrimSpace(out))
	}
	return PR{Number: n, URL: url, Title: req.Title, Head: req.Head, Base: req.Base, Draft: draft}, nil
}

func (f *managed) UpdateBody(ctx context.Context, number int, bodyFile string) error {
	_, err := f.set(ctx, f.dir, "forge-helper gh pr edit", "forge-helper", "gh", "pr", "edit", strconv.Itoa(number), "--body-file", bodyFile)
	return err
}

func (f *managed) Ready(ctx context.Context, number int) error       { return ErrUnsupported }
func (f *managed) Merge(ctx context.Context, req MergeRequest) error { return ErrUnsupported }

func (f *managed) Snapshot(ctx context.Context, number int) (Snapshot, error) {
	snap := Snapshot{Host: Managed, Repo: f.repo.Slug, Number: number, State: "UNKNOWN", Checks: []Check{}, Reviews: []Review{}, Comments: []Comment{}}
	out, err := f.get(ctx, f.dir, "forge-helper gh pr view", "forge-helper", "gh", "pr", "view", strconv.Itoa(number), "--repo", f.repo.Slug, "--json")
	if err != nil {
		return snap, fmt.Errorf("forge-helper gh pr view #%d failed: %s", number, cmdMsg(err))
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		return snap, fmt.Errorf("forge-helper gh pr view #%d: %w", number, err)
	}
	pr := data
	if inner := obj(data["pull_request"]); inner != nil {
		pr = inner
	}
	snap.URL = firstOf(pr, "html_url", "url")
	if truthy(pr["merged"]) {
		snap.State = "MERGED"
	} else if st := str(pr["state"]); st != "" {
		snap.State = strings.ToUpper(st)
	} else {
		snap.State = "OPEN"
	}
	snap.Draft = truthy(pr["draft"]) || truthy(pr["isDraft"])
	snap.Mergeable = mergeable(pr["mergeable"])
	snap.HeadSHA = str(pr["headRefOid"])
	if snap.HeadSHA == "" {
		snap.HeadSHA = str(obj(pr["head"])["sha"])
	}
	snap.MergeCommit = str(pr["merge_commit_sha"])
	if snap.MergeCommit == "" {
		snap.MergeCommit = str(obj(pr["mergeCommit"])["oid"])
	}
	snap.HeadRef = refOf(pr, "headRefName", "head")
	snap.BaseRef = refOf(pr, "baseRefName", "base")
	snap.ReviewDecision = str(pr["reviewDecision"])
	reviews := pr["reviews"]
	if reviews == nil {
		reviews = data["reviews"]
	}
	snap.Reviews = parseReviews(reviews)
	if out, err := f.get(ctx, f.dir, "forge-helper gh pr checks", "forge-helper", "gh", "pr", "checks", strconv.Itoa(number), "--repo", f.repo.Slug, "--json"); err == nil {
		for _, item := range jsonItems([]byte(out), "checks") {
			name := firstOf(item, "name", "context")
			if name == "" {
				name = "check"
			}
			status := strings.ToUpper(str(item["status"]))
			conc := strings.ToUpper(firstOf(item, "conclusion", "state", "bucket"))
			state := conc
			if state == "" {
				state = status
			}
			snap.Checks = append(snap.Checks, Check{Name: name, Bucket: checkBucket(conc, true), State: state, URL: firstOf(item, "details_url", "detailsUrl", "html_url")})
		}
	}
	return snap, nil
}
