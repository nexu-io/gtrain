package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// The public command set includes the `ls` alias.
var surface = map[string]struct {
	group    string
	readOnly bool
}{
	"start": {GroupTrain, false}, "seal": {GroupTrain, false}, "unseal": {GroupTrain, false},
	"restack": {GroupTrain, false}, "status": {GroupTrain, true},
	"contract": {GroupBase, false}, "sync": {GroupBase, false},
	"spawn": {GroupUnit, false}, "adopt": {GroupUnit, false}, "run": {GroupUnit, false},
	"join": {GroupCollab, false}, "who": {GroupCollab, true}, "note": {GroupCollab, false},
	"check": {GroupGate, false}, "review": {GroupGate, false}, "coupling": {GroupGate, false}, "board": {GroupGate, false},
	"drop": {GroupTrouble, false}, "bisect": {GroupTrouble, false},
	"dispatch": {GroupDelivery, false}, "ci": {GroupDelivery, false}, "pr": {GroupDelivery, false}, "land": {GroupDelivery, false},
	"verdict": {GroupVerdict, true}, "log": {GroupLedger, true}, "stats": {GroupLedger, true}, "replay": {GroupLedger, true},
	"admit": {GroupCase, false}, "policy": {GroupPolicy, true},
}

func TestCommandSurface(t *testing.T) {
	if len(Commands()) < len(surface) {
		t.Fatalf("%d commands registered, want %d", len(Commands()), len(surface))
	}
	for name, want := range surface {
		c := Lookup(name)
		if c == nil {
			t.Errorf("command %s missing", name)
			continue
		}
		if c.Group != want.group || c.ReadOnly != want.readOnly {
			t.Errorf("%s: group %s read-only %v, want %s %v", name, c.Group, c.ReadOnly, want.group, want.readOnly)
		}
	}
	if Lookup("ls") != Lookup("status") {
		t.Error("ls is not an alias of status")
	}
}

// testCommands registers commands used only by these tests.
var probe struct {
	ctx *Ctx
	run func(*Ctx) error
}

func init() {
	register(Command{Name: "x-write", Group: GroupGate, Summary: "test",
		Spec: Spec{Positionals: []Positional{{Name: "unit", Nargs: Opt}}},
		Run:  func(c *Ctx) error { probe.ctx = c; return probe.run(c) }})
	register(Command{Name: "x-read", Group: GroupLedger, ReadOnly: true, Summary: "test",
		Spec: Spec{Positionals: []Positional{{Name: "unit", Nargs: Opt}}},
		Run:  func(c *Ctx) error { probe.ctx = c; return probe.run(c) }})
	register(Command{Name: "x-stub", Group: GroupGate, Summary: "test", Run: notImplemented})
}

type result struct {
	code           int
	stdout, stderr string
}

func run(t *testing.T, r *testutil.Repo, dir string, fn func(*Ctx) error, args ...string) result {
	t.Helper()
	probe.run = fn
	if fn == nil {
		probe.run = func(*Ctx) error { return nil }
	}
	var out, errb bytes.Buffer
	code := Main(Options{Prog: "gtrain", Env: r.Env(), Dir: dir, Stdout: &out, Stderr: &errb, Sink: &sink.Fake{}}, args)
	return result{code, out.String(), errb.String()}
}

func TestStubsAndUsageExit64(t *testing.T) {
	r := testutil.NewRepo(t)
	for _, args := range [][]string{{"x-stub"}, {"nope"}, {}, {"policy", "lint"}, {"--as", "agent:bad", "x-read"}} {
		res := run(t, r, r.Root, nil, args...)
		if res.code != model.ExitUsage {
			t.Errorf("%v: exit %d (%s)", args, res.code, res.stderr)
		}
	}
	if res := run(t, r, r.Root, nil, "x-stub"); !strings.Contains(res.stderr, "gtrain error: x-stub: not implemented yet") {
		t.Errorf("stub message: %q", res.stderr)
	}
	if res := run(t, r, r.Root, nil, "--help"); res.code != 0 || !strings.Contains(res.stdout, "status (ls)") {
		t.Errorf("help: %d %q", res.code, res.stdout)
	}
	if res := run(t, r, r.Root, func(*Ctx) error { return Failf("boom") }, "x-write"); res.code != 1 || res.stderr != "gtrain error: boom\n" {
		t.Errorf("fail: %+v", res)
	}
	if res := run(t, r, r.Root, func(*Ctx) error { return Exit(2) }, "x-write"); res.code != 2 || res.stderr != "" {
		t.Errorf("exit 2: %+v", res)
	}
}

func TestContextResolution(t *testing.T) {
	r := testutil.NewRepo(t)
	wt := r.AddWorktree("u1", "unit/u1", "main")
	res := run(t, r, t.TempDir(), nil, "-C", r.Name, "-T", "0.7.16", "x-read", "--as", "agent:codex-abcd1234", "--json")
	if res.code != 0 {
		t.Fatalf("%+v", res)
	}
	c := probe.ctx
	if c.Repo.Main != r.Root || c.Repo.Top != r.Root || c.Repo.Name != r.Name || c.Ledger.Dir != r.StateDir {
		t.Fatalf("repo: %+v ledger %s", c.Repo, c.Ledger.Dir)
	}
	if c.Session != "0.7.16" || !c.JSON || c.Identity.Label != "agent:codex-abcd1234" || c.Prog != "gtrain" {
		t.Fatalf("ctx: session=%q json=%v id=%+v", c.Session, c.JSON, c.Identity)
	}
	if !strings.Contains(strings.Join(c.Env, "\n"), "TRAIN_NAME=0.7.16") {
		t.Fatal("-T is not exported to children")
	}
	if c.WorktreeBase() != r.WorktreeBase() {
		t.Fatalf("worktree base %s want %s", c.WorktreeBase(), r.WorktreeBase())
	}
	if res := run(t, r, wt, nil, "x-read"); res.code != 0 || probe.ctx.Repo.Top != wt || probe.ctx.Repo.Main != r.Root {
		t.Fatalf("from worktree: %+v %+v", res, probe.ctx.Repo)
	}
	if res := run(t, r, t.TempDir(), nil, "x-read"); res.code != 1 || !strings.Contains(res.stderr, "not inside a git repository") {
		t.Fatalf("outside: %+v", res)
	}
	if res := run(t, r, r.Root, nil, "-C", "nope", "x-read"); res.code != 1 || !strings.Contains(res.stderr, "not found: nope") {
		t.Fatalf("bad -C: %+v", res)
	}
}

func commitAs(t *testing.T, c *Ctx, actor string, subj model.Subject, p model.Payload) {
	t.Helper()
	ev := model.MustNew(subj, p)
	ev.Actor = actor
	if _, err := c.Commit(ev); err != nil {
		t.Fatal(err)
	}
}

func TestWritesGoThroughRulesAndReadOnlyCannotWrite(t *testing.T) {
	r := testutil.NewRepo(t)
	res := run(t, r, r.Root, func(c *Ctx) error {
		ev := model.MustNew(model.TrainSubject("train/0.7.16"), model.TrainStarted{Base: "origin/main", BaseSHA: r.RevParse("HEAD"), Activate: true})
		cm, err := c.Commit(ev)
		if err != nil {
			return err
		}
		if cm.Events[0].Actor != model.ActorUnidentified || cm.Events[0].Rules == 0 {
			return Failf("event %+v", cm.Events[0])
		}
		st, _ := c.State()
		t1, err := c.ResolveTrain(st, "")
		if err != nil || t1.Branch != "train/0.7.16" {
			return Failf("resolve: %v", err)
		}
		if _, err := c.ResolveTrain(st, "0.2"); err == nil {
			return Failf("unknown train resolved")
		}
		return c.RequireGo(model.TrainSubject(t1.Branch), t1.Owner)
	}, "x-write")
	if res.code != 0 {
		t.Fatalf("%+v", res)
	}
	res = run(t, r, r.Root, func(c *Ctx) error {
		_, err := c.Commit(model.MustNew(model.TrainSubject("train/0.7.16"), model.TrainSealed{}))
		return err
	}, "x-read")
	if res.code != 1 || !strings.Contains(res.stderr, "read-only") {
		t.Fatalf("read-only write: %+v", res)
	}
	res = run(t, r, r.Root, func(c *Ctx) error {
		return c.RequireGo(model.UnitSubject("u1"), state.OwnerPython)
	}, "x-write")
	if res.code != model.ExitUsage || !strings.Contains(res.stderr, "managed by legacy state") {
		t.Fatalf("python refusal: %+v", res)
	}
}

func TestNotesBanner(t *testing.T) {
	r := testutil.NewRepo(t)
	wt := r.AddWorktree("u1", "unit/u1", "main")
	const reviewer = "agent:claude-11112222"
	res := run(t, r, r.Root, func(c *Ctx) error {
		commitAs(t, c, "agent:codex-abcd1234", model.UnitSubject("u1"), model.UnitCreated{Branch: "unit/u1", Worktree: wt})
		commitAs(t, c, reviewer, model.UnitSubject("u1"), model.NotePosted{NoteID: 1, Text: "fix the nil map"})
		return nil
	}, "x-write")
	if res.code != 0 {
		t.Fatalf("%+v", res)
	}
	seen := func() *state.NoteSeen {
		l := probe.ctx.Ledger
		st, err := l.State()
		if err != nil {
			t.Fatal(err)
		}
		return st.Units["u1"].Notes[0].Seen
	}
	// Elsewhere and unidentified: not shown.
	if res := run(t, r, r.Root, nil, "x-write"); strings.Contains(res.stderr, "[note") {
		t.Fatalf("note shown outside the unit: %q", res.stderr)
	}
	// Read-only from the unit worktree: shown, not recorded.
	res = run(t, r, wt, nil, "x-read")
	if !strings.Contains(res.stderr, "[note on unit 'u1' from "+reviewer+"] fix the nil map") || seen() != nil {
		t.Fatalf("read-only banner: %q seen=%v", res.stderr, seen())
	}
	// Write command naming the unit: shown and marked seen at the unit HEAD.
	res = run(t, r, r.Root, nil, "x-write", "u1", "--as", "agent:codex-abcd1234")
	if !strings.Contains(res.stderr, "gtrain note u1 \"<reply>\" --as <you>") || seen() == nil || seen().Head != r.RevParse("HEAD") {
		t.Fatalf("write banner: %q seen=%+v", res.stderr, seen())
	}
	// The author does not see their own note; HEAD moving closes it as handled.
	if res := run(t, r, wt, nil, "x-read", "--as", reviewer); strings.Contains(res.stderr, "[note") {
		t.Fatalf("author saw own note: %q", res.stderr)
	}
	r.Commit(wt, map[string]string{"fix.txt": "x"}, "fix: handle the nil map")
	run(t, r, r.Root, nil, "x-write", "u1")
	st, _ := probe.ctx.Ledger.State()
	if n := st.Units["u1"].Notes[0]; n.Closed == nil || n.Closed.Reason != model.NoteHandled {
		t.Fatalf("note not handled: %+v", n)
	}
}

func TestRemedyQuoting(t *testing.T) {
	c := &Ctx{Prog: "gtrain"}
	if got := c.Remedy("note", "u1", "it's done"); got != `gtrain note u1 'it'\''s done'` {
		t.Fatal(got)
	}
}
