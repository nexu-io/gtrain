// Package lifecycle implements start, seal, unseal, contract, sync, spawn,
// adopt, run, join and note on top of the rules layer.
//
// The services see one invocation through Env, which the cli package fills
// from its Ctx: every write goes through Env.Commit / CommitAll / Update
// (rules.Commit), git through gitx, subprocesses through the adapters.
package lifecycle

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/adapter/upstream"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/modelcfg"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Env is one invocation as the lifecycle services see it.
type Env struct {
	Prog     string // program name: remedies print `<Prog> …`
	Dir      string // working directory
	Main     string // main checkout
	Base     string // worktree base ~/code/.worktree/<repo>
	LogsDir  string // <state dir>/logs/go
	Identity model.Identity
	Session  string // TRAIN_NAME
	Context  context.Context
	ProcEnv  []string // child environment
	Now      func() time.Time
	Out      io.Writer
	Err      io.Writer // notices that are not the command's result

	State        func() (*state.State, error)
	Commit       func(model.Event) (*ledger.Commit, error)
	CommitAll    func([]model.Event) (*ledger.Commit, error)
	Update       func(func(*state.State) (*model.Event, error)) (*ledger.Commit, error)
	Policy       func() (*policy.Policy, error)
	ResolveTrain func(st *state.State, explicit string) (*state.Train, error)
	RequireGo    func(subj model.Subject, owner string) error
	UnitHere     func(st *state.State) *state.Unit
	Syncer       upstream.Syncer
	Runner       runner.Runner
	// Models is the model configuration; nil loads it from ProcEnv.
	Models func() (*modelcfg.Config, error)
}

// models is the model configuration.
func (e *Env) models() (*modelcfg.Config, error) {
	if e.Models != nil {
		return e.Models()
	}
	return modelcfg.Load(e.ProcEnv)
}

// scouting tells the scouting-tier reviewers, which never sign off; nil
// when the model configuration does not load (resolving a model reports
// that).
func (e *Env) scouting() func(string) bool {
	mc, err := e.models()
	if err != nil {
		return nil
	}
	return mc.IsScouting
}

// Failure ends a command with Code and, when set, Msg (printed as
// "<prog> error: <msg>"). The cli package maps it to its exit error.
type Failure struct {
	Code int
	Msg  string
}

func (f *Failure) Error() string {
	if f.Msg == "" {
		return fmt.Sprintf("exit %d", f.Code)
	}
	return f.Msg
}

// fail is an operation failure (exit 1).
func fail(format string, args ...any) error {
	return &Failure{Code: model.ExitFail, Msg: fmt.Sprintf(format, args...)}
}

// refuse is a stop-when-unsure refusal: exit 64.
func refuse(format string, args ...any) error {
	return &Failure{Code: model.ExitUsage, Msg: fmt.Sprintf(format, args...)}
}

// exitQuiet ends with code after the command printed its own output.
func exitQuiet(code int) error { return &Failure{Code: code} }

func (e *Env) printf(format string, args ...any) { fmt.Fprintf(e.Out, format, args...) }

func (e *Env) println(s string) { fmt.Fprintln(e.Out, s) }

// git runs git in dir, canceled with the invocation.
func (e *Env) git(dir string) *gitx.Git {
	g := gitx.New(dir, e.ProcEnv)
	g.Ctx = e.Context
	return g
}

// detachedGit runs git in dir even after the invocation was canceled, for
// the bookkeeping that must follow a killed worker.
func (e *Env) detachedGit(dir string) *gitx.Git { return gitx.New(dir, e.ProcEnv) }

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// resolveSHA resolves a revision to a commit.
func (e *Env) resolveSHA(dir, ref string) (string, error) {
	sha, err := e.git(dir).RevParse(ref)
	if err != nil || sha == "" {
		return "", fail("cannot resolve git commit ref: %s", ref)
	}
	return sha, nil
}

// shortSHA is a compact commit ID: the first 10 characters, "-" when empty.
func shortSHA(sha string) string {
	if sha == "" {
		return "-"
	}
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// slug is the train branch without "train/", "/" replaced by "-".
func slug(branch string) string {
	return strings.ReplaceAll(strings.TrimPrefix(branch, "train/"), "/", "-")
}

func shortTrain(branch string) string { return strings.TrimPrefix(branch, "train/") }

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// worktreePath is <base>/<prefix><slug> (prefix "_contract-", "_sync-").
func (e *Env) worktreePath(prefix, branch string) string {
	return filepath.Join(e.Base, prefix+slug(branch))
}

// logPath returns logs/go/<label>-<YYYYmmdd-HHMMSS><ext>.
func (e *Env) logPath(label, ext string) (string, error) {
	if err := os.MkdirAll(e.LogsDir, 0o755); err != nil {
		return "", err
	}
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			return r
		}
		return '_'
	}, label)
	return filepath.Join(e.LogsDir, safe+"-"+e.now().Format("20060102-150405")+ext), nil
}

// csv splits a comma-separated flag, dropping blanks.
func csv(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// readSpec reads the unit specification: --spec-file wins; blank text is none.
func (e *Env) readSpec(spec, specFile string) (string, error) {
	if specFile != "" {
		p := e.expand(specFile)
		data, err := os.ReadFile(p)
		if err != nil {
			return "", fail("spec file not found: %s", specFile)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return strings.TrimSpace(spec), nil
}

// expand resolves ~ and paths relative to the working directory.
func (e *Env) expand(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		for _, kv := range e.ProcEnv {
			if v, ok := strings.CutPrefix(kv, "HOME="); ok {
				home = v
			}
		}
		p = filepath.Join(home, p[1:])
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.Dir, p)
	}
	return p
}

// unit resolves the unit a command acts on.
func (e *Env) unit(st *state.State, explicit string) (*state.Unit, error) {
	if explicit != "" {
		u := st.Units[explicit]
		if u == nil {
			return nil, fail("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", explicit, e.Prog, e.Prog)
		}
		return u, nil
	}
	if u := e.UnitHere(st); u != nil {
		return u, nil
	}
	return nil, fail("specify <unit> or run inside a registered unit worktree")
}

// refuseWhileSyncing blocks edits during an active sync.
func (e *Env) refuseWhileSyncing(t *state.Train) error {
	if t.PendingSync == nil {
		return nil
	}
	return fail("an upstream sync is open on %s in %s; finish it with `%s sync --continue` or leave it out with `%s sync --abort`",
		t.Branch, t.PendingSync.Worktree, e.Prog, e.Prog)
}

// trainEvent builds an event about train branch.
func trainEvent(branch string, p model.Payload) (model.Event, error) {
	return model.New(model.TrainSubject(branch), p)
}

// unitEvent builds an event about unit name.
func unitEvent(name string, p model.Payload) (model.Event, error) {
	return model.New(model.UnitSubject(name), p)
}
