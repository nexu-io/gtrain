package assembly_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/cli"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
	"github.com/nexu-io/gtrain/internal/testutil/clitest"
)

const me = "agent:claude-aaaa0001"

// fx is a temp repository with a ledger, set up the way start/spawn
// would leave it, and the CLI run in-process with a fake judge.
type fx struct {
	t     *testing.T
	r     *testutil.Repo
	l     *ledger.Ledger
	judge func(judge.Input) judge.Verdict
	plan  func(dir string, files []string, level string) ([]plan.Step, error)
}

func newFx(t *testing.T) *fx {
	t.Helper()
	t.Parallel()
	r := testutil.NewRepo(t)
	l, err := ledger.Open(r.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	return &fx{t: t, r: r, l: l, judge: pass, plan: plan.Fixed()}
}

func pass(in judge.Input) judge.Verdict {
	return judge.Verdict{Gate: in.Gate, Subject: in.Subject, Result: model.PASS, Items: []judge.Item{}}
}

// verdicts answers result for the named units and PASS otherwise.
func verdicts(res map[string]model.Result) func(judge.Input) judge.Verdict {
	return func(in judge.Input) judge.Verdict {
		r, ok := res[in.Subject.Name]
		if !ok {
			return pass(in)
		}
		v := judge.Verdict{Gate: in.Gate, Subject: in.Subject, Content: "4f1c2ab0000000000000000000000000000000000", Result: r,
			Items: []judge.Item{{Kind: judge.ItemCheck, Name: "go-test", Result: model.PASS}, {Kind: judge.ItemReview, Name: "L1", Result: r, Note: "bound to other content"}}}
		if r == model.UNKNOWN {
			v.Remedy = []string{in.Prog + " review " + in.Subject.Name}
		}
		return v
	}
}

func (f *fx) commit(subj model.Subject, p model.Payload) model.Event {
	f.t.Helper()
	ev := model.MustNew(subj, p)
	ev.Actor = me
	cm, err := rules.Commit(f.l, ev, policy.Default())
	if err != nil {
		f.t.Fatal(err)
	}
	return cm.Events[0]
}

func (f *fx) state() *state.State {
	f.t.Helper()
	st, err := f.l.State()
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

func (f *fx) events(typ string) []model.Event {
	f.t.Helper()
	evs, err := f.l.Read()
	if err != nil {
		f.t.Fatal(err)
	}
	var out []model.Event
	for _, ev := range evs {
		for _, e := range append([]model.Event{ev}, ev.Derived...) {
			if e.Type == typ {
				out = append(out, e)
			}
		}
	}
	return out
}

// start creates train/<name> on origin/main, or stacked on parent's tip.
func (f *fx) start(name, parent string) string {
	f.t.Helper()
	branch := "train/" + name
	sha := f.r.RevParse("origin/main")
	if parent != "" {
		sha = f.r.RevParse(parent)
	}
	f.r.Branch(branch, sha)
	f.commit(model.TrainSubject(branch), model.TrainStarted{Base: "origin/main", BaseSHA: sha, ParentTrain: parent, Activate: parent == ""})
	return branch
}

// spawn creates unit <name> forked at from, with one commit writing files.
func (f *fx) spawn(name, train, from string, files map[string]string, deps ...string) string {
	f.t.Helper()
	fork := f.r.RevParse(from)
	wt := f.r.AddWorktree(name, "unit/"+name, fork)
	f.r.Commit(wt, files, "feat: add "+name)
	if deps == nil {
		deps = []string{}
	}
	f.commit(model.UnitSubject(name), model.UnitCreated{
		Branch: "unit/" + name, Worktree: wt, ForkPoint: fork,
		DependsOn: deps, DepsNamed: deps, DepsPosition: []string{}, TargetTrain: train,
	})
	return wt
}

func (f *fx) options(dir string, env ...string) cli.Options {
	o := clitest.Options(f.r, dir, env...)
	o.Judge = judge.Func(f.judge)
	o.Plan = f.plan
	return o
}

func (f *fx) run(args ...string) clitest.Result {
	f.t.Helper()
	return clitest.Run(f.t, f.options(f.r.Root, "TRAIN_AS="+me), args...)
}

func (f *fx) runAnon(args ...string) clitest.Result {
	f.t.Helper()
	return clitest.Run(f.t, f.options(f.r.Root), args...)
}

func (f *fx) must(args ...string) clitest.Result {
	f.t.Helper()
	res := f.run(args...)
	if res.Code != 0 {
		f.t.Fatalf("%s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), res.Code, res.Stdout, res.Stderr)
	}
	return res
}

func (f *fx) file(rev, path string) string {
	f.t.Helper()
	return f.r.Git("show", rev+":"+path)
}

func (f *fx) hasFile(rev, path string) bool {
	f.t.Helper()
	out := f.r.Git("ls-tree", "--name-only", rev, path)
	return out != ""
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (f *fx) boardWT(train string) string {
	return filepath.Join(f.r.WorktreeBase(), "_board-"+strings.TrimPrefix(train, "train/"))
}

func (f *fx) replayWT(train string) string {
	return filepath.Join(f.r.WorktreeBase(), "_replay-"+strings.TrimPrefix(train, "train/"))
}

func expect(t *testing.T, res clitest.Result, code int, contains ...string) {
	t.Helper()
	if res.Code != code {
		t.Fatalf("exit %d, want %d\nstdout:\n%s\nstderr:\n%s", res.Code, code, res.Stdout, res.Stderr)
	}
	all := res.Stdout + res.Stderr
	for _, s := range contains {
		if !strings.Contains(all, s) {
			t.Fatalf("output lacks %q\nstdout:\n%s\nstderr:\n%s", s, res.Stdout, res.Stderr)
		}
	}
}

func decodeJSON(t *testing.T, s string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, s)
	}
}
