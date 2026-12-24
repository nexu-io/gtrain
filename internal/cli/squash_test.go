package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

func squashFixture(t *testing.T) *e2e {
	e := newE2EWith(t, e2ePolicy+"forge: {kind: github, per_pr_squash: true}\n")
	e.forge.R.Kind = forge.GitHub
	e.must("start", "1.0")
	for i, name := range []string{"a", "b", "c"} {
		e.spawn(name, map[string]string{name + ".txt": name}, "feat: add "+name)
		e.pass(name)
		u := e.state().Train("1.0").Units[i]
		p, err := e.forge.Create(t.Context(), forge.CreateRequest{Head: u.SourceBranch, Base: "main"})
		if err != nil {
			t.Fatal(err)
		}
		e.forge.Snapshots[p.Number] = forge.Snapshot{State: "OPEN", Number: p.Number, HeadRef: p.Head, BaseRef: "main", HeadSHA: u.SourceHead, Checks: []forge.Check{{Name: "build", Bucket: forge.BucketPass}}}
	}
	e.must("check", "--train", "1.0")
	e.must("coupling")
	e.must("dispatch")
	if len(e.forge.PRs) != 3 || len(e.forge.Pushed) > 0 {
		t.Fatal("unexpected train PR")
	}
	return e
}

func TestSquashResume(t *testing.T) {
	e := squashFixture(t)
	s := e.forge.Snapshots[2]
	s.Checks[0].Bucket = forge.BucketFail
	e.want(1, "pr", "--merge")
	if len(e.forge.Merged) != 1 {
		t.Fatal(e.forge.Merged)
	}
	e2eHas(t, "progress", e.must("status").Stdout, "1/3", "next #2")
	e.want(1, "land", "--force")
	s.Checks[0].Bucket = forge.BucketPass
	e.must("pr", "--merge")
	if len(e.forge.Merged) != 3 || e.state().Train("1.0").Status != state.TrainLanded {
		t.Fatal(e.forge.Merged)
	}
}

func TestSquashDrift(t *testing.T) {
	for _, change := range []string{"head", "target", "trunk", "tree", "off-branch"} {
		t.Run(change, func(t *testing.T) {
			e := squashFixture(t)
			s := e.forge.Snapshots[1]
			switch change {
			case "head":
				s.HeadSHA = e.r.RevParse("main")
			case "target":
				s.BaseRef = "dev"
			case "trunk":
				e.r.Commit(e.r.Root, map[string]string{"x": "external"}, "other")
				e.r.Git("push", "origin", "main")
			default:
				s.State = "MERGED"
				s.MergeCommit = e.r.Commit(e.r.Root, map[string]string{"x": "unexpected"}, "other")
				if change == "off-branch" {
					s.MergeCommit = e.r.Git("commit-tree", e.r.RevParse(s.HeadSHA)+"^{tree}", "-p", e.r.RevParse("origin/main"), "-m", "off branch")
				}
				if change == "tree" {
					e.r.Git("push", "origin", "main")
				}
			}
			e.forge.Snapshots[1] = s
			res := e.want(1, "pr", "--merge")
			if len(e.forge.Merged) != 0 || !strings.Contains(res.Stderr, "retest") {
				t.Fatal(res)
			}
			e.want(1, "land", "--merged")
		})
	}
}

func (f *e2eForge) Squash(ctx context.Context, number int, head, base, parent string, waiting bool) (bool, error) {
	s := f.Snapshots[number]
	if waiting && f.Err["poll"] != nil {
		return false, f.Err["poll"]
	}
	if s.HeadSHA != head || base != "main" || parent != f.r.RevParse("origin/main") {
		return false, fmt.Errorf("unexpected merge request")
	}
	if f.Err["queue"] != nil {
		return true, nil
	}
	if waiting {
		return false, fmt.Errorf("evicted")
	}
	f.Merged = append(f.Merged, forge.MergeRequest{Number: number, Style: "squash"})
	f.r.Git("merge", "--squash", head)
	f.r.Git("commit", "-qm", fmt.Sprintf("squash #%d", number))
	f.r.Git("push", "origin", "main")
	s.State = "MERGED"
	s.MergeCommit = f.r.RevParse("main")
	f.Snapshots[number] = s
	return false, nil
}

func TestSquashQueueWaitEvictAndLand(t *testing.T) {
	e := squashFixture(t)
	e.forge.Err = map[string]error{"queue": fmt.Errorf("waiting")}
	e.want(1, "pr", "--merge")
	e2eHas(t, "queued", e.must("status").Stdout, "0/3", "next #1 queued")
	e.want(1, "pr", "--merge")
	e.forge.Err = nil
	res := e.want(1, "pr", "--merge")
	if !strings.Contains(res.Stderr, "evicted") || len(e.forge.Merged) != 0 {
		t.Fatal(res, e.forge.Merged)
	}
	// Simulate a manually requeued PR actually landing after the interruption.
	if _, err := e.forge.Squash(t.Context(), 1, e.forge.Snapshots[1].HeadSHA, "main", e.r.RevParse("main"), false); err != nil {
		t.Fatal(err)
	}
	e.must("pr", "--merge")
	if len(e.forge.Merged) != 3 || e.state().Train("1.0").Status != state.TrainLanded {
		t.Fatal(e.forge.Merged)
	}
}

func TestSquashRefreshesCIForEveryStep(t *testing.T) {
	e := squashFixture(t)
	// An earlier observation of #2 must not hide the switch back from #1.
	obs := delivery.Observation(e.forge.Snapshots[2])
	obs.Receipt = "previous"
	ev := model.MustNew(model.TrainSubject("train/1.0"), obs)
	ev.Actor = "human:test"
	if _, err := e.l.Append(ev, nil); err != nil {
		t.Fatal(err)
	}
	e.must("pr", "--merge")
	if got := e.count(model.TypeCIObserved); got != 4 {
		t.Fatalf("want initial observation and three fresh ones, got %d", got)
	}
}

func TestQueuedSquashChecksPositionBeforeLocalBaseRefusal(t *testing.T) {
	e := squashFixture(t)
	e.forge.Err = map[string]error{"queue": fmt.Errorf("waiting")}
	e.want(1, "pr", "--merge")
	e.r.Commit(e.r.Root, map[string]string{"x": "external"}, "other")
	e.r.Git("push", "origin", "main")
	e.forge.Err["poll"] = fmt.Errorf("queue base changed; dequeued")
	res := e.want(1, "pr", "--merge")
	if !strings.Contains(res.Stderr, "dequeued") || len(e.forge.Merged) != 0 {
		t.Fatal(res)
	}
}

func TestQueuedSquashLeavesReplacedPRAlone(t *testing.T) {
	for _, change := range []string{"head", "target"} {
		t.Run(change, func(t *testing.T) {
			e := squashFixture(t)
			e.forge.Err = map[string]error{"queue": fmt.Errorf("waiting")}
			e.want(1, "pr", "--merge")
			s := e.forge.Snapshots[1]
			if change == "head" {
				s.HeadSHA = "new"
			} else {
				s.BaseRef = "dev"
			}
			e.forge.Snapshots[1] = s
			e.forge.Err["poll"] = fmt.Errorf("must not poll a different PR revision")
			res := e.want(1, "pr", "--merge")
			if !strings.Contains(res.Stderr, "head or target changed") || len(e.forge.Merged) != 0 {
				t.Fatal(res)
			}
		})
	}
}
