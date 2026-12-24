package assembly

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Env is what the assembly commands use from one invocation. internal/cli
// builds it from its Ctx; tests may build it directly.
type Env struct {
	Prog         string   // program name for the commands printed in messages
	Main         string   // main checkout
	Dir          string   // the caller's working directory
	WorktreeBase string   // ~/code/.worktree/<repo>
	LogsDir      string   // <state dir>/logs/go
	Env          []string // child environment
	Context      context.Context
	Out, Err     io.Writer
	Now          func() time.Time
	Policy       *policy.Policy
	// SlotDir holds the machine-wide slot locks of check steps; "" is the
	// directory every check uses (bisect).
	SlotDir string
	// Receipts is the receipt store bisect reads: what a train check left
	// on the head, and passes on unchanged inputs. nil: nothing is known.
	Receipts *ledger.Receipts

	// Git returns a git runner in dir.
	Git func(dir string) *gitx.Git
	// State reads the current projection without the lock.
	State func() (*state.State, error)
	// Commit and CommitAll append root events through the rules layer and
	// return them as written.
	Commit    func(model.Event) (model.Event, error)
	CommitAll func([]model.Event) ([]model.Event, error)
	// Verdict asks the judge for gate on subject; for a unit gate, train is
	// the train the unit is judged against (the one it boards).
	Verdict func(gate judge.Gate, subj model.Subject, train string) (judge.Verdict, error)
	// Override records override.recorded for v and returns its event id.
	Override func(v judge.Verdict, reason string) (string, error)
	// RequireGo refuses legacy-managed trains and units.
	RequireGo func(subj model.Subject, owner string) error
	// Remedy formats a runnable command line "<prog> args…".
	Remedy func(args ...string) string
	// Plan returns the merged check plan of the checkout at dir (bisect).
	Plan func(dir string, files []string, level string) ([]plan.Step, error)
	// BoardRules are the lifecycle rules a board must pass besides the
	// judge (fix-only, train capacity, sensitive units riding alone),
	// asked before any git change with the units in boarding order. nil:
	// none are wired.
	BoardRules func(st *state.State, t *state.Train, units []string) error
}

// Error ends a command with an exit code; Msg (when set) is printed by the
// caller as "<prog> error: <msg>".
type Error struct {
	Code int
	Msg  string
}

func (e *Error) Error() string {
	if e.Msg == "" {
		return fmt.Sprintf("exit %d", e.Code)
	}
	return e.Msg
}

// Failf reports an operation failure (exit 1).
func Failf(format string, args ...any) error {
	return &Error{model.ExitFail, fmt.Sprintf(format, args...)}
}

// exit ends the command with code after it printed its own output.
func exit(code int) error { return &Error{Code: code} }

// AsError reports the exit code and message of an assembly error.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

func (e *Env) printf(format string, args ...any)  { fmt.Fprintf(e.Out, format, args...) }
func (e *Env) eprintf(format string, args ...any) { fmt.Fprintf(e.Err, format, args...) }

func (e *Env) git() *gitx.Git { return e.Git(e.Main) }

func (e *Env) now() string { return model.PyTime(model.FormatTime(e.Now())) }

func (e *Env) ctx() context.Context {
	if e.Context == nil {
		return context.Background()
	}
	return e.Context
}

// short is a compact commit ID: the first 10 characters, "-" when empty.
func short(sha string) string {
	if sha == "" {
		return "-"
	}
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func shorts(shas []string) string {
	out := make([]string, len(shas))
	for i, s := range shas {
		out[i] = short(s)
	}
	return strings.Join(out, ",")
}

// slug is the train branch without "train/", slashes made dashes.
func slug(branch string) string {
	return strings.ReplaceAll(strings.TrimPrefix(branch, "train/"), "/", "-")
}

func shortTrain(branch string) string { return strings.TrimPrefix(branch, "train/") }

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (e *Env) boardWorktree(branch string) string {
	return filepath.Join(e.WorktreeBase, "_board-"+slug(branch))
}

func (e *Env) replayWorktree(branch string) string {
	return filepath.Join(e.WorktreeBase, "_replay-"+slug(branch))
}

// lockReason marks a worktree as owned by this process, so another process can tell a live owner
// from a leftover.
func lockReason() string { return fmt.Sprintf("train pid %d", os.Getpid()) }

var lockPID = regexp.MustCompile(`^train pid (\d+)$`)

// liveOwner returns the pid of the live process that locked wt, or 0.
func (e *Env) liveOwner(wt string) int {
	list, err := e.git().WorktreeList()
	if err != nil {
		return 0
	}
	for _, w := range list {
		if !samePath(w.Path, wt) || !w.Locked {
			continue
		}
		m := lockPID.FindStringSubmatch(w.Reason)
		if m == nil {
			return 0
		}
		pid, _ := strconv.Atoi(m[1])
		if pid != os.Getpid() && pidAlive(pid) {
			return pid
		}
	}
	return 0
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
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

// inside reports whether dir is wt or below it.
func inside(dir, wt string) bool {
	if dir == "" || wt == "" {
		return false
	}
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	if r, err := filepath.EvalSymlinks(wt); err == nil {
		wt = r
	}
	dir, wt = filepath.Clean(dir), filepath.Clean(wt)
	return dir == wt || strings.HasPrefix(dir, wt+string(filepath.Separator))
}

// gitMsg is the message of a git error without the command prefix.
func gitMsg(err error) string {
	var ge *gitx.Error
	if errors.As(err, &ge) {
		msg := strings.TrimSpace(ge.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(ge.Stdout)
		}
		return msg
	}
	return err.Error()
}

// cherryPickInProgress reports a cherry-pick (or its sequencer) in wt.
func cherryPickInProgress(g *gitx.Git) bool {
	for _, name := range []string{"CHERRY_PICK_HEAD", "sequencer"} {
		p, err := g.GitPath(name)
		if err == nil && exists(p) {
			return true
		}
	}
	return false
}

// refuseWhileSyncing blocks edits during an active sync.
func (e *Env) refuseWhileSyncing(t *state.Train) error {
	if p := t.PendingSync; p != nil {
		return Failf("an upstream sync is open on %s in %s; finish it with `%s sync --continue` or leave it out with `%s sync --abort`",
			t.Branch, p.Worktree, e.Prog, e.Prog)
	}
	return nil
}

// stackChain: the train and the unlanded trains it is
// stacked on, nearest first.
func stackChain(st *state.State, t *state.Train) []*state.Train {
	chain := []*state.Train{t}
	seen := map[string]bool{t.Branch: true}
	for cur := t; cur.ParentTrain != ""; {
		p := st.Train(cur.ParentTrain)
		if p == nil || p.Closed() || seen[p.Branch] {
			break
		}
		chain = append(chain, p)
		seen[p.Branch] = true
		cur = p
	}
	return chain
}

// collecting: neither closed (landed/retired) nor sealed.
func collecting(st *state.State) []*state.Train {
	var out []*state.Train
	for _, name := range st.TrainNames() {
		if t := st.Trains[name]; !t.Closed() && !t.Sealed() {
			out = append(out, t)
		}
	}
	return out
}

func (e *Env) train(st *state.State, branch string) (*state.Train, error) {
	t := st.Train(branch)
	if t == nil {
		return nil, Failf("train '%s' not found in state", branch)
	}
	if err := e.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
		return nil, err
	}
	return t, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
