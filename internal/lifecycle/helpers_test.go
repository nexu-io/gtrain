package lifecycle_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/adapter/upstream"
	"github.com/nexu-io/gtrain/internal/cli"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
	"github.com/nexu-io/gtrain/internal/testutil/clitest"
)

// sandbox is a temporary repository with fake adapters.
type sandbox struct {
	t      *testing.T
	r      *testutil.Repo
	syncer *upstream.Fake
	runner *runner.Fake
	env    []string
	now    func() time.Time
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	s := &sandbox{t: t, r: testutil.NewRepo(t), runner: &runner.Fake{}}
	s.syncer = &upstream.Fake{Do: s.gitSync}
	return s
}

func (s *sandbox) opts(dir string) cli.Options {
	o := clitest.Options(s.r, dir, s.env...)
	o.Syncer, o.Runner, o.Sink = s.syncer, s.runner, &sink.Fake{}
	if s.now != nil {
		o.Now = s.now
	}
	return o
}

// run runs the CLI in the main checkout.
func (s *sandbox) run(args ...string) clitest.Result {
	s.t.Helper()
	return clitest.Run(s.t, s.opts(s.r.Root), args...)
}

func (s *sandbox) must(args ...string) clitest.Result {
	s.t.Helper()
	return clitest.MustRun(s.t, s.opts(s.r.Root), args...)
}

func (s *sandbox) runIn(dir string, args ...string) clitest.Result {
	s.t.Helper()
	return clitest.Run(s.t, s.opts(dir), args...)
}

// expect runs args and checks the exit code and that out (stdout+stderr)
// contains every want.
func (s *sandbox) expect(code int, args []string, want ...string) clitest.Result {
	s.t.Helper()
	res := s.run(args...)
	out := res.Stdout + res.Stderr
	if res.Code != code {
		s.t.Fatalf("%v: exit %d, want %d\n%s", args, res.Code, code, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			s.t.Fatalf("%v: output lacks %q:\n%s", args, w, out)
		}
	}
	return res
}

func (s *sandbox) state() *state.State {
	s.t.Helper()
	l, err := ledger.Open(s.r.StateDir)
	if err != nil {
		s.t.Fatal(err)
	}
	st, err := l.State()
	if err != nil {
		s.t.Fatal(err)
	}
	return st
}

// events returns the root events of type typ, in log order.
func (s *sandbox) events(typ string) []model.Event {
	s.t.Helper()
	data, err := os.ReadFile(filepath.Join(s.r.StateDir, "events.jsonl"))
	if err != nil {
		s.t.Fatal(err)
	}
	var out []model.Event
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var ev model.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			s.t.Fatal(err)
		}
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

// record appends an event as another command would.
func (s *sandbox) record(subj model.Subject, p model.Payload) {
	s.t.Helper()
	l, err := ledger.Open(s.r.StateDir)
	if err != nil {
		s.t.Fatal(err)
	}
	ev := model.MustNew(subj, p)
	ev.Actor = "tester"
	if _, err := rules.Commit(l, ev, policy.Default()); err != nil {
		s.t.Fatal(err)
	}
}

// importPython records raw as the legacy writer's record of subj.
func (s *sandbox) importPython(kind, name string, raw any) {
	s.t.Helper()
	l, err := ledger.Open(s.r.StateDir)
	if err != nil {
		s.t.Fatal(err)
	}
	data, _ := json.Marshal(raw)
	subj := model.TrainSubject(name)
	if kind == model.ImportUnit {
		subj = model.UnitSubject(name)
	}
	ev := model.MustNew(subj, model.ImportRecord{Kind: kind, Name: name, Record: data})
	ev.Actor = model.ActorImport
	if _, err := rules.Commit(l, ev, policy.Default()); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sandbox) policy(yaml string) {
	s.t.Helper()
	s.r.WriteFile(s.r.Root, policy.Path, yaml)
}

// gitSync is the fake upstream sync: it runs the resolved command's git
// merge in dir (the commands in these tests are `git merge` lines).
func (s *sandbox) gitSync(dir string, sync upstream.Sync) (proc.Result, error) {
	args := strings.Fields(sync.Cmd)
	if len(args) == 0 || args[0] != "git" {
		return proc.Result{Code: 127}, nil
	}
	cmd := exec.Command("git", append([]string{"-C", dir}, args[1:]...)...)
	cmd.Env = s.r.Env()
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return proc.Result{Code: ee.ExitCode()}, nil
	}
	return proc.Result{}, err
}

// upstreamBranch creates branch "upstream" off main with files.
func (s *sandbox) upstreamBranch(files map[string]string) string {
	s.t.Helper()
	wt := s.r.AddWorktree("_upstream", "upstream", "main")
	head := s.r.Commit(wt, files, "chore: upstream snapshot")
	s.r.Git("worktree", "remove", "--force", wt)
	return head
}

func (s *sandbox) unitDir(name string) string { return filepath.Join(s.r.WorktreeBase(), name) }

func exists(p string) bool { _, err := os.Stat(p); return err == nil }
