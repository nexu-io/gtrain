package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/adapter/upstream"
	"github.com/nexu-io/gtrain/internal/admission"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/modelcfg"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

// Repo is the repository an invocation runs against.
type Repo struct {
	Start  string // directory resolution started from (-C or the cwd)
	Top    string // top of the worktree the command runs in (invocation_top)
	Main   string // main checkout (first `git worktree list` entry)
	Common string // git common dir
	Name   string // basename of Main
}

// Ctx is one invocation.
type Ctx struct {
	Prog     string // basename of argv[0]: remedies print `<Prog> …`
	Cmd      *Command
	Args     *Args
	Env      []string // child environment: tool PATH, TRAIN_NAME from -T
	Dir      string
	Home     string
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	Context  context.Context
	Now      func() time.Time
	JSON     bool
	Identity model.Identity
	Session  string // TRAIN_NAME (after -T), the session-bound train; "" if unset

	Repo   Repo
	Ledger *ledger.Ledger
	Judge  judge.Judge

	opts      Options
	policy    *policy.Policy
	models    *modelcfg.Config
	unitCheck *unitCheckHook // set when `run` checks its worker's commits
	forge     forge.Forge
	sink      sink.Sink
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (c *Ctx) openRepo(hint string) error {
	start := c.Dir
	if hint != "" {
		p := hint
		if p == "~" || strings.HasPrefix(p, "~/") {
			p = filepath.Join(c.Home, p[1:])
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(c.Dir, p)
		}
		switch alt := filepath.Join(c.Home, "code", hint); {
		case exists(p):
			start = p
		case exists(alt):
			start = alt
		default:
			return Failf("repository path or ~/code/<repo> not found: %s", hint)
		}
	}
	if r, err := filepath.EvalSymlinks(start); err == nil {
		start = r
	}
	g := gitx.New(start, c.Env)
	common, err := g.CommonDir()
	if err != nil {
		return Failf("not inside a git repository: %s", start)
	}
	top, err := g.TopLevel()
	if err != nil {
		return Failf("not inside a git repository: %s", start)
	}
	wts, err := gitx.New(top, c.Env).WorktreeList()
	if err != nil || len(wts) == 0 {
		return Failf("cannot list worktrees of %s: %v", top, err)
	}
	c.Repo = Repo{Start: start, Top: top, Main: wts[0].Path, Common: common, Name: filepath.Base(wts[0].Path)}
	dir, err := ledger.StateDir(top, c.Env)
	if err != nil {
		return err
	}
	if c.Ledger, err = ledger.Open(dir); err != nil {
		return err
	}
	c.Ledger.Now = c.Now
	return nil
}

// Git runs git in the main checkout.
func (c *Ctx) Git() *gitx.Git { return c.GitAt(c.Repo.Main) }

// GitAt runs git in dir, canceled with the invocation.
func (c *Ctx) GitAt(dir string) *gitx.Git {
	g := gitx.New(dir, c.Env)
	g.Ctx = c.Context
	return g
}

// WorktreeBase is ~/code/.worktree/<repo>.
func (c *Ctx) WorktreeBase() string { return filepath.Join(c.Home, "code", ".worktree", c.Repo.Name) }

// Policy loads .train/policy of the main checkout once (unknown keys are
// warnings here; `policy check` loads strictly itself).
func (c *Ctx) Policy() (*policy.Policy, error) {
	if c.policy != nil {
		return c.policy, nil
	}
	p, err := policy.Load(c.Repo.Main, c.Ledger.Dir, false)
	if err != nil {
		return nil, err
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(c.Stderr, "  warning: %s\n", w)
	}
	c.policy = p
	return p, nil
}

// Models loads the model configuration once (modelcfg: $GTRAIN_MODELS,
// else ~/.config/gtrain/models.yaml, with agent-role fallbacks).
func (c *Ctx) Models() (*modelcfg.Config, error) {
	if c.models != nil {
		return c.models, nil
	}
	m, err := modelcfg.Load(c.Env)
	if err != nil {
		return nil, Failf("%v", err)
	}
	c.models = m
	return m, nil
}

// State returns the current projection without taking the lock.
func (c *Ctx) State() (*state.State, error) { return loadState(c) }

// Commit appends ev through the rules layer (with derived events) and
// forwards it to the sinks. An empty Actor becomes the caller's identity.
func (c *Ctx) Commit(ev model.Event) (*ledger.Commit, error) {
	return c.commit(func(l *ledger.Ledger, pol *policy.Policy) (*ledger.Commit, error) {
		if ev.Actor == "" {
			ev.Actor = c.Identity.Actor()
		}
		return rules.Commit(l, ev, pol)
	})
}

// CommitAll appends several root events atomically.
func (c *Ctx) CommitAll(evs []model.Event) (*ledger.Commit, error) {
	return c.commit(func(l *ledger.Ledger, pol *policy.Policy) (*ledger.Commit, error) {
		for i := range evs {
			if evs[i].Actor == "" {
				evs[i].Actor = c.Identity.Actor()
			}
		}
		return rules.CommitAll(l, evs, pol)
	})
}

// Update is a read-modify-write under the writer lock (rules.Update).
func (c *Ctx) Update(fn func(*state.State) (*model.Event, error)) (*ledger.Commit, error) {
	return c.commit(func(l *ledger.Ledger, pol *policy.Policy) (*ledger.Commit, error) {
		return rules.Update(l, pol, func(st *state.State) (*model.Event, error) {
			ev, err := fn(st)
			if ev != nil && ev.Actor == "" {
				ev.Actor = c.Identity.Actor()
			}
			return ev, err
		})
	})
}

// RecordOverride records an override of verdict v (rules.RecordOverride).
func (c *Ctx) RecordOverride(v judge.Verdict, reason string) (*ledger.Commit, error) {
	return c.commit(func(l *ledger.Ledger, pol *policy.Policy) (*ledger.Commit, error) {
		return rules.RecordOverride(l, pol, c.Identity, v, reason)
	})
}

func (c *Ctx) commit(fn func(*ledger.Ledger, *policy.Policy) (*ledger.Commit, error)) (*ledger.Commit, error) {
	if c.Cmd != nil && c.Cmd.ReadOnly {
		return nil, fmt.Errorf("%s is read-only and must not write events", c.Cmd.Name)
	}
	pol, err := c.Policy()
	if err != nil {
		return nil, err
	}
	cm, err := fn(c.Ledger, pol)
	if err != nil {
		return nil, err
	}
	if cm.Written {
		c.emit(cm.Events)
	}
	return cm, nil
}

// emit forwards events to the sinks; failures are warnings only.
func (c *Ctx) emit(evs []model.Event) {
	s, err := c.Sink()
	if err == nil {
		err = s.Emit(evs)
	}
	if err != nil {
		fmt.Fprintf(c.Stderr, "  warning: event sink: %v\n", err)
	}
}

// Sink returns the configured event sinks.
func (c *Ctx) Sink() (sink.Sink, error) {
	if c.opts.Sink != nil {
		return c.opts.Sink, nil
	}
	if c.sink == nil {
		pol, err := c.Policy()
		if err != nil {
			return nil, err
		}
		if c.sink, err = sink.New(pol.Sinks, c.Ledger.Dir, c.Env); err != nil {
			return nil, err
		}
	}
	return c.sink, nil
}

// Forge returns the code host of the repository's remote.
func (c *Ctx) Forge() (forge.Forge, error) {
	if c.opts.Forge != nil {
		return c.opts.Forge, nil
	}
	if c.forge == nil {
		pol, err := c.Policy()
		if err != nil {
			return nil, err
		}
		url, err := c.Git().RemoteURL(pol.Forge.Remote)
		if err != nil {
			return nil, err
		}
		repo, err := forge.Route(pol.Forge.Remote, url, pol.Forge, c.Env)
		if err != nil {
			return nil, err
		}
		if c.forge, err = forge.New(repo, pol.Forge, c.Repo.Main, c.Env); err != nil {
			return nil, err
		}
	}
	return c.forge, nil
}

// Runner returns the agent runner.
func (c *Ctx) Runner() runner.Runner {
	if c.opts.Runner != nil {
		return c.opts.Runner
	}
	return runner.New(c.Env)
}

// Syncer returns the upstream sync runner.
func (c *Ctx) Syncer() upstream.Syncer {
	if c.opts.Syncer != nil {
		return c.opts.Syncer
	}
	return upstream.New()
}

// Plan returns the check plan of the checkout at dir for files: detected
// steps merged with that checkout's .train/policy and resolved (only the
// steps whose conditions hold, with their final def_hash), so `check` and
// the judge see the same steps.
func (c *Ctx) Plan(dir string, files []string, level string) ([]plan.Step, error) {
	if c.opts.Plan != nil {
		return c.opts.Plan(dir, files, level)
	}
	pol, err := policy.Load(dir, c.Ledger.Dir, false)
	if err != nil {
		return nil, err
	}
	// The judge plans an exported commit (no .git): refs are the
	// repository's, shared by every worktree of it.
	refs := c.Repo.Top
	if refs == "" {
		refs = dir
	}
	return plan.BuildAt(dir, refs, files, level, pol)
}

// Verdict gathers the facts for gate on subj and asks the judge.
func (c *Ctx) Verdict(gate judge.Gate, subj model.Subject) (judge.Verdict, error) {
	return c.VerdictOn(gate, subj, "")
}

// VerdictOn is Verdict for a unit gate about train (board --train): the
// unit is judged against that train rather than its own target. Added at
// integration.
func (c *Ctx) VerdictOn(gate judge.Gate, subj model.Subject, train string) (judge.Verdict, error) {
	st, err := c.State()
	if err != nil {
		return judge.Verdict{}, err
	}
	pol, err := c.Policy()
	if err != nil {
		return judge.Verdict{}, err
	}
	var f forge.Forge
	if gate == judge.GateDispatch || gate == judge.GateMerge {
		f, _ = c.Forge() // unavailable forge → facts unknown → UNKNOWN
	}
	in, err := admission.Input(c.Context, admission.Deps{
		State: st, Receipts: c.Ledger.Receipts(), Policy: pol, Git: c.Git(), Forge: f, Plan: c.Plan, Prog: c.Prog, Train: train,
	}, gate, subj)
	if err != nil {
		return judge.Verdict{}, err
	}
	return c.Judge.Evaluate(in), nil
}

// ResolveTrain resolves explicit → TRAIN_NAME → active_train, accepting a
// name with or without the "train/" prefix.
func (c *Ctx) ResolveTrain(st *state.State, explicit string) (*state.Train, error) {
	name := explicit
	if name == "" {
		name = c.Session
	}
	if name == "" {
		name = st.ActiveTrain
	}
	if name == "" {
		return nil, Failf("no active train. Start the shared rolling train with: %s start", c.Prog)
	}
	t := st.Train(name)
	if t == nil {
		return nil, Failf("train '%s' not found in state", name)
	}
	return t, nil
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if r, err := filepath.EvalSymlinks(a); err == nil {
		a = r
	}
	if r, err := filepath.EvalSymlinks(b); err == nil {
		b = r
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// UnitHere is the unit whose worktree the command runs in, or nil.
func (c *Ctx) UnitHere(st *state.State) *state.Unit {
	for _, name := range st.UnitNames() {
		if u := st.Units[name]; samePath(u.Worktree, c.Repo.Top) {
			return u
		}
	}
	return nil
}

// RequireGo refuses write commands on legacy-managed objects (exit 64).
func (c *Ctx) RequireGo(subj model.Subject, owner string) error {
	if owner != state.OwnerPython {
		return nil
	}
	return Refusef("%s %s is managed by legacy state (imported from state.json); use the original writer for changes", subj.Kind, subj.Name)
}

// PrintJSON writes v as indented JSON to stdout.
func (c *Ctx) PrintJSON(v any) error {
	enc := json.NewEncoder(c.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// Printf writes to stdout; Eprintf to stderr.
func (c *Ctx) Printf(format string, args ...any)  { fmt.Fprintf(c.Stdout, format, args...) }
func (c *Ctx) Eprintf(format string, args ...any) { fmt.Fprintf(c.Stderr, format, args...) }

// Remedy formats a runnable command line: "<prog> arg …", shell-quoting
// arguments that need it.
func (c *Ctx) Remedy(args ...string) string {
	parts := []string{c.Prog}
	for _, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"$`\\|&;<>()*?[]#~!{}") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, " ")
}
