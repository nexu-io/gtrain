package lifecycle

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/nexu-io/gtrain/internal/assembly"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// SpawnOptions are the flags of `spawn`.
type SpawnOptions struct {
	Unit     string
	Scope    string // comma-separated
	Spec     string
	SpecFile string
	From     string
	On       string // comma-separated unit names
	Train    string
}

var unitNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// PushBlocked is the pushRemote of every unit branch: units reach the
// remote only through board and dispatch.
const PushBlocked = "BLOCKED_USE_TRAIN_BOARD_AND_DISPATCH"

// Spawn: create the unit worktree on
// unit/<name> from the train floor (or from the units it is built on) and
// record unit.created. A boarded name is refused and a
// landed or evicted name is replaced visibly (its history stays in the log).
func Spawn(e *Env, o SpawnOptions) error {
	name := strings.TrimSpace(o.Unit)
	if !unitNameRe.MatchString(name) {
		return fail("invalid unit name '%s' (use ASCII letters, digits, '.', '_', '-')", name)
	}
	scopes := csv(o.Scope)
	spec, err := e.readSpec(o.Spec, o.SpecFile)
	if err != nil {
		return err
	}
	st, err := e.State()
	if err != nil {
		return err
	}
	var t *state.Train
	var defaultFork string
	if o.Train == "" && e.Session == "" {
		t, defaultFork, err = ResolveSpawnBase(e)
		if err != nil {
			return err
		}
		if st, err = e.State(); err != nil {
			return err
		}
	} else {
		if t, err = e.ResolveTrain(st, o.Train); err != nil {
			return err
		}
	}
	if t != nil {
		if err := e.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
			return err
		}
		if err := e.refuseWhileSyncing(t); err != nil {
			return err
		}
	}
	previous := st.Units[name]
	if err := e.spawnable(previous); err != nil {
		return err
	}
	pol, err := e.Policy()
	if err != nil {
		return err
	}

	// A shared scope is only a heads-up: `check` stops the later of two
	// open units when their changed files actually intersect.
	if len(scopes) > 0 {
		var overlapping []string
		for _, other := range st.UnitNames() {
			u := st.Units[other]
			if u.Status != state.UnitOpen {
				continue
			}
			have := map[string]bool{}
			for _, s := range u.Scopes {
				have[s] = true
			}
			if u.Worktree != "" && exists(u.Worktree) && u.ForkPoint != "" {
				files, _ := e.git(u.Worktree).DiffNames(u.ForkPoint, "HEAD", true)
				for _, s := range pol.Scopes.Infer(files) {
					have[s] = true
				}
			}
			var hit []string
			for _, s := range scopes {
				if have[s] {
					hit = append(hit, s)
				}
			}
			if len(hit) > 0 {
				sort.Strings(hit)
				overlapping = append(overlapping, fmt.Sprintf("%s (%s)", u.Name, strings.Join(dedupe(hit), ",")))
			}
		}
		if len(overlapping) > 0 {
			fmt.Fprintf(e.Err, "  note: shares scope with open unit(s) %s; keep the files apart, since `%s check` stops this unit if it changes a file an earlier one also changes.\n",
				strings.Join(overlapping, "; "), e.Prog)
		}
	}

	named := csv(o.On)
	if len(named) > 0 && o.From != "" {
		return fail("--on and --from cannot be combined: --on already picks the fork point")
	}
	depHeads := map[string]string{}
	for _, dep := range named {
		d := st.Units[dep]
		switch {
		case d == nil || dep == name:
			return fail("--on %s: no such unit", dep)
		case d.Status == state.UnitLanded:
			return fail("--on %s: it already landed, so the train's base contains it; spawn without --on", dep)
		}
		tip := e.unitTip(st, dep)
		if tip == "" {
			return fail("--on %s: its commits are gone (no worktree and no archived head)", dep)
		}
		depHeads[dep] = tip
	}

	var fork string
	switch {
	case len(named) > 0:
		fork = depHeads[named[0]]
	case o.From != "":
		if fork, err = e.resolveSHA(e.Main, o.From); err != nil {
			return err
		}
	case t != nil && t.ContractSHA != "":
		fork = t.ContractSHA
	case t != nil:
		fork = t.BaseSHA
	default:
		fork = defaultFork
	}

	wt := filepath.Join(e.Base, name)
	if exists(wt) {
		return fail("worktree path already exists: %s (use `%s adopt %s` or remove it)", wt, e.Prog, name)
	}
	branch := "unit/" + name
	g := e.git(e.Main)
	if err := os.MkdirAll(e.Base, 0o755); err != nil {
		return err
	}
	if g.Verify(branch) {
		// Only the branch of the unit being replaced goes; any other branch
		// of that name may hold work nobody else knows about.
		if previous == nil || previous.Branch != branch {
			return fail("git branch %s already exists and no unit of that name owns it; choose another name, or adopt its worktree with `%s adopt`", branch, e.Prog)
		}
		if err := g.BranchDelete(branch, true); err != nil {
			return err
		}
	}
	if err := g.WorktreeAdd(wt, fork, gitx.WorktreeAddOptions{NewBranch: branch}); err != nil {
		return err
	}
	_ = g.ConfigSet("branch."+branch+".pushRemote", PushBlocked)
	undo := func() {
		d := e.detachedGit(e.Main)
		_ = d.WorktreeRemove(wt, 1)
		_ = d.BranchDelete(branch, true)
		_ = d.WorktreePrune()
	}

	// Further named units go under this one too, so its own commits start
	// above all of them.
	for _, dep := range named[min(1, len(named)):] {
		own, err := g.RevList("--reverse", "--no-merges", st.Units[dep].ForkPoint+".."+depHeads[dep])
		if err == nil && len(own) > 0 {
			err = e.git(wt).CherryPick(own, gitx.CherryPickOptions{})
		}
		if err != nil {
			_ = e.detachedGit(wt).CherryPickAbort()
			undo()
			return fail("--on %s: the commits of '%s' do not apply on top of '%s'. "+
				"Spawn `--on %s` and bring '%s' in by hand, or build on one unit that already contains both.",
				strings.Join(named, ","), dep, named[0], named[0], dep)
		}
	}
	if len(named) > 1 {
		if fork, err = e.resolveSHA(wt, "HEAD"); err != nil {
			undo()
			return err
		}
	}

	var positional []string
	var targetBranch string
	if t != nil {
		positional = minus(e.inferDeps(t, fork), named)
		targetBranch = t.Branch
	}
	ev, err := unitEvent(name, model.UnitCreated{
		Branch: branch, Worktree: wt, ForkPoint: fork,
		DependsOn: append(append([]string{}, named...), positional...), DepsNamed: append([]string{}, named...), DepsPosition: positional,
		DepHeads: depHeads, TargetTrain: targetBranch, Scopes: scopes, Spec: spec,
	})
	if err != nil {
		undo()
		return err
	}
	if _, err := e.Update(func(st *state.State) (*model.Event, error) {
		if err := e.spawnable(st.Units[name]); err != nil {
			return nil, err
		}
		return &ev, nil
	}); err != nil {
		undo()
		return err
	}

	e.printf("Spawned unit '%s':\n", name)
	e.printf("  worktree : %s\n", wt)
	if targetBranch != "" {
		e.printf("  branch   : %s (from %s -> train %s)\n", branch, shortSHA(fork), targetBranch)
	} else {
		e.printf("  branch   : %s (from %s; train opens on board)\n", branch, shortSHA(fork))
	}
	if len(scopes) > 0 {
		e.printf("  scopes   : %s\n", strings.Join(scopes, ", "))
	}
	if len(named) > 0 {
		them := "it"
		if len(named) > 1 {
			them = "them"
		}
		e.printf("  built on : %s (boards only after %s)\n", strings.Join(named, ", "), them)
	}
	if len(positional) > 0 {
		e.printf("  forked above: %s (`%s check` keeps only the ones this unit really edits)\n", strings.Join(positional, ", "), e.Prog)
	}
	if spec != "" {
		first, _, _ := strings.Cut(spec, "\n")
		more := ""
		if utf8.RuneCountInString(spec) > 80 {
			more = "..."
		}
		e.printf("  spec     : %s%s\n", truncateRunes(first, 80), more)
	} else {
		fmt.Fprintf(e.Err, "  note: no --spec given for '%s'; L1 review works best with explicit acceptance criteria (--spec or --spec-file).\n", name)
	}
	if previous != nil {
		e.printf("  replaces : the %s unit '%s' of the same name; its review history, contacts and notes carry over\n", previous.Status, name)
	}
	e.printf("\nWorker rules (include in the worker prompt):\n")
	e.printf("  - Work strictly inside %s on branch %s.\n", wt, branch)
	e.printf("  - Commit atomic English commit(s); run `%s check %s` before reporting back.\n", e.Prog, name)
	e.printf("  - Do NOT git push, do NOT open a remote PR, do NOT run unrelated cross-module E2E.\n")
	e.printf("  - Register first so you can be reached: %s join %s --as agent:<tool>-<first 8 of session id> --reach \"<how>\"\n", e.Prog, name)
	return nil
}

// spawnable refuses a name whose record Go must not replace: one managed
// by legacy state, an open unit, or a boarded unit. Landed and evicted Go units may be spawned again.
func (e *Env) spawnable(old *state.Unit) error {
	if old == nil {
		return nil
	}
	if err := e.RequireGo(model.UnitSubject(old.Name), old.Owner); err != nil {
		return err
	}
	switch old.Status {
	case state.UnitOpen:
		return fail("unit '%s' is already open at %s", old.Name, old.Worktree)
	case state.UnitBoarded:
		return fail("unit '%s' is boarded on %s; a new unit of that name would hide it until it lands. "+
			"Pick another name, or drop it first (`%s drop %s --restore-worktree`)", old.Name, old.BoardedTrain, e.Prog, old.Name)
	}
	return nil
}

// unitTip: the head of a unit's own commits — its worktree
// while open or evicted, its archived head once boarded.
func (e *Env) unitTip(st *state.State, name string) string {
	u := st.Units[name]
	if u == nil {
		return ""
	}
	if (u.Status == state.UnitOpen || u.Status == state.UnitEvicted) && u.Worktree != "" && exists(u.Worktree) {
		sha, _ := e.git(u.Worktree).RevParse("HEAD")
		return sha
	}
	g := e.git(e.Main)
	if sha, err := g.RevParse("refs/train/units/" + name); err == nil && sha != "" {
		return sha
	}
	for _, tn := range st.TrainNames() {
		for _, en := range st.Trains[tn].Units {
			if en.Name == name && en.SourceHead != "" && g.Verify(en.SourceHead) {
				return en.SourceHead
			}
		}
	}
	return ""
}

// inferDeps: the boarded units whose train
// commits the fork point already contains (assembly.InferPositional, the
// one implementation board and drop narrow against).
func (e *Env) inferDeps(t *state.Train, fork string) []string {
	return assembly.InferPositional(e.git(e.Main), t, fork)
}

func minus(list, drop []string) []string {
	skip := map[string]bool{}
	for _, d := range drop {
		skip[d] = true
	}
	out := []string{}
	for _, s := range list {
		if !skip[s] {
			out = append(out, s)
		}
	}
	return out
}

func dedupe(sorted []string) []string {
	var out []string
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// lastRunes keeps the last n runes of s.
func lastRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// AdoptOptions are the flags of `adopt`.
type AdoptOptions struct {
	Targets  []string
	All      bool
	Base     string
	Spec     string
	SpecFile string
	Train    string
}

// Adopt: register existing worktrees as units of the train.
// The --all option adopts only unmanaged worktrees (as its
// help says) and never reopens a boarded unit, and the fork point of a
// stacked train is computed from the commit the train sits on.
func Adopt(e *Env, o AdoptOptions) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	var t *state.Train
	var defaultFork string
	if o.Train == "" && e.Session == "" {
		t, defaultFork, err = ResolveSpawnBase(e)
		if err != nil {
			return err
		}
		if st, err = e.State(); err != nil {
			return err
		}
	} else {
		if t, err = e.ResolveTrain(st, o.Train); err != nil {
			return err
		}
	}
	if t != nil {
		if err := e.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
			return err
		}
	}
	baseRef := o.Base
	if baseRef == "" && t != nil {
		baseRef = t.ContractSHA
		if baseRef == "" {
			baseRef = t.BaseSHA
		}
	}
	if baseRef == "" {
		baseRef = defaultFork
	}
	var spec *string
	if o.Spec != "" || o.SpecFile != "" {
		s, err := e.readSpec(o.Spec, o.SpecFile)
		if err != nil {
			return err
		}
		spec = &s
	}
	pol, err := e.Policy()
	if err != nil {
		return err
	}

	var targets []string
	if o.All {
		entries, _ := os.ReadDir(e.Base)
		for _, ent := range entries {
			p := filepath.Join(e.Base, ent.Name())
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") || strings.HasPrefix(ent.Name(), "_") || managed(st, p) {
				continue
			}
			targets = append(targets, p)
		}
	} else {
		for _, item := range o.Targets {
			p := e.expand(item)
			if !exists(p) {
				p = filepath.Join(e.Base, item)
			}
			if !exists(p) {
				return fail("worktree not found: %s", item)
			}
			if r, err := filepath.EvalSymlinks(p); err == nil {
				p = r
			}
			targets = append(targets, p)
		}
	}

	// With --all a worktree that cannot be adopted is reported and skipped.
	skip := func(err error) error {
		if !o.All {
			return err
		}
		fmt.Fprintf(e.Err, "  [skip] %v\n", err)
		return nil
	}
	adopted := 0
	for _, wt := range targets {
		w := e.git(wt)
		if _, err := w.Out("rev-parse", "--is-inside-work-tree"); err != nil {
			continue
		}
		name := filepath.Base(wt)
		existing := st.Units[name]
		if err := e.adoptable(existing); err != nil {
			if err := skip(err); err != nil {
				return err
			}
			continue
		}
		branch, err := w.AbbrevRef()
		if err != nil {
			return err
		}
		fork, err := w.MergeBase(baseRef, "HEAD")
		if err != nil || fork == "" {
			if fork, err = e.resolveSHA(e.Main, baseRef); err != nil {
				return err
			}
		}
		merges, err := w.RevList("--merges", fork+"..HEAD")
		if err != nil {
			return err
		}
		if len(merges) > 0 {
			var sample []string
			for _, m := range merges[:min(3, len(merges))] {
				sample = append(sample, shortSHA(m))
			}
			msg := fail("unit '%s' (%s) has %d merge commit(s) in %s..HEAD (%s); rebase linearly onto %s before adopting",
				name, branch, len(merges), shortSHA(fork), strings.Join(sample, ", "), shortSHA(fork))
			if err := skip(msg); err != nil {
				return err
			}
			continue
		}
		files, err := w.DiffNames(fork, "HEAD", true)
		if err != nil {
			return err
		}
		scopes := pol.Scopes.Infer(files)
		named := []string{}
		if existing != nil {
			for _, d := range existing.DepsNamed {
				if st.Units[d] != nil {
					named = append(named, d)
				}
			}
		}
		var positional []string
		var targetBranch string
		if t != nil {
			positional = minus(e.inferDeps(t, fork), named)
			targetBranch = t.Branch
		}
		depHeads := map[string]string{}
		for _, d := range named {
			if tip := e.unitTip(st, d); tip != "" {
				depHeads[d] = tip
			}
		}
		ev, err := unitEvent(name, model.UnitAdopted{
			Branch: branch, Worktree: wt, ForkPoint: fork,
			DependsOn: append(append([]string{}, named...), positional...), DepsNamed: named, DepsPosition: positional,
			DepHeads: depHeads, TargetTrain: targetBranch, Scopes: scopes, Spec: spec,
		})
		if err != nil {
			return err
		}
		ahead, err := w.RevListCount(fork + "..HEAD")
		if err != nil {
			return err
		}
		// What the snapshot allowed is checked again under the writer lock:
		// a run or a board may have started since.
		if _, err := e.Update(func(st *state.State) (*model.Event, error) {
			if err := e.adoptable(st.Units[name]); err != nil {
				return nil, err
			}
			return &ev, nil
		}); err != nil {
			if err := skip(err); err != nil {
				return err
			}
			continue
		}
		adopted++
		sc := strings.Join(scopes, ",")
		if sc == "" {
			sc = "-"
		}
		e.printf("  adopted %-22s branch=%s ahead=%d scopes=%s\n", name, branch, ahead, sc)
	}
	if t != nil {
		e.printf("Adopted %d worktree unit(s) onto %s.\n", adopted, t.Branch)
	} else {
		e.printf("Adopted %d worktree unit(s) (train opens on board).\n", adopted)
	}
	return nil
}

// adoptable refuses to rebuild a unit record Go must not touch: one managed
// by the legacy writer, a boarded unit (its commits stay on the train), or
// one with a worker run recorded without its end (the worker may still
// write to the worktree; adopting would drop the record that keeps a
// second worker out).
func (e *Env) adoptable(u *state.Unit) error {
	if u == nil {
		return nil
	}
	if err := e.RequireGo(model.UnitSubject(u.Name), u.Owner); err != nil {
		return err
	}
	if u.Status == state.UnitBoarded {
		return fail("unit '%s' is boarded on %s; adopting it would reopen it while its commits stay on the train. "+
			"Drop it first (`%s drop %s --restore-worktree`)", u.Name, u.BoardedTrain, e.Prog, u.Name)
	}
	if r := u.Run; r != nil {
		return fail("unit '%s' has worker run %d recorded without its end (pid %d, since %s; log %s); adopting it would drop that record. "+
			"Once no worker is left, record its end with `%s run %s --reap`", u.Name, r.Attempt, r.PID, r.At, r.Log, e.Prog, u.Name)
	}
	return nil
}

// managed reports whether some unit record owns the worktree at p (the
// `status` definition of an unmanaged worktree, inverted).
func managed(st *state.State, p string) bool {
	for _, u := range st.Units {
		if samePath(u.Worktree, p) {
			return true
		}
	}
	return false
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
