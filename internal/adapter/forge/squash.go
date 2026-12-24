package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type queueEntry struct {
	ID          string
	Position    int
	State       string
	BaseCommit  *struct{ OID string }
	PullRequest struct {
		HeadRefOid, BaseRefName string
		BaseRef                 struct{ Target struct{ OID string } }
	}
}

func (e queueEntry) matches(parent string) bool {
	if e.ID == "" || e.Position != 1 {
		return false
	}
	switch e.State {
	case "QUEUED":
		// GitHub has not necessarily created the merge group yet.
		if e.BaseCommit == nil {
			return true
		}
	case "AWAITING_CHECKS", "MERGEABLE", "LOCKED":
	default: // UNMERGEABLE and unrecognized states cannot proceed.
		return false
	}
	return e.BaseCommit != nil && e.BaseCommit.OID == parent
}

// GitHub takes the PR node ID (not the queue entry ID) for dequeue.
func (f *github) stopQueue(ctx context.Context, id, entry, reason string) error {
	const mutation = `mutation Dequeue($id:ID!){dequeuePullRequest(input:{id:$id}){mergeQueueEntry{id}}}`
	out, err := f.set(ctx, f.dir, "dequeue PR", "gh", "api", "graphql", "-f", "query="+mutation, "-f", "id="+id)
	if err != nil {
		return fmt.Errorf("%s; dequeue failed: %w; inspect the queue immediately", reason, err)
	}
	var r struct {
		Errors []any
		Data   struct {
			DequeuePullRequest struct{ MergeQueueEntry queueEntry }
		}
	}
	if json.Unmarshal([]byte(out), &r) != nil || len(r.Errors) > 0 || r.Data.DequeuePullRequest.MergeQueueEntry.ID == "" || entry != "" && r.Data.DequeuePullRequest.MergeQueueEntry.ID != entry {
		return fmt.Errorf("%s; dequeue failed or unconfirmed; inspect the queue immediately", reason)
	}
	return fmt.Errorf("%s; dequeued PR, inspect and retest", reason)
}

// Squash is deliberately separate from Merge: only a tested source PR
// can use this capability. A true result means wait, never advance.
func (f *github) Squash(ctx context.Context, number int, head, base, parent string, waiting bool) (bool, error) {
	if !f.pol.PerPRSquash || number <= 0 || head == "" || base == "" || parent == "" {
		return false, fmt.Errorf("expected a pinned per_pr_squash request")
	}
	owner, name, _ := strings.Cut(f.repo.Slug, "/")
	// baseRefOid can still name the original base after an earlier squash.
	// Read the live branch tip through baseRef.target instead.
	const query = `query($owner:String!, $name:String!, $number:Int!) {
 repository(owner:$owner,name:$name) {
 pullRequest(number:$number) {
 id state isDraft headRefOid baseRefName baseRef { target { oid } } isInMergeQueue isMergeQueueEnabled
 mergeQueueEntry { id position state baseCommit { oid } }
 mergeQueue { entries(first:1) { totalCount } configuration { mergeMethod maximumEntriesToMerge } }
 }
 }
 }`
	out, err := f.get(ctx, f.dir, "inspect squash target", "gh", "api", "graphql", "-f", "query="+query, "-f", "owner="+owner, "-f", "name="+name, "-F", "number="+strconv.Itoa(number))
	if err != nil {
		return false, err
	}
	var result struct {
		Errors []any
		Data   struct {
			Repository struct {
				PullRequest struct {
					ID, State, HeadRefOid, BaseRefName           string
					BaseRef                                      struct{ Target struct{ OID string } }
					IsDraft, IsInMergeQueue, IsMergeQueueEnabled *bool
					MergeQueueEntry                              queueEntry
					MergeQueue                                   *struct {
						Entries       struct{ TotalCount *int }
						Configuration struct {
							MergeMethod           string
							MaximumEntriesToMerge int
						}
					}
				}
			}
		}
	}
	if json.Unmarshal([]byte(out), &result) != nil || len(result.Errors) > 0 {
		return false, fmt.Errorf("cannot verify merge queue")
	}
	pr := result.Data.Repository.PullRequest
	// A later user may have queued a different revision of the same PR.
	if pr.HeadRefOid != head || pr.BaseRefName != base {
		return false, fmt.Errorf("PR head or target changed; queue left untouched; rebuild and retest")
	}
	valid := pr.ID != "" && pr.IsDraft != nil && !*pr.IsDraft && pr.State == "OPEN" && pr.BaseRef.Target.OID == parent && pr.IsInMergeQueue != nil && pr.IsMergeQueueEnabled != nil
	q := pr.MergeQueue
	safe := q != nil && q.Configuration.MergeMethod == "SQUASH" && q.Configuration.MaximumEntriesToMerge == 1
	if pr.ID != "" && pr.IsInMergeQueue != nil && *pr.IsInMergeQueue {
		if !valid || !*pr.IsMergeQueueEnabled || !safe || q.Entries.TotalCount == nil || *q.Entries.TotalCount < 1 || !pr.MergeQueueEntry.matches(parent) {
			return false, f.stopQueue(ctx, pr.ID, pr.MergeQueueEntry.ID, "unsafe queue position, base or PR state")
		}
		return true, nil
	}
	if !valid {
		return false, fmt.Errorf("PR or target changed or unknown; recheck and retest")
	}
	if waiting {
		return false, fmt.Errorf("PR removed from merge queue without merging; inspect and requeue manually")
	}
	if *pr.IsMergeQueueEnabled {
		if !safe {
			return false, fmt.Errorf("queue must squash one entry at a time")
		}
		if q.Entries.TotalCount == nil || *q.Entries.TotalCount != 0 {
			return false, fmt.Errorf("merge queue is not empty or its size is unknown")
		}
		const mutation = `mutation($id:ID!,$head:GitObjectID!){enqueuePullRequest(input:{pullRequestId:$id,expectedHeadOid:$head}){mergeQueueEntry{id position state baseCommit{oid} pullRequest{headRefOid baseRefName baseRef{target{oid}}}}}}`
		out, err = f.set(ctx, f.dir, "enqueue PR", "gh", "api", "graphql", "-f", "query="+mutation, "-f", "id="+pr.ID, "-f", "head="+head)
		if err != nil {
			return false, fmt.Errorf("enqueue unconfirmed; inspect the queue immediately: %w", err)
		}
		var enqueued struct {
			Errors []any
			Data   struct {
				EnqueuePullRequest struct{ MergeQueueEntry queueEntry }
			}
		}
		if json.Unmarshal([]byte(out), &enqueued) != nil || len(enqueued.Errors) > 0 || enqueued.Data.EnqueuePullRequest.MergeQueueEntry.ID == "" {
			return false, fmt.Errorf("queue entry unconfirmed; inspect the queue immediately")
		}
		entry := enqueued.Data.EnqueuePullRequest.MergeQueueEntry
		if entry.PullRequest.HeadRefOid != head || entry.PullRequest.BaseRefName != base {
			return false, fmt.Errorf("PR head or target changed or unknown after enqueue; queue left untouched; inspect immediately")
		}
		if entry.PullRequest.BaseRef.Target.OID != parent || !entry.matches(parent) {
			return false, f.stopQueue(ctx, pr.ID, entry.ID, "unexpected queue position, state or base")
		}
		return true, nil
	}
	out, err = f.set(ctx, f.dir, "squash PR", "gh", "api", "-X", "PUT", fmt.Sprintf("repos/%s/pulls/%d/merge", f.repo.Slug, number), "-f", "sha="+head, "-f", "merge_method=squash")
	if err != nil {
		return false, err
	}
	var response struct{ Merged bool }
	if json.Unmarshal([]byte(out), &response) != nil || !response.Merged {
		return false, fmt.Errorf("GitHub did not confirm merge")
	}
	return false, nil
}
