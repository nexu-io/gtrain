package lifecycle

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/upstream"
	"github.com/nexu-io/gtrain/internal/admission"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

// StackActive is the value of a bare `start --stack`: stack on the session
// or active train.
const StackActive = "__ACTIVE__"

// StartOptions are the flags of `start`.
type StartOptions struct {
	Name     string
	Base     string
	Stack    string // "" when not stacking; StackActive for a bare --stack
	Force    bool
	Reason   string // required when Force bypasses a start limit
	NoSwitch bool
	NoSync   bool
	NoWindow bool          // do not bind this train to a scheduled cutoff window
	NoFetch  bool          // do not auto-fetch origin/<base> before branching
	Timeout  time.Duration // auto-sync command timeout; 0: the policy's
}

const startFetchTimeout = 15 * time.Second

var unsafeSlug = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// versionName is a train name that reads as a release number.
var versionName = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+[a-z]?([-+][0-9A-Za-z.+-]+)?$`)

// Start: create the train branch, record
// train.started (or activate an existing train), then merge the upstream
// into the empty train when the policy configures a sync command.
func Start(e *Env, o StartOptions) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	g := e.git(e.Main)
	var parent *state.Train
	baseRef, rootBase := o.Base, o.Base
	if o.Stack != "" {
		key := o.Stack
		if key == StackActive {
			key = e.Session
			if key == "" {
				key = st.ActiveTrain
			}
		}
		if key == "" {
			return fail("--stack requested but there is no active parent train")
		}
		if parent, err = e.ResolveTrain(st, key); err != nil {
			return err
		}
		if err := e.RequireGo(model.TrainSubject(parent.Branch), parent.Owner); err != nil {
			return err
		}
		baseRef = parent.Branch
		if rootBase == "" {
			rootBase = parent.Base
		}
	} else {
		if baseRef == "" {
			switch {
			case g.Verify("origin/main"):
				baseRef = "origin/main"
			default:
				baseRef = "main"
				if sym, err := g.SymbolicRef("refs/remotes/origin/HEAD"); err == nil && sym != "" {
					baseRef = sym
				}
			}
		}
		if !o.NoFetch {
			if remoteBranch, ok := strings.CutPrefix(baseRef, "origin/"); ok && remoteBranch != "" {
				if _, ferr := g.WithTimeout(startFetchTimeout).Run("fetch", "--no-tags", "origin", remoteBranch); ferr != nil {
					fmt.Fprintf(e.Err, "  warning: git fetch origin %s failed (using local %s): %v\n", remoteBranch, baseRef, ferr)
				}
			}
		}
		rootBase = baseRef
	}
	baseSHA, err := e.resolveSHA(e.Main, baseRef)
	if err != nil {
		return err
	}

	pol, err := e.Policy()
	if err != nil {
		return err
	}
	winStart, winEnd, winLabel := pol.Schedule.Window(e.now())

	branch := o.Name
	if branch != "" && !strings.HasPrefix(branch, "train/") {
		branch = "train/" + branch
	}
	if versionName.MatchString(strings.TrimPrefix(branch, "train/")) && st.Trains[branch] == nil {
		prefix := ""
		// The target trunk and the fork point decide, though the main
		// checkout (or a parent forked before the policy) may lag.
		for _, rev := range []string{rootBase, baseSHA} {
			if prefix != "" || rev == "" || !g.Verify(rev) {
				continue
			}
			if rp, err := admission.PolicyAt(g, rev); err == nil && rp.Release.Enabled() {
				prefix = rp.Release.TagPrefix
			}
		}
		if prefix == "" && pol.Release.Enabled() {
			prefix = pol.Release.TagPrefix
		}
		if prefix != "" {
			return fail("train names are not release numbers here: %s tags the release when the train lands. Start the shared rolling train without a name (`%s start`, creating `train/main-%s`).",
				prefix+"X.Y.Z", e.Prog, winLabel)
		}
	}
	if branch == "" {
		stem := "train/" + strings.Trim(unsafeSlug.ReplaceAllString(strings.TrimPrefix(rootBase, "origin/"), "-"), "-") + "-" + winLabel
		branch = stem
		for idx := 2; st.Trains[branch] != nil || g.Verify(branch); idx++ {
			branch = stem + "-" + strconv.Itoa(idx)
		}
	}

	curActive := st.ActiveTrain
	curOpen := curActive != "" && (st.Trains[curActive] == nil || !st.Trains[curActive].Closed())
	preserve := o.NoSwitch || (e.Session != "" && curOpen && curActive != branch)

	if g.Verify(branch) {
		t := st.Trains[branch]
		if t == nil {
			return fail("git branch %s already exists; choose another name", branch)
		}
		if err := e.RequireGo(model.TrainSubject(branch), t.Owner); err != nil {
			return err
		}
		head, _ := g.RevParse(branch)
		if preserve {
			e.printf("Train %s already exists (head %s); global active_train preserved at %s\n", branch, shortSHA(head), pyNone(curActive))
			return nil
		}
		ev, err := trainEvent(branch, model.TrainActivated{})
		if err != nil {
			return err
		}
		if _, err := e.Commit(ev); err != nil {
			return err
		}
		e.printf("Switched active train to existing %s (head %s)\n", branch, shortSHA(head))
		return nil
	}
	if t := st.Trains[branch]; t != nil {
		// The log retains the name even when the branch is gone.
		return fail("train %s is already in the log (%s) though its branch is gone; choose another name", branch, t.Status)
	}

	// The limits are checked before the branch exists and again under the
	// writer lock, so two sessions cannot both open a collecting train.
	limits := func(st *state.State) ([]rules.Limit, error) {
		var par *state.Train
		if parent != nil {
			if par = st.Trains[parent.Branch]; par == nil {
				return nil, fail("train '%s' not found in state", parent.Branch)
			}
		}
		l := rules.StartLimits(rules.Current, rules.StartInput{State: st, Policy: pol, Branch: branch, Parent: par, Prog: e.Prog})
		if len(l) > 0 {
			if !o.Force {
				return nil, fail("%s", l[0].Reason)
			}
			if strings.TrimSpace(o.Reason) == "" {
				return nil, refuse("--force past %s needs --reason \"<why>\" (do not open parallel feature trains for normal work)", strings.Join(rules.LimitIDs(l), ", "))
			}
		}
		return l, nil
	}
	if _, err := limits(st); err != nil {
		return err
	}
	if err := g.BranchCreate(branch, baseSHA); err != nil {
		return err
	}
	if _, err := e.Update(func(st *state.State) (*model.Event, error) {
		if st.Trains[branch] != nil {
			return nil, fail("train %s was started meanwhile; choose another name", branch)
		}
		l, err := limits(st)
		if err != nil {
			return nil, err
		}
		p := model.TrainStarted{Base: rootBase, BaseSHA: baseSHA, Activate: !preserve}
		if !o.NoWindow && pol.Schedule.IsEnabled() && !winEnd.IsZero() {
			p.WindowStart = winStart.Format(time.RFC3339)
			p.WindowEnd = winEnd.Format(time.RFC3339)
		}
		if parent != nil {
			p.ParentTrain = parent.Branch
		}
		if len(l) > 0 {
			p.Forced = rules.LimitIDs(l)
			p.ForceReason = strings.TrimSpace(o.Reason)
		}
		ev, err := trainEvent(branch, p)
		return &ev, err
	}); err != nil {
		_ = g.BranchDelete(branch, true)
		return err
	}

	winTag := ""
	if !o.NoWindow && pol.Schedule.IsEnabled() && !winEnd.IsZero() {
		winTag = fmt.Sprintf(" [window %s-%s]", winStart.Format("15:04"), winEnd.Format("15:04"))
	}
	if parent != nil {
		e.printf("Started train: %s (stacked on %s, target base %s)%s\n", branch, parent.Branch, rootBase, winTag)
	} else {
		e.printf("Started train: %s (base %s @ %s)%s\n", branch, rootBase, shortSHA(baseSHA), winTag)
	}
	if preserve && curActive != "" {
		s := shortTrain(branch)
		e.printf("Global active_train preserved at %s. Bind this session via `export TRAIN_NAME=%s` or `%s -T %s ...`\n", curActive, s, e.Prog, s)
	}
	if !o.NoSync {
		if err := e.autoSync(branch, o.Timeout); err != nil {
			if f, ok := err.(*Failure); ok && f.Msg == "" {
				// the sync printed why it left the train unchanged
			} else {
				e.printf("Upstream sync skipped: %s\n", err)
			}
		}
	}
	e.printf("Next: spawn isolated domain units via `%s spawn <unit> --scope <module>`\n", e.Prog)
	return nil
}

// autoSync merges the configured upstream into a train `start` just
// created; nothing configured is not an error.
func (e *Env) autoSync(branch string, timeout time.Duration) error {
	pol, err := e.Policy()
	if err != nil {
		return err
	}
	s, err := upstream.Resolve(pol.Upstream, upstream.Override{Timeout: timeout})
	if err == upstream.ErrNotConfigured {
		return nil
	}
	if err != nil {
		return err
	}
	return e.runSync(branch, s, true)
}

// pyNone prints an unset value the way Python's f-string printed None.
func pyNone(s string) string {
	if s == "" {
		return "None"
	}
	return s
}

// SealOptions controls `seal` (manual or automated by schedule).
type SealOptions struct {
	Train  string
	Auto   bool
	Reason string // "manual" | "schedule" | "capacity"
}

// Seal: from here the train takes only fixes and drops.
func Seal(e *Env, train string) error {
	return SealWithOptions(e, SealOptions{Train: train, Reason: "manual"})
}

// SealWithOptions seals a train with explicit provenance (manual vs schedule).
func SealWithOptions(e *Env, o SealOptions) error {
	var t *state.Train
	var waiting []string
	cm, err := e.Update(func(st *state.State) (*model.Event, error) {
		var err error
		if t, err = e.ResolveTrain(st, o.Train); err != nil {
			return nil, err
		}
		if err := e.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
			return nil, err
		}
		if t.Closed() {
			return nil, fail("%s already %s", t.Branch, t.Status)
		}
		if t.Sealed() {
			return nil, nil
		}
		if err := e.refuseWhileSyncing(t); err != nil {
			return nil, err
		}
		for _, name := range st.UnitNames() {
			if u := st.Units[name]; u.Status == state.UnitOpen && u.TargetTrain == t.Branch {
				waiting = append(waiting, name)
			}
		}
		reason := strings.TrimSpace(o.Reason)
		if reason == "" {
			if o.Auto {
				reason = "schedule"
			} else {
				reason = "manual"
			}
		}
		ev, err := trainEvent(t.Branch, model.TrainSealed{Auto: o.Auto, Reason: reason})
		return &ev, err
	})
	if err != nil {
		return err
	}
	if !cm.Written {
		e.printf("%s is already sealed (since %s).\n", t.Branch, t.SealedAt)
		return nil
	}
	e.printf("Sealed %s with %d unit(s): from here it only takes fixes (`%s board <unit> --fix`) and drops.\n", t.Branch, len(t.Units), e.Prog)
	if len(waiting) > 0 {
		e.printf("Still open, not aboard: %s. They stay as units and board the next train as they are.\n", strings.Join(waiting, ", "))
	}
	e.printf("Next: `%s start --stack %s` collects what comes after it.\n", e.Prog, shortTrain(t.Branch))
	return nil
}

// ResolveSpawnBase resolves the target train (if an active collecting train
// already exists) and default fork SHA for `spawn` / `adopt` WITHOUT opening a
// new empty clock train. A clock train is only created when a unit actually
// boards (`EnsureCollectingTrain`), so idle repos or units still in development
// never accumulate 0-unit trains.
func ResolveSpawnBase(e *Env) (*state.Train, string, error) {
	st, err := e.State()
	if err != nil {
		return nil, "", err
	}
	pol, err := e.Policy()
	if err != nil {
		return nil, "", err
	}
	if !pol.Schedule.AutoRolloverEnabled() {
		t, err := e.ResolveTrain(st, "")
		return t, "", err
	}

	now := e.now()
	col := rules.Collecting(st)
	if len(col) > 1 {
		t, err := e.ResolveTrain(st, "")
		return t, "", err
	}
	if len(col) == 1 {
		cur := col[0]
		threshold := rules.TrainSealThreshold(st, pol)
		full := cur.Owner != state.OwnerPython && threshold > 0 && len(cur.Units) >= threshold
		if cur.Owner == state.OwnerPython || (!cur.WindowExpired(now) && !full) {
			return cur, "", nil
		}
		if cur.WindowExpired(now) && !cur.HasContent() && pol.Schedule.EmptyTrain != policy.EmptyKeep {
			fmt.Fprintf(e.Err, "  rollover: %s window expired empty; retiring without opening an empty train.\n", cur.Branch)
			if err := RetireTrain(e, RetireTrainOptions{Train: cur.Branch, Reason: "empty-window-expired"}); err != nil {
				return nil, "", err
			}
			if st, err = e.State(); err != nil {
				return nil, "", err
			}
		}
	}

	// No usable collecting train exists: fork from the top unclosed Go train's
	// head (if stacked) or from the default trunk, without creating a new train.
	var open []*state.Train
	hasChild := map[string]bool{}
	for _, name := range st.TrainNames() {
		t := st.Trains[name]
		if t.Closed() {
			continue
		}
		open = append(open, t)
		if t.ParentTrain != "" {
			hasChild[t.ParentTrain] = true
		}
	}
	var top *state.Train
	if cur := st.Train(st.ActiveTrain); cur != nil && !cur.Closed() && !hasChild[cur.Branch] && cur.Owner != state.OwnerPython {
		top = cur
	}
	if top == nil {
		for i := len(open) - 1; i >= 0; i-- {
			if !hasChild[open[i].Branch] && open[i].Owner != state.OwnerPython {
				top = open[i]
				break
			}
		}
	}
	if top != nil {
		sha, err := e.resolveSHA(e.Main, top.Branch)
		return nil, sha, err
	}

	g := e.git(e.Main)
	baseRef := "main"
	if g.Verify("origin/main") {
		baseRef = "origin/main"
	} else if sym, err := g.SymbolicRef("refs/remotes/origin/HEAD"); err == nil && sym != "" {
		baseRef = sym
	}
	if remoteBranch, ok := strings.CutPrefix(baseRef, "origin/"); ok && remoteBranch != "" {
		if _, ferr := g.WithTimeout(startFetchTimeout).Run("fetch", "--no-tags", "origin", remoteBranch); ferr != nil {
			fmt.Fprintf(e.Err, "  warning: git fetch origin %s failed (using local %s): %v\n", remoteBranch, baseRef, ferr)
		}
	}
	sha, err := e.resolveSHA(e.Main, baseRef)
	return nil, sha, err
}

// EnsureCollectingTrain finds or rolls over to the shared collecting train for
// the current scheduled window when no explicit --train or TRAIN_NAME is set.
//
//   - Active collecting train within its window -> returned as-is.
//   - Expired empty collecting train -> retired (when empty_train != keep) and
//     replaced by a fresh train for the current window.
//   - Expired non-empty collecting train -> sealed (reason "schedule") and, if
//     stack depth allows, stacked with a fresh train for the current window.
//   - No collecting train:
//   - No open trains -> lazily starts the current window's train.
//   - Open train was sealed by schedule/dispatch and stack depth allows ->
//     stacks a fresh train for the current window.
//   - Open train was manually sealed -> left alone so `board` keeps its
//     `--fix` guardrail (while `spawn` with allowSealedFallback still works).
func EnsureCollectingTrain(e *Env, allowSealedFallback bool) (*state.Train, error) {
	st, err := e.State()
	if err != nil {
		return nil, err
	}
	pol, err := e.Policy()
	if err != nil {
		return nil, err
	}
	if !pol.Schedule.AutoRolloverEnabled() {
		return e.ResolveTrain(st, "")
	}

	now := e.now()
	rolledOver := false
	col := rules.Collecting(st)
	if len(col) > 1 {
		return e.ResolveTrain(st, "")
	}
	if len(col) == 1 {
		cur := col[0]
		threshold := rules.TrainSealThreshold(st, pol)
		full := cur.Owner != state.OwnerPython && threshold > 0 && len(cur.Units) >= threshold
		if cur.Owner == state.OwnerPython || (!cur.WindowExpired(now) && !full) {
			return cur, nil
		}
		if full && !cur.WindowExpired(now) {
			fmt.Fprintf(e.Err, "  rollover: %s reached capacity (%d/%d units); sealing it (capacity).\n", cur.Branch, len(cur.Units), threshold)
			if err := SealWithOptions(e, SealOptions{Train: cur.Branch, Auto: true, Reason: "capacity"}); err != nil {
				return nil, err
			}
			rolledOver = true
		} else if !cur.HasContent() && pol.Schedule.EmptyTrain != policy.EmptyKeep {
			fmt.Fprintf(e.Err, "  rollover: %s window expired empty; retiring and opening current window.\n", cur.Branch)
			if err := RetireTrain(e, RetireTrainOptions{Train: cur.Branch, Reason: "empty-window-expired"}); err != nil {
				return nil, err
			}
			rolledOver = true
		} else {
			fmt.Fprintf(e.Err, "  rollover: %s collecting window expired; sealing it (schedule).\n", cur.Branch)
			if err := SealWithOptions(e, SealOptions{Train: cur.Branch, Auto: true, Reason: "schedule"}); err != nil {
				return nil, err
			}
			rolledOver = true
		}
		st, err = e.State()
		if err != nil {
			return nil, err
		}
		if col = rules.Collecting(st); len(col) == 1 && !col[0].WindowExpired(now) {
			return col[0], nil
		}
	}

	// No collecting train remains. Inspect open (unclosed) trains.
	var open []*state.Train
	hasChild := map[string]bool{}
	for _, name := range st.TrainNames() {
		t := st.Trains[name]
		if t.Closed() {
			continue
		}
		open = append(open, t)
		if t.ParentTrain != "" {
			hasChild[t.ParentTrain] = true
		}
	}
	if len(open) == 0 {
		if err := Start(e, StartOptions{}); err != nil {
			return nil, err
		}
		st, err = e.State()
		if err != nil {
			return nil, err
		}
		if col = rules.Collecting(st); len(col) > 0 {
			return col[0], nil
		}
		return e.ResolveTrain(st, "")
	}

	// Pick the top of the unclosed Go stack (a leaf train with no open child).
	var top *state.Train
	if cur := st.Train(st.ActiveTrain); cur != nil && !cur.Closed() && !hasChild[cur.Branch] && cur.Owner != state.OwnerPython {
		top = cur
	}
	if top == nil {
		for i := len(open) - 1; i >= 0; i-- {
			if !hasChild[open[i].Branch] && open[i].Owner != state.OwnerPython {
				top = open[i]
				break
			}
		}
	}
	if top == nil {
		return e.ResolveTrain(st, "")
	}

	// Preserve manual-seal safety for `board`: if the operator manually sealed
	// a train (without opening a successor), let `board` refuse and remind them
	// of `--fix` rather than silently stacking a new train.
	autoSealed := rolledOver || top.SealReason == "schedule" || top.SealReason == "capacity" || top.SealReason == "dispatch" || top.Status == state.TrainDispatched
	if !autoSealed {
		return e.ResolveTrain(st, "")
	}

	chain := rules.StackChain(st, top)
	maxDepth := pol.Schedule.MaxStackDepth
	if maxDepth <= 0 || len(chain) < maxDepth {
		if err := Start(e, StartOptions{Stack: top.Branch}); err != nil {
			return nil, err
		}
		st, err = e.State()
		if err != nil {
			return nil, err
		}
		if col = rules.Collecting(st); len(col) > 0 {
			return col[0], nil
		}
		return e.ResolveTrain(st, "")
	}

	bottom := chain[len(chain)-1]
	if allowSealedFallback {
		fmt.Fprintf(e.Err, "  note: stack depth (%d) is full while %s is unlanded; spawning from %s (board after %s lands).\n",
			maxDepth, bottom.Branch, top.Branch, bottom.Branch)
		return top, nil
	}
	return nil, fail("%s is sealed and stack depth (%d) is full while %s is unlanded; land %s first (`%s patrol --merge` or `%s land --train %s`), then board.",
		top.Branch, maxDepth, bottom.Branch, bottom.Branch, e.Prog, e.Prog, shortTrain(bottom.Branch))
}

// Unseal: the train collects units again.
func Unseal(e *Env, train string, force bool) error {
	var t *state.Train
	cm, err := e.Update(func(st *state.State) (*model.Event, error) {
		var err error
		if t, err = e.ResolveTrain(st, train); err != nil {
			return nil, err
		}
		if err := e.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
			return nil, err
		}
		if t.Closed() {
			return nil, fail("%s already %s", t.Branch, t.Status)
		}
		if !t.Sealed() {
			return nil, nil
		}
		p := model.TrainUnsealed{}
		if limits := rules.UnsealLimits(rules.Current, rules.UnsealInput{State: st, Train: t, Prog: e.Prog}); len(limits) > 0 {
			if !force {
				return nil, fail("%s", limits[0].Reason)
			}
			p.Forced = rules.LimitIDs(limits)
		}
		ev, err := trainEvent(t.Branch, p)
		return &ev, err
	})
	if err != nil {
		return err
	}
	if !cm.Written {
		e.printf("%s is not sealed.\n", t.Branch)
		return nil
	}
	e.printf("Unsealed %s: it takes new units again.\n", t.Branch)
	return nil
}

// Contract: open a worktree on the empty train for the
// shared contracts, or seal what was committed there as the floor units
// fork from.
func Contract(e *Env, train string, open bool) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t, err := e.ResolveTrain(st, train)
	if err != nil {
		return err
	}
	if err := e.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
		return err
	}
	if err := e.refuseWhileSyncing(t); err != nil {
		return err
	}
	if len(t.Units) > 0 {
		return fail("%s already has boarded units; freeze contracts before boarding", t.Branch)
	}
	wt := e.worktreePath("_contract-", t.Branch)
	g := e.git(e.Main)
	if open {
		if exists(wt) {
			e.printf("Contract worktree already open at: %s\n", wt)
			return nil
		}
		if err := os.MkdirAll(e.Base, 0o755); err != nil {
			return err
		}
		if err := g.WorktreeAdd(wt, t.Branch, gitx.WorktreeAddOptions{}); err != nil {
			return err
		}
		ev, err := model.New(model.ContractSubject(t.Branch), model.ContractOpened{Worktree: wt})
		if err != nil {
			return err
		}
		if _, err := e.Commit(ev); err != nil {
			return err
		}
		e.printf("Opened contract worktree at: %s\n", wt)
		e.printf("Commit the shared contracts there, then run `%s contract --seal`.\n", e.Prog)
		return nil
	}

	if exists(wt) {
		dirty, err := e.git(wt).Dirty()
		if err != nil {
			return err
		}
		if dirty {
			return fail("contract worktree %s has uncommitted changes; commit them first", wt)
		}
		if err := g.WorktreeRemove(wt, 0); err != nil {
			return err
		}
		_ = g.WorktreePrune()
	}
	head, err := e.resolveSHA(e.Main, t.Branch)
	if err != nil {
		return err
	}
	if head == t.BaseSHA {
		return fail("no contract commit found on %s ahead of %s", t.Branch, shortSHA(t.BaseSHA))
	}
	ev, err := model.New(model.ContractSubject(t.Branch), model.ContractSealed{SHA: head})
	if err != nil {
		return err
	}
	if ev.Content, err = g.Tree(head); err != nil {
		return err
	}
	if _, err := e.Commit(ev); err != nil {
		return err
	}
	e.printf("Sealed contract base on %s @ %s\n", t.Branch, shortSHA(head))
	e.printf("All subsequent `%s spawn` units on this train will fork from this contract commit.\n", e.Prog)
	return nil
}
