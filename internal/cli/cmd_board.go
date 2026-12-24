package cli

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/assembly"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/lifecycle"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

//

func init() {
	register(Command{
		Name:    "board",
		Group:   GroupGate,
		Summary: "put reviewed units on the train (--ready boards all ready units; --wait waits for in-flight L1)",
		Spec: Spec{
			Positionals: []Positional{{Name: "units", Nargs: Any, Help: "unit name(s) to board, in order (omit with --ready)"}},
			Flags: []Flag{
				{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "target train branch"},
				{Name: "ready", Kind: Bool, Help: "board all open/evicted units whose check and L1 pass (in dependency order)"},
				{Name: "wait", Kind: Bool, Help: "wait for any in-flight background L1 review on target unit(s) to finish before boarding"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "with --wait: max time to wait for each in-flight L1 review"},
				{Name: "keep-worktree", Kind: Bool, Help: "keep the unit worktree instead of removing it"},
				{Name: "fix", Kind: Bool, Help: "board onto a sealed train: this unit fixes what is already on it"},
				{Name: "continue", Kind: Bool, Help: "continue boarding after resolving cherry-pick conflicts"},
				{Name: "abort", Kind: Bool, Help: "abort an in-progress conflicted board"},
				{Name: "auto-resolve", Kind: Bool, Help: "on cherry-pick conflict: abort board, rebase unit onto train with auto-resolve, re-run check+L1, and retry boarding"},
				{Name: "resolve-mode", Kind: Value, Metavar: "MODE", Help: "conflict auto-resolution mode: off, mechanical, or agent (implies --auto-resolve when not off)"},
				{Name: "resolve-runner", Kind: Value, Help: "worker runner for agent conflict resolution"},
				{Name: "resolve-model", Kind: Value, Help: "worker model for agent conflict resolution"},
				{Name: "resolve-cmd", Kind: Value, Metavar: "CMD", Help: "one-off shell command for agent conflict resolution"},
				{Name: "resolve-timeout", Kind: Value, Metavar: "DURATION", Help: "per-step timeout for agent conflict resolution"},
				{Name: "resolve-max-files", Kind: Value, Metavar: "N", Help: "maximum conflicted files per commit eligible for auto-resolve"},
				{Name: "override", Kind: Bool, Help: "board although the gate is not PASS; recorded with your identity and --reason (human identities only; refusing agent:* is a guardrail, not authentication)"},
				{Name: "reason", Kind: Value, Metavar: "TEXT", Help: "why the gate is overridden (with --override)"},
				{Name: "force", Kind: Bool, Hidden: true, Help: "removed: use --override --reason"},
			},
		},
		Run: runBoard,
	})
}

// readyUnitsToBoard returns open/evicted Go units whose worktrees exist, are
// clean, and either pass GateBoard against trainBranch or only wait on other
// ready units in the same batch, ordered topologically so dependencies board first.
func readyUnitsToBoard(c *Ctx, st *state.State, trainBranch string) []string {
	type cand struct {
		name    string
		deps    []string
		verdict judge.Verdict
	}
	var cands []*cand
	byName := map[string]*cand{}
	for _, name := range st.UnitNames() {
		u := st.Units[name]
		if u.Owner == state.OwnerPython || (u.Status != state.UnitOpen && u.Status != state.UnitEvicted) {
			continue
		}
		if u.Worktree == "" || !exists(u.Worktree) {
			continue
		}
		if dirty, err := c.GitAt(u.Worktree).Dirty(); err != nil || dirty {
			continue
		}
		v, err := c.VerdictOn(judge.GateBoard, model.UnitSubject(name), trainBranch)
		if err != nil {
			continue
		}
		// Keep units that either PASS outright or only have unmet ItemDeps.
		ok := true
		var missingDeps []string
		for _, it := range v.Items {
			if it.Result == model.PASS {
				continue
			}
			if it.Kind != judge.ItemDeps {
				ok = false
				break
			}
			missingDeps = append(missingDeps, it.Name)
		}
		if !ok {
			continue
		}
		cd := &cand{name: name, deps: missingDeps, verdict: v}
		cands = append(cands, cd)
		byName[name] = cd
	}

	// Iteratively select units whose missing deps are already in the selected batch.
	selected := map[string]bool{}
	var ordered []string
	for {
		progressed := false
		for _, cd := range cands {
			if selected[cd.name] {
				continue
			}
			allMet := true
			for _, d := range cd.deps {
				if !selected[d] {
					allMet = false
					break
				}
			}
			if allMet {
				selected[cd.name] = true
				ordered = append(ordered, cd.name)
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	return ordered
}

func runBoard(c *Ctx) error {
	switch override, reason := c.Args.Bool("override"), c.Args.String("reason"); {
	case c.Args.Bool("force"):
		return Usagef("--force is gone: pass --override --reason \"<why>\" to board past the gate (the override is recorded)")
	case reason != "" && !override:
		return Usagef("--reason goes with --override")
	case override && reason == "":
		return Usagef("--override needs --reason \"<why>\"")
	case override && !c.Identity.Known():
		return Refusef("an override needs an identity: %s", model.IdentifyHint)
	case override && c.Identity.IsAgent():
		return Refusef("agent identity %q cannot use --override; only a human may override a board gate — ask a human to inspect the verdict and run this command with their identity", c.Identity.Label)
	}
	waitTimeout, err := c.Args.Duration("timeout", 0)
	if err != nil {
		return err
	}
	if c.Args.Bool("ready") && len(c.Args.Strings("units")) > 0 {
		return Usagef("--ready cannot be combined with explicit unit names")
	}
	r, err := newAssembly(c)
	if err != nil {
		return err
	}
	return r.done(c, func() error {
		st, err := c.State()
		if err != nil {
			return err
		}
		explicit := c.Args.String("train")
		if c.Args.Bool("abort") || c.Args.Bool("continue") {
			t, err := c.ResolveTrain(st, explicit)
			if err != nil {
				return err
			}
			if c.Args.Bool("abort") {
				return r.env.BoardAbort(t.Branch)
			}
			return r.env.BoardContinue(t.Branch, c.Args.Bool("keep-worktree"))
		}

		makeLifecycleEnv := func() *lifecycle.Env {
			return newLifecycleEnv(c, c.Stderr, func(cm *ledger.Commit, cerr error) (*ledger.Commit, error) {
				if cerr == nil && cm != nil && cm.Written {
					r.events = append(r.events, cm.Events...)
				}
				return cm, cerr
			})
		}

		units := c.Args.Strings("units")
		if c.Args.Bool("wait") {
			if st, err = c.State(); err != nil {
				return err
			}
			waitList := units
			if c.Args.Bool("ready") {
				for _, name := range st.UnitNames() {
					u := st.Units[name]
					if u.Owner != state.OwnerPython && (u.Status == state.UnitOpen || u.Status == state.UnitEvicted) && u.Worktree != "" && exists(u.Worktree) {
						if head, herr := c.GitAt(u.Worktree).RevParse("HEAD"); herr == nil && review.InFlight(u.ReviewRunning, head, c.Now()) {
							waitList = append(waitList, name)
						}
					}
				}
				sort.Strings(waitList)
			}
			for _, name := range waitList {
				u := st.Units[name]
				if u == nil || u.Worktree == "" || !exists(u.Worktree) {
					continue
				}
				head, herr := c.GitAt(u.Worktree).RevParse("HEAD")
				if herr != nil {
					continue
				}
				if _, werr := waitBackgroundReview(c, name, head, waitTimeout); werr != nil {
					return werr
				}
			}
		}

		autoRollover := explicit == "" && c.Session == "" && !c.Args.Bool("fix")
		if c.Args.Bool("ready") {
			if st, err = c.State(); err != nil {
				return err
			}
			evalTrain := ""
			if !autoRollover {
				t, rerr := c.ResolveTrain(st, explicit)
				if rerr != nil {
					return rerr
				}
				evalTrain = t.Branch
			} else if col := rules.Collecting(st); len(col) == 1 && !col[0].WindowExpired(c.Now()) {
				evalTrain = col[0].Branch
			}
			units = readyUnitsToBoard(c, st, evalTrain)
			if len(units) == 0 {
				if evalTrain != "" {
					fmt.Fprintf(r.env.Out, "No ready units to board onto %s.\n", evalTrain)
				} else {
					fmt.Fprintln(r.env.Out, "No ready units to board.")
				}
				return nil
			}
		}
		if len(units) == 0 {
			return Usagef("specify unit name(s) to board, or use --ready")
		}

		if st, err = c.State(); err != nil {
			return err
		}
		// Before lazily creating a brand-new clock train for explicit unit
		// names, pre-validate that the units exist, are clean, and pass the
		// board gate (when not --override) so a refused `gtrain board` never
		// creates or retires an empty 0-unit clock train.
		if autoRollover && !c.Args.Bool("ready") && len(rules.Collecting(st)) == 0 {
			priorInBatch := map[string]bool{}
			boardable := 0
			for _, name := range units {
				u := st.Units[name]
				if u == nil {
					return Failf("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", name, c.Prog, c.Prog)
				}
				if u.Status == state.UnitBoarded {
					priorInBatch[name] = true
					continue
				}
				if u.Worktree == "" || !exists(u.Worktree) {
					return Failf("worktree missing for '%s': %s", name, u.Worktree)
				}
				if dirty, derr := c.GitAt(u.Worktree).Dirty(); derr != nil {
					return derr
				} else if dirty {
					return Failf("unit '%s' has uncommitted changes in %s", name, u.Worktree)
				}
				if !c.Args.Bool("override") {
					if v, verr := c.VerdictOn(judge.GateBoard, model.UnitSubject(name), ""); verr == nil && v.Result != model.PASS {
						blocked := false
						for _, it := range v.Items {
							if it.Result == model.PASS {
								continue
							}
							if it.Kind == judge.ItemDeps && priorInBatch[it.Name] {
								continue
							}
							blocked = true
							break
						}
						if blocked {
							fmt.Fprintln(c.Stderr, v.Text())
							return Refusef("unit '%s' does not pass the board gate (%s)", name, v.Result)
						}
					}
				}
				priorInBatch[name] = true
				boardable++
			}
			if boardable == 0 {
				fmt.Fprintln(r.env.Out, "Nothing to board (all specified units are already boarded).")
				return nil
			}
		}
		t, err := c.ResolveTrain(st, explicit)
		knownTrains := map[string]bool{}
		for name := range st.Trains {
			knownTrains[name] = true
		}
		freshEmptyBranch := ""
		// For normal boarding (no explicit --train / TRAIN_NAME and not --fix),
		// lazily open or roll over the collecting clock train now that we have
		// unit(s) to board.
		if autoRollover {
			prev := t
			nt, nerr := lifecycle.EnsureCollectingTrain(makeLifecycleEnv(), false)
			if nerr != nil {
				return mapLifecycleErr(nerr)
			}
			if nt != nil {
				if !knownTrains[nt.Branch] {
					freshEmptyBranch = nt.Branch
				}
				if prev != nil && prev.Branch != nt.Branch {
					why := "expired"
					if prev.Closed() {
						why = prev.Status
					} else if prev.Sealed() {
						why = "sealed"
					}
					c.Eprintf("Boarding onto collecting train %s (active train %s is %s).\n", nt.Branch, prev.Branch, why)
				}
				t, err = nt, nil
			} else if err != nil || t.Sealed() || t.Closed() {
				if col := rules.Collecting(st); len(col) == 1 {
					if t != nil && t.Branch != col[0].Branch {
						c.Eprintf("Boarding onto collecting train %s (active train %s is %s).\n", col[0].Branch, t.Branch, func() string {
							if t.Closed() {
								return t.Status
							}
							return "sealed"
						}())
					}
					t, err = col[0], nil
				}
			}
		}
		if err != nil {
			return err
		}

		cleanupFreshEmpty := func() {
			if freshEmptyBranch == "" {
				return
			}
			if exists(filepath.Join(c.WorktreeBase(), "_board")) {
				return
			}
			curSt, serr := c.State()
			if serr != nil {
				return
			}
			if tr := curSt.Train(freshEmptyBranch); tr != nil && !tr.HasContent() && !tr.Closed() {
				_ = lifecycle.RetireTrain(makeLifecycleEnv(), lifecycle.RetireTrainOptions{
					Train:  freshEmptyBranch,
					Reason: "board-failed-empty",
				})
			}
		}

		resolveMode := strings.ToLower(strings.TrimSpace(c.Args.String("resolve-mode")))
		autoResolve := c.Args.Bool("auto-resolve") || (resolveMode != "" && resolveMode != policy.AutoResolveOff)
		pol, perr := c.Policy()
		if perr != nil {
			pol = policy.Default()
		}
		autoSealCap := !c.Args.Bool("fix") && pol.Schedule.AutoRolloverEnabled()
		maybeSealFull := func(branch string) (bool, error) {
			if !autoSealCap {
				return false, nil
			}
			curSt, serr := c.State()
			if serr != nil {
				return false, serr
			}
			tr := curSt.Train(branch)
			if tr == nil || tr.Closed() || tr.Sealed() || tr.Owner == state.OwnerPython {
				return false, nil
			}
			threshold := rules.TrainSealThreshold(curSt, pol)
			if threshold <= 0 || len(tr.Units) < threshold {
				return false, nil
			}
			if serr := mapLifecycleErr(lifecycle.SealWithOptions(makeLifecycleEnv(), lifecycle.SealOptions{
				Train: tr.Branch, Auto: true, Reason: "capacity",
			})); serr != nil {
				return false, serr
			}
			c.Eprintf("Auto-sealed %s (capacity: %d/%d units); ready for dispatch.\n", tr.Branch, len(tr.Units), threshold)
			return true, nil
		}

		boardBatch := func(branch string, batch []string) error {
			if !autoResolve {
				return r.env.Board(assembly.BoardOptions{
					Train: branch, Units: batch, KeepWorktree: c.Args.Bool("keep-worktree"),
					Fix: c.Args.Bool("fix"), Override: c.Args.Bool("override"), Reason: c.Args.String("reason"),
				})
			}
			resolveTimeout, err := c.Args.Duration("resolve-timeout", 0)
			if err != nil {
				return err
			}
			resolveMaxFiles, err := c.Args.Int("resolve-max-files", 0)
			if err != nil {
				return err
			}
			resolveOpts := lifecycle.RebaseOptions{
				AutoResolve: true,
				ResolveMode: resolveMode,
				Runner:      c.Args.String("resolve-runner"),
				Model:       c.Args.String("resolve-model"),
				Cmd:         c.Args.String("resolve-cmd"),
				Timeout:     resolveTimeout,
				MaxFiles:    resolveMaxFiles,
			}
			return boardUnitsWithAutoResolve(c, r, branch, batch, boardResolveArgs{
				keepWorktree: c.Args.Bool("keep-worktree"),
				fix:          c.Args.Bool("fix"),
				override:     c.Args.Bool("override"),
				reason:       c.Args.String("reason"),
				waitTimeout:  waitTimeout,
				resolve:      resolveOpts,
			})
		}

		if !autoRollover || !autoSealCap || len(units) == 0 {
			if err := boardBatch(t.Branch, units); err != nil {
				cleanupFreshEmpty()
				return err
			}
			_, err = maybeSealFull(t.Branch)
			return err
		}

		// When auto-rollover and capacity auto-seal are active and no explicit
		// --train is pinned, slice large batches across consecutive trains: once
		// a train reaches its full threshold, seal it (capacity) and stack the
		// next collecting train for the remaining units.
		remaining := units
		curBranch := t.Branch
		for len(remaining) > 0 {
			curSt, serr := c.State()
			if serr != nil {
				return serr
			}
			tr := curSt.Train(curBranch)
			threshold := rules.TrainSealThreshold(curSt, pol)
			take := len(remaining)
			if tr != nil && !tr.Sealed() && threshold > 0 {
				room := threshold - len(tr.Units)
				if room <= 0 {
					if _, serr := maybeSealFull(curBranch); serr != nil {
						return serr
					}
					nt, nerr := lifecycle.EnsureCollectingTrain(makeLifecycleEnv(), false)
					if nerr != nil {
						return mapLifecycleErr(nerr)
					}
					if nt == nil {
						break
					}
					freshEmptyBranch = nt.Branch
					curBranch = nt.Branch
					continue
				}
				if take > room {
					take = room
				}
			}
			if err := boardBatch(curBranch, remaining[:take]); err != nil {
				cleanupFreshEmpty()
				return err
			}
			freshEmptyBranch = ""
			remaining = remaining[take:]
			sealed, serr := maybeSealFull(curBranch)
			if serr != nil {
				return serr
			}
			if len(remaining) > 0 && sealed {
				nt, nerr := lifecycle.EnsureCollectingTrain(makeLifecycleEnv(), false)
				if nerr != nil {
					return mapLifecycleErr(nerr)
				}
				if nt == nil {
					return Failf("could not open next collecting train after sealing %s", curBranch)
				}
				c.Eprintf("Rolling over remaining %d unit(s) onto newly stacked %s.\n", len(remaining), nt.Branch)
				freshEmptyBranch = nt.Branch
				curBranch = nt.Branch
			}
		}
		return nil
	}())
}

type boardResolveArgs struct {
	keepWorktree bool
	fix          bool
	override     bool
	reason       string
	waitTimeout  time.Duration
	resolve      lifecycle.RebaseOptions
}

func boardUnitsWithAutoResolve(c *Ctx, r *assemblyRun, trainBranch string, units []string, args boardResolveArgs) error {
	for _, uName := range units {
		opts := assembly.BoardOptions{
			Train: trainBranch, Units: []string{uName}, KeepWorktree: args.keepWorktree,
			Fix: args.fix, Override: args.override, Reason: args.reason,
		}
		err := r.env.Board(opts)
		if err == nil {
			continue
		}
		// Only intervene when Board paused specifically on a cherry-pick
		// conflict for this unit; any gate/hygiene/state error propagates as-is.
		st, serr := c.State()
		if serr != nil || st.PendingBoard == nil || st.PendingBoard.Train != trainBranch || st.PendingBoard.Unit != uName {
			return err
		}
		c.Eprintf("Board conflict for '%s' onto %s; aborting paused board and running rebase --auto-resolve...\n", uName, trainBranch)
		if aerr := r.env.BoardAbort(trainBranch); aerr != nil {
			return aerr
		}
		le := newLifecycleEnv(c, c.Stderr, func(cm *ledger.Commit, cerr error) (*ledger.Commit, error) {
			if cerr == nil && cm != nil && cm.Written {
				r.events = append(r.events, cm.Events...)
			}
			return cm, cerr
		})
		reb := args.resolve
		reb.Unit = uName
		reb.Onto = trainBranch
		reb.Train = trainBranch
		if rerr := lifecycle.Rebase(le, reb); rerr != nil {
			return mapLifecycleErr(rerr)
		}
		c.Eprintf("Re-checking auto-resolved unit '%s' (check + L1 review) before boarding...\n", uName)
		if cerr := runUnitCheckWithArgs(c, []string{uName, "--allow-overlap", "--no-review"}, 0); cerr != nil {
			return cerr
		}
		if v, verr := c.VerdictOn(judge.GateBoard, model.UnitSubject(uName), trainBranch); verr == nil && v.Result != model.PASS {
			needsReview := false
			for _, it := range v.Items {
				if it.Kind == judge.ItemReview && it.Result != model.PASS {
					needsReview = true
					break
				}
			}
			if needsReview {
				if rverr := runSubCommand(c, "review", []string{uName}); rverr != nil {
					return rverr
				}
			}
		}
		// Retry boarding on the newly verified tree (never bypasses GateBoard).
		if err = r.env.Board(opts); err != nil {
			return err
		}
	}
	return nil
}

func runSubCommand(c *Ctx, name string, rawArgs []string) error {
	cmd := Lookup(name)
	if cmd == nil {
		return Failf("internal error: unknown subcommand %q", name)
	}
	parsed, err := cmd.Spec.Parse(rawArgs)
	if err != nil {
		return err
	}
	sub := *c
	sub.Cmd, sub.Args = cmd, parsed
	if c.JSON {
		sub.JSON, sub.Stdout = false, c.Stderr
	}
	return cmd.Run(&sub)
}

func runUnitCheckWithArgs(c *Ctx, rawArgs []string, timeout time.Duration) error {
	cmd := Lookup("check")
	parsed, err := cmd.Spec.Parse(rawArgs)
	if err != nil {
		return err
	}
	sub := *c
	sub.Cmd, sub.Args, sub.unitCheck = cmd, parsed, nil
	if c.JSON {
		sub.JSON, sub.Stdout = false, c.Stderr
	}
	return checkUnit(&sub, timeout)
}
