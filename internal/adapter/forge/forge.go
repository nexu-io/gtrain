// Package forge talks to the code host through its CLI: Forgejo (tea),
// Managed (forge-helper) and GitHub (gh). Every call has a timeout and a clean error
// when the CLI is missing.
//

package forge

import (
	"context"
	"errors"
)

// Kind is the forge flavour.
type Kind string

const (
	Forgejo Kind = "forgejo"
	Managed Kind = "managed"
	GitHub  Kind = "github"
	Unknown Kind = "unknown"
)

// Repo identifies the remote repository and how to reach it.
type Repo struct {
	Kind   Kind   `json:"kind"`
	Slug   string `json:"slug"`   // owner/name, from the remote URL
	Remote string `json:"remote"` // git remote name
	URL    string `json:"url"`    // remote URL
	Login  string `json:"login,omitempty"`
	Host   string `json:"host,omitempty"` // web origin for relative URLs
}

// PR is a pull request as listed.
type PR struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Head   string `json:"head"`
	Base   string `json:"base"`
	URL    string `json:"url,omitempty"`
	Draft  bool   `json:"draft"`
}

// Check buckets.
const (
	BucketPass    = "pass"
	BucketFail    = "fail"
	BucketPending = "pending"
)

// Check is one CI status on the PR head.
type Check struct {
	Name        string `json:"name"`
	Bucket      string `json:"bucket"`
	State       string `json:"state"`
	URL         string `json:"url,omitempty"`
	Description string `json:"description,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// Review is the latest review state of one author.
type Review struct {
	Author string `json:"author"`
	State  string `json:"state"` // APPROVED | CHANGES_REQUESTED | DISMISSED | COMMENTED
	Body   string `json:"body,omitempty"`
	Bot    bool   `json:"bot,omitempty"`
	Commit string `json:"commit_id,omitempty"` // head the review was given on, when the forge says
}

// Comment is an unresolved inline review comment.
type Comment struct {
	Author string `json:"author"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Body   string `json:"body"`
}

// Snapshot is the remote view of one PR.
type Snapshot struct {
	Host           Kind      `json:"host"`
	Repo           string    `json:"repo"`
	Number         int       `json:"number"`
	URL            string    `json:"url"`
	State          string    `json:"state"` // OPEN | MERGED | CLOSED | UNKNOWN
	Draft          bool      `json:"draft"`
	Mergeable      string    `json:"mergeable,omitempty"` // "true" | "false" | "CONFLICTING" | ""
	HeadSHA        string    `json:"head_sha"`
	MergeCommit    string    `json:"merge_commit,omitempty"` // the base commit a merged PR became
	HeadRef        string    `json:"head_ref"`
	BaseRef        string    `json:"base_ref"`
	Checks         []Check   `json:"checks"`
	Reviews        []Review  `json:"reviews"`
	Comments       []Comment `json:"inline_comments"`
	ReviewDecision string    `json:"review_decision,omitempty"`
}

// CreateRequest opens a PR.
type CreateRequest struct {
	Head, Base, Title string
	BodyFile          string
	Draft             bool
	Dir               string // worktree on Head, for CLIs that act on the checkout (forge-helper)
}

// PushRequest publishes the train branch for a PR.
type PushRequest struct {
	Branch string
	Number int    // existing PR, 0 before creation
	Dir    string // checkout of Branch
}

// MergeRequest merges a PR. Style is "rebase" or "merge"; never squash.
type MergeRequest struct {
	Number int
	Style  string
}

// Forge is one code host.
type Forge interface {
	Repo() Repo
	ListOpen(ctx context.Context) ([]PR, error)
	Push(ctx context.Context, req PushRequest) error
	Create(ctx context.Context, req CreateRequest) (PR, error)
	UpdateBody(ctx context.Context, number int, bodyFile string) error
	Snapshot(ctx context.Context, number int) (Snapshot, error)
	Ready(ctx context.Context, number int) error
	Merge(ctx context.Context, req MergeRequest) error
}

// CIRerunner is an optional Forge capability that reruns failed CI jobs or
// runs on a PR head commit. It returns the number of rerun requests accepted.
type CIRerunner interface {
	RerunFailed(ctx context.Context, number int, headSHA string) (int, error)
}

// ErrNotImplemented is returned by the stubs.
var ErrNotImplemented = errors.New("forge adapter not implemented")
