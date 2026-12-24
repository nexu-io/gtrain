package delivery

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Suspect is a unit a failing check or a review comment points at.
type Suspect struct {
	Unit    string   `json:"unit"`
	Reasons []string `json:"reasons"`
}

// Unattributed is a failing check that does not point at exactly one unit.
type Unattributed struct {
	Check      string   `json:"check"`
	Candidates []string `json:"candidates"`
}

var nonWord = regexp.MustCompile(`[^a-z0-9]+`)

// Attribute maps failing checks and review comments back to boarded units
// A failing check implicates a unit only
// when its job name names exactly one unit's (non-generic) scope.
func Attribute(t *state.Train, snap forge.Snapshot, scopes *policy.Scopes) ([]Suspect, []Unattributed) {
	suspects, unattributed := []Suspect{}, []Unattributed{}
	if t == nil || len(t.Units) == 0 {
		return suspects, unattributed
	}
	index := map[string]int{}
	add := func(unit, reason string) {
		i, ok := index[unit]
		if !ok {
			i = len(suspects)
			index[unit] = i
			suspects = append(suspects, Suspect{Unit: unit})
		}
		suspects[i].Reasons = append(suspects[i].Reasons, reason)
	}
	unitScopes := make([]map[string]bool, len(t.Units))
	for i, u := range t.Units {
		unitScopes[i] = map[string]bool{}
		for _, s := range scopes.Infer(u.Files) {
			if !scopes.IsGeneric(s) {
				unitScopes[i][s] = true
			}
		}
	}
	for _, c := range snap.Checks {
		if c.Bucket != forge.BucketFail {
			continue
		}
		words := map[string]bool{}
		for _, w := range nonWord.Split(strings.ToLower(c.Name), -1) {
			words[w] = true
		}
		hits := []string{}
		for i, u := range t.Units {
			for s := range unitScopes[i] {
				if words[s] {
					hits = append(hits, u.Name)
					break
				}
			}
		}
		if len(hits) == 1 {
			add(hits[0], fmt.Sprintf("failed check '%s' maps only to this unit's scope", c.Name))
		} else {
			unattributed = append(unattributed, Unattributed{Check: c.Name, Candidates: hits})
		}
	}
	for _, ic := range snap.Comments {
		if ic.Path == "" {
			continue
		}
		for _, u := range t.Units {
			for _, f := range u.Files {
				if f == ic.Path {
					add(u.Name, fmt.Sprintf("review comment on `%s:%d` by @%s", ic.Path, ic.Line, ic.Author))
					break
				}
			}
		}
	}
	return suspects, unattributed
}

// Conflicting reports whether the forge's mergeable field says the PR
// conflicts with its base.
func Conflicting(m string) bool { return m == "false" || m == "CONFLICTING" }

// changesRequested lists authors whose latest decisive review requests
// changes (APPROVED, CHANGES_REQUESTED and DISMISSED count).
func changesRequested(snap forge.Snapshot) []string {
	latest, order := map[string]string{}, []string{}
	for _, r := range snap.Reviews {
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			if _, seen := latest[r.Author]; !seen {
				order = append(order, r.Author)
			}
			latest[r.Author] = r.State
		}
	}
	var out []string
	for _, a := range order {
		if latest[a] == "CHANGES_REQUESTED" {
			out = append(out, a)
		}
	}
	return out
}

func names(checks []forge.Check, bucket string) []string {
	var out []string
	for _, c := range checks {
		if c.Bucket == bucket {
			out = append(out, c.Name)
		}
	}
	return out
}

func firstN(list []string, n int) string { return strings.Join(list[:min(n, len(list))], ", ") }

// Blockers builds the `ci` gate line. local is
// the local train tip ("" when the branch is gone). A PR with no CI check
// at all is not ready: there is no evidence of a passing run.
func Blockers(snap forge.Snapshot, local, prog string) []string {
	var out []string
	if snap.State != "OPEN" {
		out = append(out, fmt.Sprintf("PR state is %s (not OPEN)", snap.State))
	}
	if local != "" && snap.HeadSHA != "" && snap.HeadSHA != local {
		out = append(out, fmt.Sprintf("remote PR head %s != local train %s (run `%s dispatch`)", Short(snap.HeadSHA), Short(local), prog))
	}
	if Conflicting(snap.Mergeable) {
		out = append(out, fmt.Sprintf("PR has merge conflicts with target base (run `%s restack` + `%s dispatch`)", prog, prog))
	}
	if f := names(snap.Checks, forge.BucketFail); len(f) > 0 {
		out = append(out, fmt.Sprintf("%d failing CI check(s): %s", len(f), firstN(f, 5)))
	}
	if p := names(snap.Checks, forge.BucketPending); len(p) > 0 {
		out = append(out, fmt.Sprintf("%d pending CI check(s): %s", len(p), firstN(p, 5)))
	}
	if snap.State == "OPEN" && len(snap.Checks) == 0 {
		out = append(out, fmt.Sprintf("no CI checks reported on %s", Short(snap.HeadSHA)))
	}
	if cr := changesRequested(snap); len(cr) > 0 || snap.ReviewDecision == "CHANGES_REQUESTED" {
		who := strings.Join(cr, ", ")
		if who == "" {
			who = "reviewer"
		}
		out = append(out, "changes requested by: "+who)
	}
	return out
}

// Result is the forge's verdict on the PR head, for the CI receipt: FAIL on
// a failing check, conflicts, requested changes or a closed PR; UNKNOWN
// while checks are pending, when none are reported or the state is unknown;
// PASS otherwise. Problems say why it is not PASS. Whether the head is the
// train tip is the merge gate's own item, not part of this result.
func Result(snap forge.Snapshot) (model.Result, []string) {
	var fail, unknown []string
	switch snap.State {
	case "OPEN", "MERGED":
	case "CLOSED":
		fail = append(fail, "PR is CLOSED")
	default:
		unknown = append(unknown, fmt.Sprintf("PR state is %s", snap.State))
	}
	if Conflicting(snap.Mergeable) {
		fail = append(fail, "PR has merge conflicts with target base")
	}
	if f := names(snap.Checks, forge.BucketFail); len(f) > 0 {
		fail = append(fail, fmt.Sprintf("%d failing CI check(s): %s", len(f), firstN(f, 5)))
	}
	if cr := changesRequested(snap); len(cr) > 0 || snap.ReviewDecision == "CHANGES_REQUESTED" {
		fail = append(fail, "changes requested")
	}
	if p := names(snap.Checks, forge.BucketPending); len(p) > 0 {
		unknown = append(unknown, fmt.Sprintf("%d pending CI check(s): %s", len(p), firstN(p, 5)))
	}
	if len(snap.Checks) == 0 {
		unknown = append(unknown, "no CI checks reported")
	}
	switch {
	case len(fail) > 0:
		return model.FAIL, append(fail, unknown...)
	case len(unknown) > 0:
		return model.UNKNOWN, unknown
	}
	return model.PASS, nil
}

// Observation is the ci.observed payload for a snapshot.
func Observation(snap forge.Snapshot) model.CIObserved {
	o := model.CIObserved{Number: snap.Number, URL: snap.URL, State: snap.State, Draft: snap.Draft, Mergeable: snap.Mergeable,
		HeadSHA: snap.HeadSHA, HeadRef: snap.HeadRef, BaseRef: snap.BaseRef, Checks: []model.CICheck{}}
	for _, c := range snap.Checks {
		o.Checks = append(o.Checks, model.CICheck{Name: c.Name, Bucket: c.Bucket, State: c.State, URL: c.URL, UpdatedAt: c.UpdatedAt})
	}
	for _, r := range snap.Reviews {
		o.Reviews = append(o.Reviews, model.CIReview{Author: r.Author, State: r.State, Bot: r.Bot})
	}
	o.Result, o.Problems = Result(snap)
	return o
}

// SameObservation reports whether o says nothing new against the latest
// recorded observation (the receipt id aside).
func SameObservation(prev *state.CIState, o model.CIObserved) bool {
	if prev == nil {
		return false
	}
	a, b := prev.CIObserved, o
	a.Meta, a.Receipt, b.Receipt = model.Meta{}, "", ""
	return reflect.DeepEqual(a, b)
}

// Approvals are the non-bot accounts whose latest decisive review approves
// the PR at head. The review must name head as its commit: one given on
// another commit, or one the forge reports without a commit, does not count.
func Approvals(snap forge.Snapshot, head string) []forge.Review {
	latest, order := map[string]forge.Review{}, []string{}
	for _, r := range snap.Reviews {
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			if _, seen := latest[r.Author]; !seen {
				order = append(order, r.Author)
			}
			latest[r.Author] = r
		}
	}
	var out []forge.Review
	for _, a := range order {
		r := latest[a]
		if r.State == "APPROVED" && !r.Bot && head != "" && r.Commit == head {
			out = append(out, r)
		}
	}
	return out
}

// Confirmed reports whether t already holds a human.confirmed from source
// by login at head.
func Confirmed(t *state.Train, source, login, head string) bool {
	for _, h := range t.HumanConfirmed {
		if h.Source == source && h.Login == login && h.Head == head {
			return true
		}
	}
	return false
}

// FindPR is the open PR whose head is branch, or 0.
func FindPR(prs []forge.PR, branch string) int {
	for _, p := range prs {
		if p.Head == branch {
			return p.Number
		}
	}
	return 0
}
