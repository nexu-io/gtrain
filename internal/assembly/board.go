package assembly

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/state"
)

// BoardOptions are the arguments of `board <units>`.
type BoardOptions struct {
	Train        string // resolved train branch
	Units        []string
	KeepWorktree bool
	Fix          bool
	Override     bool   // go past a non-PASS board verdict, recorded as override.recorded
	Reason       string // required with Override
}

// boarding is one unit validated for boarding.
type boarding struct {
	unit     *state.Unit
	wt       string
	head     string
	commits  []string
	verdict  judge.Verdict
	deferred bool // non-PASS only because a dep boards earlier in this command
}

// Board adds units to the train. Every unit is validated before
// git is touched; the board gate checks reviews and dependencies. FAIL refuses with exit 1, UNKNOWN with exit 2, both
// printing the verdict and its remedy, unless Override records the override
// and proceeds. A cherry-pick conflict pauses the board for --continue or
// --abort (exit 2).
func (e *Env) Board(o BoardOptions) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t, err := e.train(st, o.Train)
	if err != nil {
		return err
	}
	if err := e.refuseWhileSyncing(t); err != nil {
		return err
	}
	if len(o.Units) == 0 {
		return Failf("specify at least one <unit> to board (or --continue / --abort)")
	}
	if pr := st.PendingReplay; pr != nil && pr.Train == t.Branch {
		return Failf("%s has a paused replay; finish it with `%s restack --continue` or `--abort` first", t.Branch, e.Prog)
	}
	if t.Sealed() && !o.Fix {
		where := "start the next train with `" + e.Prog + " start <name> --stack " + shortTrain(t.Branch) + "`"
		if others := collecting(st); len(others) > 0 {
			where = "board it onto " + others[0].Branch + " (`--train " + shortTrain(others[0].Branch) + "`)"
		}
		return Failf("%s is sealed: it only takes fixes and drops. If this unit fixes what is on it, pass --fix; otherwise %s.", t.Branch, where)
	}
	if o.Fix && !t.Sealed() {
		return Failf("%s is not sealed: --fix only boards a fix onto a sealed train; board without it", t.Branch)
	}
	cwt := e.boardWorktree(t.Branch)
	if pb := st.PendingBoard; (pb != nil && pb.Train == t.Branch) || exists(cwt) {
		return Failf("unresolved board worktree exists at %s; run `%s board --continue` or `--abort`", cwt, e.Prog)
	} else if pb != nil {
		// One paused board per repository: a second would overwrite it.
		return Failf("a board of '%s' onto %s is paused; run `%s board --continue --train %s` or `--abort --train %s` first",
			pb.Unit, pb.Train, e.Prog, shortTrain(pb.Train), shortTrain(pb.Train))
	}

	// A unit may build on what the trains under this one already carry.
	aboard := map[string]bool{}
	for _, c := range stackChain(st, t) {
		for _, u := range c.Units {
			aboard[u.Name] = true
		}
	}
	landed := func(name string) bool { u := st.Units[name]; return u != nil && u.Status == state.UnitLanded }

	var todo []*boarding
	for _, name := range o.Units {
		u := st.Units[name]
		if u == nil {
			return Failf("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", name, e.Prog, e.Prog)
		}
		if err := e.RequireGo(model.UnitSubject(name), u.Owner); err != nil {
			return err
		}
		if u.Status == state.UnitBoarded {
			e.printf("  skipping '%s': already boarded on %s\n", name, u.BoardedTrain)
			continue
		}
		if !exists(u.Worktree) {
			return Failf("worktree missing for '%s': %s", name, u.Worktree)
		}
		wg := e.Git(u.Worktree)
		if dirty, err := wg.Dirty(); err != nil {
			return err
		} else if dirty {
			return Failf("unit '%s' has uncommitted changes in %s", name, u.Worktree)
		}
		head, err := wg.RevParse("HEAD")
		if err != nil {
			return err
		}
		issues, err := hygiene(wg, u.ForkPoint, head)
		if err != nil {
			return err
		}
		if len(issues) > 0 {
			return Failf("unit '%s' commit hygiene failed: %s", name, strings.Join(issues, "; "))
		}
		if !o.Override {
			var beside []string
			for _, d := range u.DepsPosition {
				if !aboard[d] && !contains(u.DependsOn, d) && !landed(d) {
					beside = append(beside, d)
				}
			}
			if len(beside) > 0 {
				e.printf("  note: '%s' was written with %s underneath, which is not aboard. It edits none of their changes; if it calls into them, the train check will fail.\n",
					name, strings.Join(beside, ", "))
			}
		}
		aboard[name] = true
		commits, err := wg.RevList("--reverse", u.ForkPoint+".."+head)
		if err != nil {
			return err
		}
		todo = append(todo, &boarding{unit: u, wt: u.Worktree, head: head, commits: commits})
	}
	if len(todo) == 0 {
		return nil
	}
	if e.BoardRules != nil {
		var list []string
		for _, b := range todo {
			list = append(list, b.unit.Name)
		}
		if err := e.BoardRules(st, t, list); err != nil {
			return err
		}
	}

	// The gate, before any git change: a unit whose only missing evidence
	// is a dependency boarding earlier in this command is asked again right
	// before its own cherry-pick.
	earlier := map[string]bool{}
	for _, b := range todo {
		v, err := e.Verdict(judge.GateBoard, model.UnitSubject(b.unit.Name), t.Branch)
		if err != nil {
			return err
		}
		b.verdict = v
		if v.Result != model.PASS {
			switch {
			case onlyDepsOn(v, earlier):
				b.deferred = true
			case !o.Override:
				return e.refuse(v)
			}
		}
		earlier[b.unit.Name] = true
	}

	for i, b := range todo {
		if b.deferred {
			v, err := e.Verdict(judge.GateBoard, model.UnitSubject(b.unit.Name), t.Branch)
			if err != nil {
				return err
			}
			b.verdict = v
			if v.Result != model.PASS && !o.Override {
				return e.refuse(v)
			}
		}
		override := ""
		if b.verdict.Result != model.PASS {
			e.printf("%s", b.verdict.Text())
			if override, err = e.Override(b.verdict, o.Reason); err != nil {
				return err
			}
			e.printf("Override recorded for '%s' at the board gate (%s): %s\n", b.unit.Name, b.verdict.Result, o.Reason)
		}
		st, err = e.State()
		if err != nil {
			return err
		}
		t = st.Train(t.Branch)
		var rest []string
		for _, r := range todo[i+1:] {
			rest = append(rest, r.unit.Name)
		}
		if err := e.boardOne(st, t, b, o, override, rest); err != nil {
			return err
		}
	}
	return nil
}

// onlyDepsOn reports whether every non-PASS item of v is a dependency on a
// unit in earlier (item kind "deps", named after the dependency).
func onlyDepsOn(v judge.Verdict, earlier map[string]bool) bool {
	if v.Result == model.PASS || len(earlier) == 0 {
		return false
	}
	found := false
	for _, it := range v.Items {
		if it.Result == model.PASS {
			continue
		}
		if it.Kind != judge.ItemDeps || !earlier[it.Name] {
			return false
		}
		found = true
	}
	return found
}

// refuse prints the verdict and ends with its exit code (1 FAIL, 2 UNKNOWN).
func (e *Env) refuse(v judge.Verdict) error {
	e.printf("%s", v.Text())
	if v.Result == model.FAIL {
		e.eprintf("%s: the board gate failed for %s; fix it, or pass --override --reason \"<why>\" to board anyway (recorded)\n", e.Prog, v.Subject)
	}
	return exit(v.Result.ExitCode())
}

func (e *Env) boardOne(st *state.State, t *state.Train, b *boarding, o BoardOptions, override string, rest []string) error {
	g := e.git()
	name := b.unit.Name
	pre, err := g.RevParse(t.Branch)
	if err != nil {
		return err
	}
	// Archive the exact unit HEAD before the worktree goes, so `drop
	// --restore-worktree` is lossless.
	if err := g.UpdateRef("refs/train/units/"+name, b.head); err != nil {
		return err
	}
	if err := os.MkdirAll(e.WorktreeBase, 0o755); err != nil {
		return err
	}
	cwt := e.boardWorktree(t.Branch)
	if exists(cwt) {
		return Failf("unresolved board worktree exists at %s; run `%s board --continue` or `--abort`", cwt, e.Prog)
	}
	if err := g.WorktreeAdd(cwt, t.Branch, gitx.WorktreeAddOptions{}); err != nil {
		return err
	}
	fix := o.Fix && t.Sealed()
	if err := e.Git(cwt).CherryPick(b.commits, gitx.CherryPickOptions{}); err != nil {
		ev := model.MustNew(model.TrainSubject(t.Branch), model.BoardPaused{Pending: model.PendingBoard{
			Train: t.Branch, Unit: name, PreBoardTrainSHA: pre, Worktree: cwt, Fix: fix, Override: override,
		}})
		if _, cerr := e.Commit(ev); cerr != nil {
			return cerr
		}
		e.eprintf("Cherry-pick conflict boarding '%s' onto %s!\n  Resolve conflicts in: %s\n  Then run: %s board --continue   (or `%s board --abort`)\n",
			name, t.Branch, cwt, e.Prog, e.Prog)
		if len(rest) > 0 {
			e.eprintf("  Not boarded yet: %s (board them after this one)\n", strings.Join(rest, ", "))
		}
		return exit(model.ExitUnknown)
	}
	newSHA, err := e.Git(cwt).RevParse("HEAD")
	if err != nil {
		return err
	}
	landed, err := g.RevList("--reverse", pre+".."+newSHA)
	if err != nil {
		return err
	}
	if err := g.WorktreeRemove(cwt, 1); err != nil {
		return err
	}
	_ = g.WorktreePrune()
	if err := e.finalizeBoarded(t, b.unit, landed, o.KeepWorktree, false, fix, override); err != nil {
		return err
	}
	e.printf("Boarded '%s' (%d commit(s)) -> %s @ %s%s\n", name, len(landed), t.Branch, short(newSHA), e.boardSummary(t))
	return nil
}

func (e *Env) boardSummary(t *state.Train) string {
	count := len(t.Units) + 1
	win := ""
	if sealAt, ok := t.SealTime(); ok && !t.Sealed() {
		now := time.Now()
		if e.Now != nil {
			now = e.Now()
		}
		if !now.Before(sealAt) {
			win = fmt.Sprintf(", cutoff DUE (%s)", sealAt.Local().Format("15:04"))
		} else {
			d := sealAt.Sub(now)
			dur := "<1m"
			if d >= time.Minute {
				d = d.Round(time.Minute)
				h, m := int(d/time.Hour), int((d%time.Hour)/time.Minute)
				switch {
				case h == 0:
					dur = fmt.Sprintf("%dm", m)
				case m == 0:
					dur = fmt.Sprintf("%dh", h)
				default:
					dur = fmt.Sprintf("%dh%02dm", h, m)
				}
			}
			win = fmt.Sprintf(", closes %s in %s", sealAt.Local().Format("15:04"), dur)
		}
	}
	return fmt.Sprintf(" (%d unit(s)%s)", count, win)
}

// finalizeBoarded: the train entry, then the
// unit worktree goes (unless kept or the caller's cwd is inside it).
func (e *Env) finalizeBoarded(t *state.Train, u *state.Unit, landed []string, keep, resolved, fix bool, override string) error {
	g := e.git()
	// The head that was cherry-picked, archived before the pick.
	head, err := g.RevParse("refs/train/units/" + u.Name)
	if err != nil {
		return err
	}
	summary, err := g.Out("log", "-1", "--format=%s", head)
	if err != nil {
		return err
	}
	files, err := g.DiffNames(u.ForkPoint, head, true)
	if err != nil {
		return err
	}
	content, err := g.Tree(head)
	if err != nil {
		return err
	}
	deps := []string{}
	for _, d := range u.DependsOn {
		if d != u.Name {
			deps = append(deps, d)
		}
	}
	rounds := len(u.ReviewHistory)
	if rounds == 0 && u.Review != nil {
		rounds = 1
	}
	entry := model.TrainUnit{
		Name: u.Name, SourceBranch: u.Branch, SourceHead: head, ForkPoint: u.ForkPoint,
		DependsOn: deps, DepsNamed: append([]string{}, u.DepsNamed...), DepsPosition: u.DepsPosition,
		Fix: fix, ResolvedConflict: resolved, TrainSHAs: landed, Files: orEmpty(files), Summary: summary,
		ReviewRounds: rounds, BoardedAt: e.now(), Content: content, Override: override,
	}
	if u.Review != nil {
		entry.ReviewSHA, entry.Reviewer = u.Review.SHA, u.Review.Reviewer
	}
	removed := false
	if !keep && exists(u.Worktree) {
		if inside(e.Dir, u.Worktree) {
			e.printf("  note: current shell cwd is inside %s; keeping worktree until you cd out\n", u.Worktree)
		} else if err := g.WorktreeRemove(u.Worktree, 1); err != nil {
			e.eprintf("  warning: could not remove %s: %s\n", u.Worktree, gitMsg(err))
		} else {
			_ = g.WorktreePrune()
			if u.Branch != "HEAD" && g.Verify("refs/heads/"+u.Branch) {
				_ = g.BranchDelete(u.Branch, true)
			}
			removed = true
		}
	}
	review.CancelStale(u.ReviewRunning, "")
	ev := model.MustNew(model.UnitSubject(u.Name), model.UnitBoarded{Train: t.Branch, Entry: entry, WorktreeRemoved: removed})
	ev.Content = content
	_, err = e.Commit(ev)
	return err
}

func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// BoardContinue implements `board --continue`: finish the cherry-pick in the
// _board worktree and record the unit with resolved_conflict.
func (e *Env) BoardContinue(branch string, keep bool) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t, err := e.train(st, branch)
	if err != nil {
		return err
	}
	pb := st.PendingBoard
	cwt := e.boardWorktree(t.Branch)
	if pb == nil || pb.Train != t.Branch || !exists(cwt) {
		return Failf("no pending conflict-resolution worktree to continue")
	}
	u := st.Units[pb.Unit]
	if u == nil {
		return Failf("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", pb.Unit, e.Prog, e.Prog)
	}
	g := e.git()
	boarded, err := g.RevParse("refs/train/units/" + u.Name)
	if err != nil {
		return err
	}
	if exists(u.Worktree) {
		if head, err := e.Git(u.Worktree).RevParse("HEAD"); err == nil && head != boarded {
			return Failf("unit '%s' moved to %s while its board was paused on %s; run `%s board --abort` and board it again",
				u.Name, short(head), short(boarded), e.Prog)
		}
	}
	wg := e.Git(cwt)
	dirty, err := wg.Dirty()
	if err != nil {
		return err
	}
	if dirty || cherryPickInProgress(wg) {
		if err := wg.CherryPickContinue(); err != nil {
			return Failf("unresolved changes remain in %s: %s", cwt, gitMsg(err))
		}
	}
	newHead, err := wg.RevParse("HEAD")
	if err != nil {
		return err
	}
	landed, err := g.RevList("--reverse", pb.PreBoardTrainSHA+".."+newHead)
	if err != nil {
		return err
	}
	if len(landed) == 0 {
		return Failf("no commit of unit '%s' was applied in %s; finish the cherry-pick there or run `%s board --abort`", pb.Unit, cwt, e.Prog)
	}
	if err := g.WorktreeRemove(cwt, 1); err != nil {
		return err
	}
	_ = g.WorktreePrune()
	if err := e.finalizeBoarded(t, u, landed, keep, true, pb.Fix, pb.Override); err != nil {
		return err
	}
	e.printf("Completed conflict resolution and boarded '%s' onto %s @ %s\n", pb.Unit, t.Branch, short(newHead))
	return nil
}

// BoardAbort implements `board --abort`: the train's paused cherry-pick is
// abandoned and its branch put back where it was.
func (e *Env) BoardAbort(branch string) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t, err := e.train(st, branch)
	if err != nil {
		return err
	}
	pb := st.PendingBoard
	if pb != nil && pb.Train != t.Branch {
		pb = nil
	}
	cwt, name := e.boardWorktree(t.Branch), t.Branch
	g := e.git()
	if exists(cwt) {
		wg := e.Git(cwt)
		_ = wg.CherryPickAbort()
		if pb != nil {
			if head, err := wg.RevParse("HEAD"); err == nil && head != pb.PreBoardTrainSHA {
				if _, err := wg.Run("reset", "--hard", pb.PreBoardTrainSHA); err != nil {
					return err
				}
			}
		}
		_ = g.WorktreeRemove(cwt, 1)
		_ = g.WorktreePrune()
	}
	if pb != nil {
		if _, err := e.Commit(model.MustNew(model.TrainSubject(t.Branch), model.BoardAborted{})); err != nil {
			return err
		}
	}
	e.printf("Aborted pending board on %s.\n", name)
	return nil
}
