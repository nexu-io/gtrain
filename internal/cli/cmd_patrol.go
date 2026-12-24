package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/assembly"
	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/lifecycle"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

func init() {
	register(Command{
		Name:    "patrol",
		Group:   GroupDelivery,
		Summary: "run scheduled cutoffs (--cutoff), merge green PRs (--merge), and report cadence/ghost units",
		Spec: Spec{Flags: []Flag{
			{Name: "cutoff", Kind: Bool, Help: "execute scheduled and capacity cutoffs (auto-board ready units, retire expired empty trains, seal expired or full trains, and run check/coupling/dispatch per policy.schedule.cutoff_action)"},
			{Name: "merge", Kind: Bool, Help: "mark GREEN dispatched PRs ready and merge them automatically"},
			{Name: "seal-at", Kind: Value, Default: "0", Metavar: "N", Help: "override full-train unit threshold for auto-sealing (0 = policy.schedule.seal_at_units, default 8)"},
			{Name: "dry-run", Kind: Bool, Help: "report what patrol would do without mutating state, boarding, sealing, dispatching, or merging"},
		}},
		Run: runPatrol,
	})
}

// patrolRunSub invokes another registered CLI command inside patrol with JSON
// disabled on the child so patrol's own JSON output stays clean.
func patrolRunSub(c *Ctx, name string, argv ...string) error {
	return patrolRunSubAt(c, nil, name, argv...)
}

func patrolRunSubAt(c *Ctx, nowFn func() time.Time, name string, argv ...string) error {
	cmd := Lookup(name)
	if cmd == nil {
		return fmt.Errorf("command %q not registered", name)
	}
	spec := commandSpec(cmd)
	args, err := spec.Parse(argv)
	if err != nil {
		return err
	}
	sub := *c
	sub.Cmd, sub.Args = cmd, args
	sub.JSON = false
	if nowFn != nil {
		sub.Now = nowFn
	}
	if c.JSON {
		sub.Stdout = c.Stderr
	}
	return cmd.Run(&sub)
}

// patrolLock serializes the quick part of a patrol (CI refresh, merge,
// auto-board, seal); patrolAdvanceLock the long one (check, bisect,
// coupling and dispatch of a sealed train). They are separate so that the
// periodic invocations keep merging and sealing while one process spends
// an hour on a train.
const (
	patrolLock        = "patrol.lock"
	patrolAdvanceLock = "patrol-advance.lock"
)

// acquirePatrolLock takes a non-blocking exclusive flock on <stateDir>/<name>
// so overlapping periodic invocations (e.g. launchd every 5m while check
// --train is running) step aside instead of colliding.
func acquirePatrolLock(stateDir, name string) (release func(), busy bool, err error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, false, err
	}
	path := filepath.Join(stateDir, name)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, true, nil
		}
		return nil, false, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}, false, nil
}

func formatPatrolDur(d time.Duration) string {
	if d < time.Minute {
		return "<1m"
	}
	d = d.Round(time.Minute)
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	if h == 0 {
		return fmt.Sprintf("%dm", m)
	}
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%02dm", h, m)
}

// The quick part of a patrol and the advance of a sealed train run in
// different processes, so each keeps the dedup record of its own alerts:
// neither clears or overwrites what the other last sent.
const (
	patrolAlertState        = "patrol-alert.last"
	patrolAdvanceAlertState = "patrol-advance-alert.last"
)

// patrolEmitAlerts dispatches deduplicated alerts (at most once per hour per
// unchanged alert set) via policy.schedule.alert_cmd or TRAIN_PATROL_ALERT_CMD.
// stateName is the dedup record of the phase the alerts come from; an empty
// set clears it.
func patrolEmitAlerts(c *Ctx, pol *policy.Policy, stateName string, alerts []string) {
	stateFile := filepath.Join(c.Ledger.Dir, stateName)
	if len(alerts) == 0 {
		_ = os.Remove(stateFile)
		return
	}
	cmd := strings.TrimSpace(pol.Schedule.AlertCmd)
	if envCmd, _ := proc.Getenv(c.Env, "TRAIN_PATROL_ALERT_CMD"); strings.TrimSpace(envCmd) != "" {
		cmd = strings.TrimSpace(envCmd)
	}
	if cmd == "" {
		return
	}
	msg := fmt.Sprintf("[%s] gtrain patrol blocked:\n- %s", c.Repo.Name, strings.Join(alerts, "\n- "))
	sum := sha256.Sum256([]byte(msg))
	sig := hex.EncodeToString(sum[:8])
	now := c.Now()
	if prev, err := os.ReadFile(stateFile); err == nil {
		parts := strings.SplitN(strings.TrimSpace(string(prev)), " ", 2)
		if len(parts) == 2 && parts[0] == sig {
			if lastAt, perr := time.Parse(time.RFC3339, parts[1]); perr == nil && now.Sub(lastAt) < time.Hour {
				return
			}
		}
	}
	env := proc.Setenv(append([]string(nil), c.Env...), "TRAIN_ALERT_REPO", c.Repo.Name)
	env = proc.Setenv(env, "TRAIN_ALERT_MESSAGE", msg)
	_, err := proc.Run(c.Context, proc.Cmd{
		Shell:   cmd,
		Dir:     c.Repo.Main,
		Env:     env,
		Stdin:   strings.NewReader(msg + "\n"),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "  warning: patrol alert_cmd failed: %v\n", err)
		return
	}
	_ = os.WriteFile(stateFile, []byte(sig+" "+now.UTC().Format(time.RFC3339)+"\n"), 0o644)
}

// patrolBeforeAdvanceLock is a test seam: it runs just before a patrol
// tries the advance lock, where another process may finish its advance.
var patrolBeforeAdvanceLock func()

// patrolAfterBisect is a test seam: it runs after patrol bisected the
// failed steps of a check, where a check started by someone else may have
// finished.
var patrolAfterBisect func()

// errPatrolTrainMoved: while patrol bisected the last check of a train,
// another check of it finished or its head moved (a fix boarded). What
// patrol read of the train is out of date, so it leaves the train to the
// next tick.
var errPatrolTrainMoved = errors.New("the train was checked or changed meanwhile")

func runPatrol(c *Ctx) error {
	sealAtFlag, err := c.Args.Int("seal-at", 0)
	if err != nil {
		return err
	}
	dryRun := c.Args.Bool("dry-run")
	doCutoff := c.Args.Bool("cutoff") && !dryRun
	doMerge := c.Args.Bool("merge") && !dryRun
	out := dlvOut(c)

	release := func() {}
	if doCutoff || doMerge {
		rel, busy, lerr := acquirePatrolLock(c.Ledger.Dir, patrolLock)
		if lerr != nil {
			return lerr
		}
		if busy {
			msg := "patrol already running in another process; skipping"
			if c.JSON {
				return c.PrintJSON(map[string]any{"actions": []string{msg}, "alerts": []string{}, "ghosts": []string{}, "skipped": true})
			}
			fmt.Fprintf(out, "  %s\n", msg)
			return nil
		}
		release = rel
		defer release()
	}

	st, err := c.State()
	if err != nil {
		return err
	}
	pol := verdictPolicy(c)
	now := c.Now()

	var actions []string
	var alerts []string

	// 1. Inspect dispatched trains first: refresh CI and merge if GREEN + --merge.
	//    Merging first frees WIP PR slots and stack depth for step 2/3 below.
	for _, name := range st.TrainNames() {
		t := st.Trains[name]
		if t.Status != state.TrainDispatched || t.PR.Number == 0 || t.Owner == state.OwnerPython {
			continue
		}
		_ = patrolRunSub(c, "ci", "--train", t.Branch)
		st, err = c.State()
		if err != nil {
			return err
		}
		t = st.Trains[name]
		if t == nil || t.Closed() {
			continue
		}
		v := judgeOne(c, st, pol, judge.GateMerge, model.TrainSubject(t.Branch))
		patrolNoteRerunPending(c.Ledger.Dir, t)
		if v.Result == model.PASS {
			if doMerge {
				if merr := patrolRunSub(c, "pr", "--train", t.Branch, "--ready", "--merge"); merr != nil {
					fmt.Fprintf(c.Stderr, "  patrol: merge %s failed: %v\n", t.Branch, merr)
					msg := fmt.Sprintf("merge-failed %s (PR #%d): %v", t.Branch, t.PR.Number, merr)
					actions = append(actions, msg)
					alerts = append(alerts, msg)
				} else {
					actions = append(actions, fmt.Sprintf("merged %s (PR #%d)", t.Branch, t.PR.Number))
				}
			} else {
				actions = append(actions, fmt.Sprintf("ready-to-merge %s (PR #%d): `%s pr --train %s --ready --merge`", t.Branch, t.PR.Number, c.Prog, t.Short()))
			}
		} else if dlvHumanMissing(v) {
			msg := fmt.Sprintf("needs-human-confirm %s (PR #%d touches sensitive paths): run `%s pr --train %s --ready --merge` interactively", t.Branch, t.PR.Number, c.Prog, t.Short())
			actions = append(actions, msg)
			alerts = append(alerts, msg)
		} else if v.Result == model.FAIL {
			if handled, act, al := patrolHealFailedCI(c, pol, t, doCutoff, dryRun || (!doCutoff && !doMerge)); handled {
				actions = append(actions, act)
				if al != "" {
					alerts = append(alerts, al)
				}
				if st, err = c.State(); err != nil {
					return err
				}
			} else {
				msg := fmt.Sprintf("ci-failed %s (PR #%d): inspect with `%s ci --train %s`", t.Branch, t.PR.Number, c.Prog, t.Short())
				actions = append(actions, msg)
				alerts = append(alerts, msg)
			}
		} else {
			actions = append(actions, fmt.Sprintf("waiting %s (PR #%d): %s", t.Branch, t.PR.Number, v.Result))
		}
	}

	// 2. Check collecting trains for scheduled cutoff or unit-count cadence.
	st, err = c.State()
	if err != nil {
		return err
	}
	le := newLifecycleEnv(c, out, nil)
	if pol.Schedule.AutoOpenForReadyEnabled() && len(rules.Collecting(st)) == 0 {
		if ready := readyUnitsToBoard(c, st, ""); len(ready) > 0 {
			if doCutoff {
				resolveMode := pol.Schedule.AutoResolveMode()
				for _, uName := range ready {
					boardArgs := []string{}
					if resolveMode != policy.AutoResolveOff {
						boardArgs = append(boardArgs, "--auto-resolve", "--resolve-mode", resolveMode)
					}
					boardArgs = append(boardArgs, uName)
					if berr := patrolRunSub(c, "board", boardArgs...); berr != nil {
						if curSt, serr := c.State(); serr == nil {
							if col := rules.Collecting(curSt); len(col) == 1 {
								_ = patrolRunSub(c, "board", "--train", col[0].Branch, "--abort")
								if afterAbort, aerr := c.State(); aerr == nil {
									if tr := afterAbort.Train(col[0].Branch); tr != nil && !tr.HasContent() && !tr.Closed() {
										_ = lifecycle.RetireTrain(le, lifecycle.RetireTrainOptions{
											Train:  tr.Branch,
											Reason: "board-failed-empty",
										})
									}
								}
							}
						}
						actions = append(actions, fmt.Sprintf("auto-board-skipped %s: %v", uName, berr))
					} else {
						boardedOnto := ""
						if curSt, serr := c.State(); serr == nil {
							if u := curSt.Units[uName]; u != nil {
								boardedOnto = u.BoardedTrain
							}
						}
						if boardedOnto != "" {
							actions = append(actions, fmt.Sprintf("auto-boarded %s onto %s", uName, boardedOnto))
						} else {
							actions = append(actions, fmt.Sprintf("auto-boarded %s", uName))
						}
					}
				}
				if st, err = c.State(); err != nil {
					return err
				}
			} else {
				actions = append(actions, fmt.Sprintf("ready-to-board onto new collecting train: %s", strings.Join(ready, ", ")))
			}
		}
	}
	for _, t := range rules.Collecting(st) {
		if t.Owner == state.OwnerPython {
			continue
		}
		if t.WindowExpired(now) {
			sealTime, _ := t.SealTime()
			closedAt := sealTime.Local().Format("15:04")

			// Before sealing/retiring a due train, auto-board any open units
			// that are already check+L1 PASS so they don't miss the train just
			// because nobody ran `gtrain board` yet.
			if pol.Schedule.AutoBoardReadyEnabled() {
				ready := readyUnitsToBoard(c, st, t.Branch)
				if len(ready) > 0 {
					if doCutoff {
						preCutoffNow := func() time.Time { return sealTime.Add(-time.Second) }
						resolveMode := pol.Schedule.AutoResolveMode()
						for _, uName := range ready {
							boardArgs := []string{"--train", t.Branch}
							if resolveMode != policy.AutoResolveOff {
								boardArgs = append(boardArgs, "--auto-resolve", "--resolve-mode", resolveMode)
							}
							boardArgs = append(boardArgs, uName)
							if berr := patrolRunSubAt(c, preCutoffNow, "board", boardArgs...); berr != nil {
								// Clean up any conflict worktree so one bad unit never stalls cutoff.
								_ = patrolRunSub(c, "board", "--train", t.Branch, "--abort")
								actions = append(actions, fmt.Sprintf("auto-board-skipped %s onto %s: %v", uName, t.Branch, berr))
							} else {
								actions = append(actions, fmt.Sprintf("auto-boarded %s onto %s before cutoff", uName, t.Branch))
							}
						}
						if st, err = c.State(); err != nil {
							return err
						}
						if updated := st.Train(t.Branch); updated != nil {
							t = updated
						}
					} else {
						actions = append(actions, fmt.Sprintf("ready-to-auto-board onto %s before cutoff: %s", t.Branch, strings.Join(ready, ", ")))
					}
				}
			}

			if !t.HasContent() && pol.Schedule.EmptyTrain != policy.EmptyKeep {
				if doCutoff {
					if rerr := mapLifecycleErr(lifecycle.RetireTrain(le, lifecycle.RetireTrainOptions{
						Train: t.Branch, Reason: "empty-window-expired",
					})); rerr != nil {
						msg := fmt.Sprintf("retire-failed %s: %v", t.Branch, rerr)
						actions = append(actions, msg)
						alerts = append(alerts, msg)
					} else {
						actions = append(actions, fmt.Sprintf("retired-empty %s (window closed %s)", t.Branch, closedAt))
					}
				} else {
					actions = append(actions, fmt.Sprintf("expired-empty %s (closed %s): `%s patrol --cutoff` will retire it", t.Branch, closedAt, c.Prog))
				}
				continue
			}
			if doCutoff {
				if serr := mapLifecycleErr(lifecycle.SealWithOptions(le, lifecycle.SealOptions{
					Train: t.Branch, Auto: true, Reason: "schedule",
				})); serr != nil {
					msg := fmt.Sprintf("seal-failed %s: %v", t.Branch, serr)
					actions = append(actions, msg)
					alerts = append(alerts, msg)
				} else {
					actions = append(actions, fmt.Sprintf("sealed %s (schedule cutoff %s, %d units)", t.Branch, closedAt, len(t.Units)))
				}
			} else {
				actions = append(actions, fmt.Sprintf("cutoff-due %s (%d units, closed %s): `%s patrol --cutoff`", t.Branch, len(t.Units), closedAt, c.Prog))
			}
			continue
		}
		winInfo := ""
		if sealTime, ok := t.SealTime(); ok {
			winInfo = fmt.Sprintf(", closes %s, left %s", sealTime.Local().Format("15:04"), formatPatrolDur(sealTime.Sub(now)))
		}
		sealAt := sealAtFlag
		if sealAt <= 0 {
			sealAt = rules.TrainSealThreshold(st, pol)
		}
		if sealAt > 0 && len(t.Units) >= sealAt {
			if doCutoff {
				if serr := mapLifecycleErr(lifecycle.SealWithOptions(le, lifecycle.SealOptions{
					Train: t.Branch, Auto: true, Reason: "capacity",
				})); serr != nil {
					msg := fmt.Sprintf("seal-failed %s: %v", t.Branch, serr)
					actions = append(actions, msg)
					alerts = append(alerts, msg)
				} else {
					actions = append(actions, fmt.Sprintf("sealed %s (capacity %d/%d units)", t.Branch, len(t.Units), sealAt))
				}
			} else {
				actions = append(actions, fmt.Sprintf("capacity-due %s (%d/%d units%s): `%s patrol --cutoff`",
					t.Branch, len(t.Units), sealAt, winInfo, c.Prog))
			}
		} else {
			actions = append(actions, fmt.Sprintf("collecting %s (%d/%d units%s)", t.Branch, len(t.Units), sealAt, winInfo))
		}
	}

	// 3. Advance schedule-sealed trains (including ones previously waiting on
	//    a parent train to land) through check --train -> coupling -> dispatch.
	st, err = c.State()
	if err != nil {
		return err
	}
	// The advance of a sealed train can take an hour (check, a bisect per
	// failed step, the L2 review). It runs under its own lock and the
	// patrol lock is given back first, so the next periodic patrols still
	// refresh CI, merge and seal. Only one process advances at a time; the
	// others report that and leave the alert state to it.
	// advancing: this process holds the advance lock and owns the alerts of
	// the sealed trains. advanceBusy: another one does.
	advancing, advanceBusy := false, false
	var advanceAlerts []string
	// Every alert so far belongs to the quick part. It is read, sent and
	// recorded while the patrol lock is still held, so two patrols never
	// send the same one.
	quickAlerts := alerts
	alerts = nil
	if doCutoff || doMerge {
		patrolEmitAlerts(c, pol, patrolAlertState, quickAlerts)
	}
	if doCutoff && pol.Schedule.CutoffAction != policy.CutoffSeal && patrolHasAdvanceWork(st, c.Git()) {
		if patrolBeforeAdvanceLock != nil {
			patrolBeforeAdvanceLock()
		}
		rel, busy, lerr := acquirePatrolLock(c.Ledger.Dir, patrolAdvanceLock)
		if lerr != nil {
			return lerr
		}
		if busy {
			advanceBusy = true
			actions = append(actions, "advancing: another patrol process is checking, bisecting, reviewing or dispatching a sealed train")
		} else {
			defer rel()
			advancing = true
			// The process that held the lock until now may have checked or
			// dispatched these trains since the state was read.
			if st, err = c.State(); err != nil {
				return err
			}
		}
		release()
	}
	if pol.Schedule.CutoffAction != policy.CutoffSeal && !advanceBusy {
		for attempt := 0; attempt < 4; attempt++ {
			yielded := false
			for _, name := range patrolAdvanceOrder(st, c.Git()) {
				t := st.Trains[name]
				if t == nil {
					continue
				}
				redispatch := patrolNeedsRedispatch(c.Git(), t)
				if !patrolSealed(t) && !redispatch {
					continue
				}
				if t.PendingSync != nil {
					msg := fmt.Sprintf("cutoff-blocked %s: upstream sync paused in %s", t.Branch, t.PendingSync.Worktree)
					actions = append(actions, msg)
					alerts = append(alerts, msg)
					continue
				}
				if st.PendingReplay != nil && st.PendingReplay.Train == t.Branch {
					msg := fmt.Sprintf("cutoff-blocked %s: replay paused in %s", t.Branch, st.PendingReplay.Worktree)
					actions = append(actions, msg)
					alerts = append(alerts, msg)
					continue
				}
				unlandedParent := patrolParentUnlanded(st, t)
				if unlandedParent != "" {
					if !patrolCanPrewarm(st, c.Git(), t) {
						actions = append(actions, fmt.Sprintf("waiting-parent %s (stacked on unlanded %s)", t.Branch, unlandedParent))
						continue
					}
					if !doCutoff {
						if patrolTrainReady(st, c.Git(), t) {
							actions = append(actions, fmt.Sprintf("waiting-parent %s (prewarmed; stacked on unlanded %s)", t.Branch, unlandedParent))
						} else {
							actions = append(actions, fmt.Sprintf("waiting-parent %s (ready-to-prewarm; stacked on unlanded %s): `%s patrol --cutoff`", t.Branch, unlandedParent, c.Prog))
						}
						continue
					}
				} else if !doCutoff {
					actions = append(actions, fmt.Sprintf("ready-to-dispatch %s (%s-sealed, %d units): `%s patrol --cutoff`", t.Branch, t.SealReason, len(t.Units), c.Prog))
					continue
				}

				// Replay stale stacked trains onto their parent (or landed base)
				// before evaluating tree-bound check and L2 evidence so identical
				// trees keep their pre-warmed verdicts and changed trees re-run.
				if t.StaleReason != "" || t.ParentTrain != "" {
					if rerr := refreshStaleTrain(c, t.Branch, false); rerr != nil {
						msg := fmt.Sprintf("cutoff-blocked %s: restack failed (%v)", t.Branch, rerr)
						actions = append(actions, msg)
						alerts = append(alerts, msg)
						continue
					}
					st, err = c.State()
					if err != nil {
						return err
					}
					t = st.Train(name)
					if t == nil {
						continue
					}
					unlandedParent = patrolParentUnlanded(st, t)
				}

				tip, terr := c.Git().RevParse(t.Branch)
				if terr != nil {
					msg := fmt.Sprintf("cutoff-blocked %s: cannot resolve branch: %v", t.Branch, terr)
					actions = append(actions, msg)
					alerts = append(alerts, msg)
					continue
				}
				tipTree, _ := c.Git().Tree(tip)

				// When pre-warming a downstream stacked train (unlandedParent != ""),
				// watch for upstream rewrites or higher-priority redispatch work so
				// we abort stale pre-warming promptly and yield the advance lock
				// back to the front of the stack.
				workCtx := c
				var preempted *atomic.Bool
				stopWatch := func() {}
				if unlandedParent != "" {
					workCtx, preempted, stopWatch = patrolStartPrewarmWatch(c, t.Branch)
				}
				wasPreempted := func() bool {
					return preempted != nil && preempted.Load() && c.Context.Err() == nil
				}

				if !t.CheckBoundTo(tipTree, tip) {
					// A failure at this tip that was already diagnosed waits for
					// someone to change the train; checking it again would only
					// fail again.
					// A check someone else finished meanwhile may have passed,
					// and a head that moved is not the one that failed: running
					// a check now could only lose an answer to a flake, and an
					// alert would speak of a failure that is no longer the last
					// word.
					meanwhile := fmt.Sprintf("waiting %s: the train was checked or changed while a failure was bisected; read again on the next tick", t.Branch)
					if msg, known, culprits, ferr := patrolTrainFailure(workCtx, t, tip); wasPreempted() {
						stopWatch()
						actions = append(actions, fmt.Sprintf("yielded-prewarm %s: upstream train changed or needs priority", t.Branch))
						yielded = true
						break
					} else if errors.Is(ferr, errPatrolTrainMoved) {
						stopWatch()
						actions = append(actions, meanwhile)
						continue
					} else if ferr != nil {
						stopWatch()
						return ferr
					} else if known {
						stopWatch()
						if doCutoff && pol.Schedule.AutoEvictFailedCheckEnabled() && len(culprits) > 0 {
							if dropped, emsg := patrolAutoEvictCheckCulprits(c, t, culprits, msg); len(dropped) > 0 {
								actions = append(actions, emsg)
								alerts = append(alerts, emsg)
								yielded = true
								break
							}
						}
						actions = append(actions, msg)
						alerts = append(alerts, msg)
						continue
					}
					checkArgs := []string{"--train=" + t.Branch}
					if unlandedParent != "" {
						checkArgs = append(checkArgs, "--no-restack")
					}
					if cerr := patrolRunSub(workCtx, "check", checkArgs...); cerr != nil {
						if wasPreempted() {
							stopWatch()
							actions = append(actions, fmt.Sprintf("yielded-prewarm %s: upstream train changed or needs priority", t.Branch))
							yielded = true
							break
						}
						// Without a verdict yet (a flake to re-check) the alert
						// still says what the bisects gave.
						msg, known, culprits, ferr := patrolTrainFailure(workCtx, t, tip)
						if wasPreempted() {
							stopWatch()
							actions = append(actions, fmt.Sprintf("yielded-prewarm %s: upstream train changed or needs priority", t.Branch))
							yielded = true
							break
						}
						if errors.Is(ferr, errPatrolTrainMoved) {
							stopWatch()
							actions = append(actions, meanwhile)
							continue
						}
						if ferr != nil {
							stopWatch()
							return ferr
						}
						// When every failed step was a reusable flake whose
						// bisect head probe just passed and recorded a PASS
						// receipt, re-run `check --train` immediately in this
						// pass so it reuses the receipts instead of alerting
						// and sleeping until the next patrol tick.
						if !known && len(culprits) == 0 && patrolFailedStepsCoveredByReceipts(c, t, tip, tipTree) {
							if rerr := patrolRunSub(workCtx, "check", "--train="+t.Branch); rerr == nil {
								cerr = nil
							} else if wasPreempted() {
								stopWatch()
								actions = append(actions, fmt.Sprintf("yielded-prewarm %s: upstream train changed or needs priority", t.Branch))
								yielded = true
								break
							} else {
								cerr = rerr
							}
						}
						if cerr != nil {
							if msg == "" {
								msg = fmt.Sprintf("cutoff-blocked %s: train check failed (%v)", t.Branch, cerr)
							}
							stopWatch()
							if doCutoff && pol.Schedule.AutoEvictFailedCheckEnabled() && len(culprits) > 0 {
								if dropped, emsg := patrolAutoEvictCheckCulprits(c, t, culprits, msg); len(dropped) > 0 {
									actions = append(actions, emsg)
									alerts = append(alerts, emsg)
									yielded = true
									break
								}
							}
							actions = append(actions, msg)
							alerts = append(alerts, msg)
							continue
						}
					}
					st, err = c.State()
					if err != nil {
						stopWatch()
						return err
					}
					t = st.Train(name)
					tip, _ = c.Git().RevParse(t.Branch)
					tipTree, _ = c.Git().Tree(tip)
				}
				if l2 := t.Coupling.BoundTo(tipTree, tip); t.Reviewable() && (!l2 || st.L2Status(t) != model.PASS) {
					// An L2 review that already blocked this tip waits for
					// someone to change the train, as a diagnosed check failure
					// does: another round on the same content converges nowhere.
					if l2 && st.L2Status(t) == model.FAIL {
						stopWatch()
						why := t.Coupling.Summary
						if open := st.OpenTrainBlockers(t.Branch); len(open) > 0 {
							why = fmt.Sprintf("%d open blocker(s), first %s %s — %s", len(open), open[0].P, open[0].Where, open[0].Title)
						}
						msg := fmt.Sprintf("cutoff-blocked %s: L2 coupling blocked at this head: %s; fix or drop a unit (report: %s)", t.Branch, why, t.Coupling.ReportPath)
						actions = append(actions, msg)
						alerts = append(alerts, msg)
						continue
					}
					couplingArgs := []string{"--train", t.Branch}
					if unlandedParent != "" {
						couplingArgs = append(couplingArgs, "--no-restack")
					}
					if lerr := patrolRunSub(workCtx, "coupling", couplingArgs...); lerr != nil {
						if wasPreempted() {
							stopWatch()
							actions = append(actions, fmt.Sprintf("yielded-prewarm %s: upstream train changed or needs priority", t.Branch))
							yielded = true
							break
						}
						stopWatch()
						msg := fmt.Sprintf("cutoff-blocked %s: L2 coupling failed (%v)", t.Branch, lerr)
						actions = append(actions, msg)
						alerts = append(alerts, msg)
						continue
					}
					st, err = c.State()
					if err != nil {
						stopWatch()
						return err
					}
					t = st.Train(name)
				}
				stopWatch()
				if unlandedParent != "" {
					if stNow, serr := c.State(); serr == nil {
						if cur := stNow.Train(name); cur != nil && patrolParentUnlanded(stNow, cur) == "" {
							// Parent landed cleanly while we finished prewarming:
							// restart the advance pass so this train restacks onto
							// main (inheriting the identical-tree check & L2) and
							// dispatches immediately without waiting for the next tick.
							yielded = true
							break
						}
					}
					actions = append(actions, fmt.Sprintf("waiting-parent %s (prewarmed; stacked on unlanded %s)", t.Branch, unlandedParent))
					continue
				}
				if derr := patrolRunSub(c, "dispatch", "--train", t.Branch); derr != nil {
					msg := fmt.Sprintf("cutoff-blocked %s: dispatch failed (%v)", t.Branch, derr)
					actions = append(actions, msg)
					alerts = append(alerts, msg)
					continue
				}
				st, err = c.State()
				if err != nil {
					return err
				}
				if dt := st.Train(name); dt != nil && dt.PR.Number != 0 {
					actions = append(actions, fmt.Sprintf("dispatched %s (PR #%d)", dt.Branch, dt.PR.Number))
				} else {
					actions = append(actions, fmt.Sprintf("dispatched %s", name))
				}
			}
			if !yielded {
				break
			}
			if st, err = c.State(); err != nil {
				return err
			}
		}
	}

	// 4. Report ghost open units (missing worktree) ready for `retire`.
	var ghosts []string
	for _, name := range st.UnitNames() {
		u := st.Units[name]
		if (u.Status == state.UnitOpen || u.Status == state.UnitEvicted) && (u.Worktree == "" || !exists(u.Worktree)) {
			ghosts = append(ghosts, name)
		}
	}
	sort.Strings(ghosts)
	if len(ghosts) > 0 {
		actions = append(actions, fmt.Sprintf("ghost units (%d missing worktree): `%s retire %s --reason \"superseded\"`",
			len(ghosts), c.Prog, strings.Join(ghosts, " ")))
	}

	// Each phase keeps its own dedup record: every patrol that may write
	// answers for the quick part (above, under the patrol lock), and only
	// the process that held the advance lock for the sealed trains. A
	// patrol that left the advance to another process, or was not asked
	// for one, says nothing of it.
	advanceAlerts = alerts
	alerts = append(append([]string(nil), quickAlerts...), advanceAlerts...)
	if advancing {
		patrolEmitAlerts(c, pol, patrolAdvanceAlertState, advanceAlerts)
	}

	if len(actions) == 0 {
		actions = append(actions, fmt.Sprintf("idle: next `%s board` or `%s start` opens the current scheduled train", c.Prog, c.Prog))
	}
	if c.JSON {
		return c.PrintJSON(map[string]any{"actions": actions, "alerts": alerts, "ghosts": ghosts})
	}
	for _, a := range actions {
		fmt.Fprintf(out, "  %s\n", a)
	}
	return nil
}

// patrolSealed reports whether t is a train patrol advances: auto-sealed by
// schedule cutoff or train capacity, still assembling and holding content.
func patrolSealed(t *state.Train) bool {
	return t.Owner != state.OwnerPython && t.Status == state.TrainAssembling && t.Sealed() &&
		(t.SealReason == "schedule" || t.SealReason == "capacity") && t.HasContent()
}

func patrolHasAdvanceWork(st *state.State, g *gitx.Git) bool {
	for _, name := range st.TrainNames() {
		t := st.Trains[name]
		if patrolSealed(t) || patrolNeedsRedispatch(g, t) {
			return true
		}
	}
	return false
}

// patrolParentUnlanded returns t's parent branch when it exists in state and
// has not landed yet, or "" otherwise.
func patrolParentUnlanded(st *state.State, t *state.Train) string {
	if t.ParentTrain == "" {
		return ""
	}
	if parent := st.Train(t.ParentTrain); parent != nil && parent.Status != state.TrainLanded {
		return t.ParentTrain
	}
	return ""
}

// patrolTrainReady reports whether t is caught up with its parent and already
// holds passing tree-bound check and L2 coupling evidence at its current head.
func patrolTrainReady(st *state.State, g *gitx.Git, t *state.Train) bool {
	if t == nil || t.StaleReason != "" {
		return false
	}
	if why, err := assembly.StaleReason(g, st, t); err != nil || why != "" {
		return false
	}
	tip, err := g.RevParse(t.Branch)
	if err != nil {
		return false
	}
	tree, err := g.Tree(tip)
	if err != nil {
		return false
	}
	if !t.CheckBoundTo(tree, tip) {
		return false
	}
	if t.Reviewable() && (!t.Coupling.BoundTo(tree, tip) || st.L2Status(t) != model.PASS) {
		return false
	}
	return true
}

// patrolCanPrewarm reports whether a sealed stacked train can safely pre-run
// check --train and L2 coupling while waiting for its parent chain to land.
// Pre-warming runs only when every unlanded ancestor's tree is frozen and
// clean (already dispatched to a PR, or sealed and already pre-warmed).
func patrolCanPrewarm(st *state.State, g *gitx.Git, t *state.Train) bool {
	seen := map[string]bool{t.Branch: true}
	for cur := t; cur.ParentTrain != ""; {
		if seen[cur.ParentTrain] {
			return false
		}
		seen[cur.ParentTrain] = true
		anc := st.Train(cur.ParentTrain)
		if anc == nil || anc.Status == state.TrainLanded {
			return true
		}
		if anc.PendingSync != nil || (st.PendingReplay != nil && st.PendingReplay.Train == anc.Branch) {
			return false
		}
		switch {
		case anc.Status == state.TrainDispatched:
			// Parent is already pushed to a PR and waiting on remote CI; if it
			// was rewritten locally (e.g. after poison-pill eviction) or its
			// remote CI is currently failing/conflicting, wait before pre-warming
			// descendants onto a tree likely to be rewritten.
			if patrolNeedsRedispatch(g, anc) {
				return false
			}
			if anc.CI != nil && (anc.CI.Result == model.FAIL || delivery.Conflicting(anc.CI.Mergeable)) {
				return false
			}
		case patrolSealed(anc) && patrolTrainReady(st, g, anc):
			// Intermediate stacked train is already checked and L2-passed.
		default:
			return false
		}
		cur = anc
	}
	return true
}

// patrolStackDepth returns the number of unlanded parent trains below t.
func patrolStackDepth(st *state.State, t *state.Train) int {
	depth := 0
	seen := map[string]bool{t.Branch: true}
	for cur := t; cur != nil && cur.ParentTrain != ""; {
		if seen[cur.ParentTrain] {
			break
		}
		seen[cur.ParentTrain] = true
		anc := st.Train(cur.ParentTrain)
		if anc == nil || anc.Status == state.TrainLanded {
			break
		}
		depth++
		cur = anc
	}
	return depth
}

// patrolAdvanceOrder sorts trains so urgent front-of-stack work always runs
// ahead of speculative downstream pre-warming:
//  0. Dispatched trains whose local head diverged from the PR (needs redispatch)
//  1. Unstacked sealed trains (no unlanded parent)
//  2. Stacked sealed trains (ordered shallower-first so parents prewarm first)
//  3. Everything else
func patrolAdvanceOrder(st *state.State, g *gitx.Git) []string {
	names := append([]string(nil), st.TrainNames()...)
	rank := func(name string) (tier, depth int) {
		t := st.Trains[name]
		if t == nil {
			return 3, 0
		}
		if patrolNeedsRedispatch(g, t) {
			return 0, patrolStackDepth(st, t)
		}
		if patrolSealed(t) {
			d := patrolStackDepth(st, t)
			if d == 0 {
				return 1, 0
			}
			return 2, d
		}
		return 3, 0
	}
	sort.SliceStable(names, func(i, j int) bool {
		ti, di := rank(names[i])
		tj, dj := rank(names[j])
		if ti != tj {
			return ti < tj
		}
		if di != dj {
			return di < dj
		}
		return names[i] < names[j]
	})
	return names
}

// patrolPrewarmWatchInterval controls how often patrol checks whether a
// speculative stacked-train prewarm should yield to upstream changes.
var patrolPrewarmWatchInterval = 5 * time.Second

// patrolStaleOnlyFromCleanParentLand reports whether branch's staleness is
// solely because its direct parent train transitioned cleanly to TrainLanded
// (so restacking onto main will preserve the identical git tree hash and
// preempting an in-flight prewarm would only discard valid work).
func patrolStaleOnlyFromCleanParentLand(st *state.State, t *state.Train, gitWhy string) bool {
	if t == nil || t.ParentTrain == "" {
		return false
	}
	parent := st.Train(t.ParentTrain)
	if parent == nil || parent.Status != state.TrainLanded {
		return false
	}
	want := t.ParentTrain + " landed"
	return (t.StaleReason == "" || t.StaleReason == want) && (gitWhy == "" || gitWhy == want)
}

// patrolShouldPreemptPrewarm reports whether pre-warming branch should stop
// immediately because an ancestor was rewritten/staled or a front-of-stack
// dispatched train now needs redispatch. Clean landing of the parent does not
// preempt: letting the in-flight check/L2 finish preserves tree-bound receipts.
func patrolShouldPreemptPrewarm(c *Ctx, branch string) bool {
	st, err := c.State()
	if err != nil {
		return false
	}
	g := c.Git()
	t := st.Train(branch)
	if t == nil || t.Closed() {
		return true
	}
	if !patrolCanPrewarm(st, g, t) {
		return true
	}
	gitWhy, _ := assembly.StaleReason(g, st, t)
	if (t.StaleReason != "" || gitWhy != "") && !patrolStaleOnlyFromCleanParentLand(st, t, gitWhy) {
		return true
	}
	for _, otherName := range st.TrainNames() {
		other := st.Trains[otherName]
		if other == nil || other.Branch == branch {
			continue
		}
		if patrolNeedsRedispatch(g, other) {
			return true
		}
	}
	return false
}

// patrolFailedStepsCoveredByReceipts reports whether every failing/timed-out
// step of the latest failed train check at tip now holds a reusable PASS
// receipt on tipTree (for example written by a bisect head probe that passed).
func patrolFailedStepsCoveredByReceipts(c *Ctx, t *state.Train, tip, tipTree string) bool {
	if tip == "" || !model.IsHash(tipTree) {
		return false
	}
	events, err := c.Ledger.Read()
	if err != nil {
		return false
	}
	subj := model.TrainSubject(t.Branch)
	var failed []model.CheckStep
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Subject != subj || ev.Type != model.TypeCheckFinished {
			continue
		}
		p, err := model.Decode[model.CheckFinished](ev)
		if err != nil || p.Level != model.LevelTrain || p.Custom {
			continue
		}
		if p.OK || p.SHA != tip {
			return false
		}
		for _, s := range p.Steps {
			if s.Status == model.StepFail || s.Status == model.StepTimeout {
				failed = append(failed, s)
			}
		}
		break
	}
	if len(failed) == 0 {
		return false
	}
	receipts := c.Ledger.Receipts()
	for _, s := range failed {
		rc, err := receipts.Latest(tipTree, s.Name)
		if err != nil || rc == nil || rc.Result != model.PASS || rc.InputKey == "" {
			return false
		}
		if s.DefHash != "" && rc.DefHash != s.DefHash {
			return false
		}
	}
	return true
}

// patrolStartPrewarmWatch derives a cancelable child Ctx for pre-warming a
// stacked train and watches for upstream rewrites or urgent redispatch work.
func patrolStartPrewarmWatch(c *Ctx, branch string) (*Ctx, *atomic.Bool, func()) {
	ctx, cancel := context.WithCancel(c.Context)
	var preempted atomic.Bool
	done := make(chan struct{})
	interval := patrolPrewarmWatchInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if patrolShouldPreemptPrewarm(c, branch) {
					preempted.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	sub := *c
	sub.Context = ctx
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(done)
			cancel()
		})
	}
	return &sub, &preempted, stop
}

// patrolTrainFailure explains the last train check of t when it ran at tip
// and failed on named steps: it bisects each of those steps once, on its
// own, so the alert names the unit to evict for every failure of the run.
// A step that timed out is bisected like one that failed: alone it may
// pass (the machine was busy) or time out again, which the bisect records
// as undecided, and either answer ends the re-checking of this tip.
//
// known is false when there is nothing to explain (no failed check at tip,
// msg is "") or a failed step passed when bisected (a flake): then the
// check runs again, and msg says so beside what the other steps gave. A
// tip is re-checked once: after that a step that fails in the check and
// passes alone is reported instead of re-run every tick. A unit blamed for
// a step at this tip stays blamed across that re-check: the step is not
// bisected a second time.
func patrolTrainFailure(c *Ctx, t *state.Train, tip string) (string, bool, []string, error) {
	// A failed plan check at tip with the bisects that started from it
	// (newest first).
	type failedCheck struct {
		p       model.CheckFinished
		seq     int64 // of its check.finished
		bisects []model.BisectFinished
		landed  []int64 // seq of each of bisects
	}
	// find returns the unbroken run of failed checks at tip, newest first;
	// none when the last check there passed or there is none.
	find := func() ([]failedCheck, error) {
		events, err := c.Ledger.Read()
		if err != nil {
			return nil, err
		}
		subj := model.TrainSubject(t.Branch)
		var checks []failedCheck
		type bisect struct {
			p   model.BisectFinished
			seq int64
		}
		var after []bisect              // older records after the check being scanned, newest first
		started := map[int64][]bisect{} // bisects of tip by the check they started from, newest first
		for i := len(events) - 1; i >= 0; i-- {
			ev := events[i]
			if ev.Subject != subj {
				continue
			}
			switch ev.Type {
			case model.TypeBisectFinished:
				// A bisect explains the check it started from. One that
				// started before the train moved, or while the step still
				// passed, may finish after a later check: it says nothing
				// of that one. Older records name neither head nor check
				// and are placed by their order alone.
				p, err := model.Decode[model.BisectFinished](ev)
				switch {
				case err != nil:
				case p.SHA == "":
					after = append(after, bisect{p, ev.Seq})
				case p.SHA == tip:
					started[p.Check] = append(started[p.Check], bisect{p, ev.Seq})
				}
			case model.TypeCheckFinished:
				p, err := model.Decode[model.CheckFinished](ev)
				if err != nil || p.Level != model.LevelTrain || p.Custom {
					continue
				}
				if p.OK || p.SHA != tip {
					return checks, nil
				}
				fc := failedCheck{p: p, seq: ev.Seq}
				for _, b := range append(started[ev.Seq], after...) {
					fc.bisects, fc.landed = append(fc.bisects, b.p), append(fc.landed, b.seq)
				}
				checks = append(checks, fc)
				after = nil
			}
		}
		return checks, nil
	}
	// of is the newest bisect of step alone. One bisect of several steps
	// names the first unit at which any of them fails, so it says nothing
	// of each.
	of := func(bisects []model.BisectFinished, step string) *model.BisectFinished {
		for i := range bisects {
			if len(bisects[i].Steps) == 1 && bisects[i].Steps[0] == step {
				return &bisects[i]
			}
		}
		return nil
	}
	// stopped are the steps of a check that failed or timed out.
	stopped := func(p model.CheckFinished) (names []string, timedOut map[string]bool) {
		timedOut = map[string]bool{}
		for _, s := range p.Steps {
			switch s.Status {
			case model.StepFail:
				names = append(names, s.Name)
			case model.StepTimeout:
				names = append(names, s.Name)
				timedOut[s.Name] = true
			}
		}
		return names, timedOut
	}
	checks, err := find()
	if err != nil || len(checks) == 0 {
		return "", false, nil, err
	}
	chk, explained := checks[0].p, checks[0].seq
	failed, timedOut := stopped(chk)
	if len(failed) == 0 {
		return "", false, nil, nil
	}
	for _, s := range chk.Steps {
		if s.Status == model.StepSkipped || s.Status == model.StepCancelled {
			// A --fail-fast check stopped at its first failure: the steps
			// it left out may fail too. Nothing is explained until a full
			// check (the one patrol runs) says which steps fail.
			return "", false, nil, nil
		}
	}
	// verdict is the bisect of name that started from this check, or the blame an
	// earlier check at this tip left on it, which a re-check keeps. Only a
	// check in which the step failed counts: a bisect of a step that was
	// passing then is no diagnosis of its failure now.
	verdict := func(name string) *model.BisectFinished {
		if b := of(checks[0].bisects, name); b != nil {
			return b
		}
		for _, fc := range checks[1:] {
			if names, _ := stopped(fc.p); !slices.Contains(names, name) {
				continue
			}
			if b := of(fc.bisects, name); b != nil {
				if b.Result == "culprit" || b.Result == "base-fails" {
					return b
				}
				return nil
			}
		}
		return nil
	}
	berrs := map[string]error{}
	if len(t.Units) > 0 {
		for _, name := range failed {
			if verdict(name) != nil {
				continue
			}
			// Its verdict is read back from the ledger; an error matters
			// only when it stopped the bisect before it recorded one.
			berrs[name] = patrolRunSub(c, "bisect", "--train", t.Branch, "--step", name)
			if err := c.Context.Err(); err != nil {
				return "", false, nil, err // cut off: the steps left are not probed
			}
			if patrolAfterBisect != nil {
				patrolAfterBisect()
			}
			// The steps left failed in the check this one explains, at
			// tip: after a newer check, or at another head, they are not
			// bisected on its behalf, and nothing is advised from it.
			if head, herr := c.Git().RevParse(t.Branch); herr != nil || head != tip {
				return "", false, nil, errPatrolTrainMoved
			}
			if checks, err = find(); err != nil {
				return "", false, nil, err
			}
			if len(checks) == 0 || checks[0].seq != explained {
				return "", false, nil, errPatrolTrainMoved
			}
		}
	}
	// rechecked: this tip already had its re-check. An earlier failed check
	// here had a step that failed in it and then passed alone, and the
	// check being explained finished after that was on record: a check
	// that was already done when the bisect returned is no re-check of
	// it. A bisect of a step that was passing in that check says nothing
	// of a flake, whatever it gave.
	rechecked := false
	for _, fc := range checks[1:] {
		names, _ := stopped(fc.p)
		for _, name := range names {
			for i, b := range fc.bisects { // newest first: its bisect is the newest of name alone that the check could follow
				if len(b.Steps) != 1 || b.Steps[0] != name || fc.landed[i] > checks[0].seq {
					continue
				}
				if b.Result == "passes" {
					rechecked = true
				}
				break
			}
		}
	}
	// One clause per finding, the steps that share it together.
	const passesAlone, passesOnce = "passes", "passes-once"
	pending := false // a flake's re-check is still to come
	allCulprits := len(failed) > 0
	culpritSet := map[string]bool{}
	var order []string
	steps := map[string][]string{}
	add := func(why, name string) {
		if _, ok := steps[why]; !ok {
			order = append(order, why)
		}
		steps[why] = append(steps[why], name)
	}
	for _, name := range failed {
		bis := verdict(name)
		switch {
		case bis == nil && berrs[name] != nil:
			allCulprits = false
			add(fmt.Sprintf("bisect could not run: %v", berrs[name]), name)
		case bis == nil:
			allCulprits = false
			add("bisect did not run", name)
		case bis.Result == "passes" && !rechecked:
			allCulprits = false
			pending = true // the one re-check of this tip
			add(passesOnce, name)
		case bis.Result == "passes":
			allCulprits = false
			add(passesAlone, name)
		case bis.Result == "culprit":
			if bis.Culprit != "" {
				culpritSet[bis.Culprit] = true
			} else {
				allCulprits = false
			}
			add(fmt.Sprintf("bisect blames unit `%s`; evict it with `%s`", bis.Culprit, c.Remedy("drop", bis.Culprit, "--restore-worktree")), name)
		case bis.Result == "base-fails":
			allCulprits = false
			add("it fails on the train base already, before any unit", name)
		case timedOut[name]:
			allCulprits = false
			add("timed out, and alone it gave the bisect no answer either; see "+chk.LogPath, name)
		default:
			allCulprits = false
			add("bisect could not decide; see "+chk.LogPath, name)
		}
	}
	var culprits []string
	if allCulprits && !pending && len(culpritSet) > 0 && len(culpritSet) < len(t.Units) {
		for u := range culpritSet {
			culprits = append(culprits, u)
		}
		sort.Strings(culprits)
	}
	quoted := func(names []string) string { return "'" + strings.Join(names, "', '") + "'" }
	head := fmt.Sprintf("cutoff-blocked %s: train check failed at %s; ", t.Branch, quoted(failed))
	const again = "flaky or order-dependent, so the train is checked once more"
	if len(order) == 1 {
		why := order[0]
		switch why {
		case passesAlone:
			why = "the failing steps pass when bisected alone after a re-check at this tip: flaky or order-dependent; see " + chk.LogPath
		case passesOnce:
			why = "the failing steps pass when bisected alone: " + again
		}
		return head + why, !pending, culprits, nil
	}
	var clauses []string
	for _, why := range order {
		names := steps[why]
		switch why {
		case passesAlone:
			why = "passes when bisected alone after a re-check at this tip: flaky or order-dependent"
		case passesOnce:
			why = "passes when bisected alone: " + again
		}
		clauses = append(clauses, quoted(names)+": "+why)
	}
	return head + strings.Join(clauses, "; "), !pending, culprits, nil
}
