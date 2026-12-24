package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// staleStack starts train/t1 on main and train/t2 stacked on it, then moves
// train/t1 by one commit outside the ledger.
func staleStack(t *testing.T) *testutil.Repo {
	r := testutil.NewRepo(t)
	l, err := ledger.Open(r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	main := r.RevParse("main")
	r.Branch("train/t1", main)
	r.Branch("train/t2", main)
	for _, ev := range []model.Event{
		model.MustNew(model.TrainSubject("train/t1"), model.TrainStarted{Base: "origin/main", BaseSHA: main, Activate: true}),
		model.MustNew(model.TrainSubject("train/t2"), model.TrainStarted{Base: "origin/main", BaseSHA: main, ParentTrain: "train/t1"}),
	} {
		ev.Actor = "agent:claude-aaaa0001"
		if _, err := rules.Commit(l, ev, policy.Default()); err != nil {
			t.Fatal(err)
		}
	}
	wt := r.AddWorktree("t1-edit", "tmp-t1", "train/t1")
	tip := r.Commit(wt, map[string]string{"p.txt": "p\n"}, "feat: parent moves")
	r.Git("branch", "-f", "train/t1", tip)
	r.Git("worktree", "remove", "--force", wt)
	return r
}

func TestRefreshStaleTrainReplaysAStaleStackedTrainOnce(t *testing.T) {
	r := staleStack(t)
	refresh := func(*Ctx) error { return refreshStaleTrain(probe.ctx, "t2", false) }

	res := run(t, r, r.Root, refresh, "x-write", "--as", "agent:claude-aaaa0001")
	if res.code != 0 || !strings.Contains(res.stdout, "train/t2 is stale (1 commit(s) behind train/t1); replaying it first...") ||
		!strings.Contains(res.stdout, "Restacked train/t2 onto train/t1 (") {
		t.Fatalf("exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
	if r.RevParse("train/t2") != r.RevParse("train/t1") {
		t.Fatal("train/t2 not on its parent")
	}
	if res := run(t, r, r.Root, refresh, "x-write", "--as", "agent:claude-aaaa0001"); res.code != 0 || res.stdout != "" {
		t.Fatalf("second refresh: exit %d %q", res.code, res.stdout)
	}
}

func TestRefreshStaleTrainCanBeTurnedOff(t *testing.T) {
	r := staleStack(t)
	before := r.RevParse("train/t2")
	probe.run = func(c *Ctx) error { return refreshStaleTrain(c, "t2", true) }
	var out, errb bytes.Buffer
	if code := Main(Options{Prog: "gtrain", Env: r.Env(), Dir: r.Root, Stdout: &out, Stderr: &errb, Sink: &sink.Fake{}}, []string{"x-write"}); code != 0 {
		t.Fatalf("--no-restack: exit %d %s", code, errb.String())
	}
	probe.run = func(c *Ctx) error { return refreshStaleTrain(c, "t2", false) }
	if code := Main(Options{Prog: "gtrain", Env: r.Env("TRAIN_AUTO_RESTACK=0"), Dir: r.Root, Stdout: &out, Stderr: &errb, Sink: &sink.Fake{}}, []string{"x-write"}); code != 0 {
		t.Fatalf("TRAIN_AUTO_RESTACK=0: exit %d %s", code, errb.String())
	}
	if r.RevParse("train/t2") != before || out.Len() != 0 {
		t.Fatalf("restacked anyway: %s", out.String())
	}
}
