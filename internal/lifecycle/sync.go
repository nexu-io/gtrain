package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/upstream"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// SyncOptions are the flags of `sync`.
type SyncOptions struct {
	Train    string
	Ref      string
	Cmd      string
	Continue bool
	Abort    bool
	Timeout  time.Duration // 0: upstream.timeout
}

// Sync: merge the repository's upstream
// into an empty train as a real merge commit below every unit, or resume a
// conflicted sync with --continue / --abort in the _sync-<train> worktree.
func Sync(e *Env, o SyncOptions) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t, err := e.ResolveTrain(st, o.Train)
	if err != nil {
		return err
	}
	if err := e.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
		return err
	}
	if o.Abort || o.Continue {
		pending := t.PendingSync
		wt := e.worktreePath("_sync-", t.Branch)
		if pending == nil {
			return fail("no upstream sync is open on %s", t.Branch)
		}
		if o.Abort {
			e.closeSync(t.Branch, wt, pending.PreSHA)
			if err := e.commitTrain(t.Branch, model.SyncAborted{Reason: "aborted", Log: pending.Log}); err != nil {
				return err
			}
			e.printf("Aborted the upstream sync; %s is unchanged.\n", t.Branch)
			return nil
		}
		if !exists(wt) {
			return fail("sync worktree %s is gone; run `%s sync --abort` and start over", wt, e.Prog)
		}
		return e.sealSync(t.Branch, wt, "")
	}
	pol, err := e.Policy()
	if err != nil {
		return err
	}
	s, err := upstream.Resolve(pol.Upstream, upstream.Override{Ref: o.Ref, Cmd: o.Cmd, Timeout: o.Timeout})
	if errors.Is(err, upstream.ErrNotConfigured) {
		return fail("this repository has no upstream sync configured. Pass `--ref <upstream ref>` for a plain merge, `--cmd '<command>'`, "+
			"or set upstream.sync_cmd in %s", policy.Path)
	}
	if err != nil {
		return err
	}
	return e.runSync(t.Branch, s, false)
}

func (e *Env) commitTrain(branch string, p model.Payload) error {
	ev, err := trainEvent(branch, p)
	if err == nil {
		_, err = e.Commit(ev)
	}
	return err
}

const (
	autoSyncConflictFile = "auto-sync-conflict.json"
	autoSyncConflictTTL  = 6 * time.Hour
)

type autoSyncConflict struct {
	Cmd         string   `json:"cmd"`
	UpstreamSHA string   `json:"upstream_sha"`
	Refs        []string `json:"refs,omitempty"`
	Conflicts   []string `json:"conflicts,omitempty"`
	At          string   `json:"at"`
}

func (e *Env) autoSyncConflictPath() string {
	if e.LogsDir == "" {
		return ""
	}
	return filepath.Join(e.LogsDir, autoSyncConflictFile)
}

func (e *Env) loadAutoSyncConflict() *autoSyncConflict {
	p := e.autoSyncConflictPath()
	if p == "" {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var c autoSyncConflict
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil
	}
	return &c
}

func (e *Env) saveAutoSyncConflict(c autoSyncConflict) {
	p := e.autoSyncConflictPath()
	if p == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if raw, err := json.MarshalIndent(c, "", "  "); err == nil {
		_ = os.WriteFile(p, raw, 0o644)
	}
}

func (e *Env) clearAutoSyncConflict() {
	if p := e.autoSyncConflictPath(); p != "" {
		_ = os.Remove(p)
	}
}

func (e *Env) refsPointingAt(g *gitx.Git, sha string) []string {
	if sha == "" {
		return nil
	}
	out, err := g.Out("for-each-ref", "--points-at", sha, "--format=%(refname)")
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}
	var refs []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		r := strings.TrimSpace(line)
		if r == "" || strings.HasPrefix(r, "refs/heads/train/") || strings.HasPrefix(r, "refs/heads/unit/") {
			continue
		}
		refs = append(refs, r)
	}
	return refs
}

// shouldSkipAutoSyncConflict reports whether an automated upstream sync on
// start can be skipped because the exact same upstream commit already
// conflicted recently and neither the upstream ref nor the merge state changed.
func (e *Env) shouldSkipAutoSyncConflict(g *gitx.Git, s upstream.Sync, pre string) (*autoSyncConflict, bool) {
	c := e.loadAutoSyncConflict()
	if c == nil || c.Cmd != s.Cmd || c.UpstreamSHA == "" {
		return nil, false
	}
	if at, err := time.Parse(time.RFC3339, c.At); err != nil || e.now().Sub(at) > autoSyncConflictTTL {
		return nil, false
	}
	if merged, err := g.IsAncestor(c.UpstreamSHA, pre); err == nil && merged {
		e.clearAutoSyncConflict()
		return nil, false
	}
	if len(c.Refs) > 0 {
		checked := 0
		for _, ref := range c.Refs {
			cur, err := g.RevParse(ref)
			if err != nil {
				continue
			}
			checked++
			if cur != c.UpstreamSHA {
				return nil, false
			}
		}
		if checked == 0 {
			return nil, false
		}
	}
	return c, true
}

// runSync: prepare the sync worktree on the empty train,
// run the command outside the lock, then seal, pause on conflicts, or put
// the train back. auto (from `start`) never leaves anything open.
func (e *Env) runSync(branch string, s upstream.Sync, auto bool) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t := st.Trains[branch]
	if t == nil {
		return fail("train '%s' not found in state", branch)
	}
	if err := e.RequireGo(model.TrainSubject(branch), t.Owner); err != nil {
		return err
	}
	if err := e.refuseWhileSyncing(t); err != nil {
		return err
	}
	switch {
	case t.Sync != nil:
		return fail("%s already carries an upstream sync (%s)", branch, shortSHA(t.Sync.MergeSHA))
	case len(t.Units) > 0:
		return fail("%s already has boarded units; an upstream sync goes in before anything boards, so give it to the next train", branch)
	case t.ContractSHA != "":
		return fail("%s already has a sealed contract; the upstream sync goes below it, so run it before `%s contract`", branch, e.Prog)
	}
	pre, err := e.resolveSHA(e.Main, branch)
	if err != nil {
		return err
	}
	if pre != t.BaseSHA {
		return fail("%s (%s) has moved off its recorded base %s", branch, shortSHA(pre), shortSHA(t.BaseSHA))
	}
	g := e.git(e.Main)
	if auto {
		if prev, skip := e.shouldSkipAutoSyncConflict(g, s, pre); skip {
			e.printf("Upstream sync skipped on %s: upstream %s already conflicted (%d file(s)); run `%s sync` to resolve manually.\n",
				branch, shortSHA(prev.UpstreamSHA), len(prev.Conflicts), e.Prog)
			return nil
		}
	}
	wt := e.worktreePath("_sync-", branch)
	if exists(wt) {
		return fail("%s already exists; remove it or run `%s sync --abort`", wt, e.Prog)
	}
	if err := os.MkdirAll(e.Base, 0o755); err != nil {
		return err
	}
	if err := g.WorktreeAdd(wt, branch, gitx.WorktreeAddOptions{}); err != nil {
		return err
	}
	ev, err := trainEvent(branch, model.SyncStarted{PreSHA: pre, Worktree: wt, Cmd: s.Cmd, Auto: auto})
	if err != nil {
		return err
	}
	if _, err := e.Update(func(st *state.State) (*model.Event, error) {
		if t := st.Trains[branch]; t == nil || t.PendingSync != nil {
			return nil, fail("an upstream sync was opened on %s meanwhile", branch)
		}
		return &ev, nil
	}); err != nil {
		_ = g.WorktreeRemove(wt, 1)
		_ = g.WorktreePrune()
		return err
	}

	// The command runs outside the writer lock so other sessions go on.
	e.printf("Syncing upstream into %s ...\n", branch)
	log, err := e.logPath("sync-"+shortTrain(branch), ".log")
	if err != nil {
		return err
	}
	ok, excerpt := e.runLogged(wt, "upstream sync", s, log)

	w := e.detachedGit(wt)
	conflicts, _ := w.Unmerged()
	head, _ := w.RevParse("HEAD")
	prepared := mergeHead(w) != "" || head != pre
	switch {
	case len(conflicts) == 0 && !(ok && prepared):
		// Nothing to merge, or a command that died part-way: never seal what
		// a failed command left behind.
		e.closeSync(branch, wt, pre)
		reason := "nothing"
		if !ok {
			reason = "failed"
		}
		if err := e.commitTrain(branch, model.SyncAborted{Reason: reason, Log: log}); err != nil {
			return err
		}
		if ok {
			e.printf("Upstream is already merged into %s; nothing to sync.\n", branch)
			return nil
		}
		return fail("the upstream sync command failed and merged nothing (log: %s)\n%s", log, excerpt)
	case len(conflicts) > 0:
		listing := strings.Join(conflicts, "\n  ")
		if auto {
			mh := mergeHead(w)
			e.closeSync(branch, wt, pre)
			if mh != "" {
				e.saveAutoSyncConflict(autoSyncConflict{
					Cmd:         s.Cmd,
					UpstreamSHA: mh,
					Refs:        e.refsPointingAt(g, mh),
					Conflicts:   conflicts,
					At:          e.now().UTC().Format(time.RFC3339),
				})
			}
			if err := e.commitTrain(branch, model.SyncAborted{Reason: "conflicts", Log: log}); err != nil {
				return err
			}
			e.printf("Upstream sync left out of %s: %d conflict(s) need a person:\n  %s\n", branch, len(conflicts), listing)
			e.printf("The train is unchanged. To take it on before anything boards: %s sync   (log: %s)\n", e.Prog, log)
			return exitQuiet(model.ExitFail)
		}
		if err := e.commitTrain(branch, model.SyncPaused{Log: log, Conflicts: conflicts}); err != nil {
			return err
		}
		e.printf("Upstream merge prepared with %d conflict(s) in %s:\n  %s\n", len(conflicts), wt, listing)
		e.printf("Resolve and `git add` them there (extra commits on top are fine), then: %s sync --continue   (or `%s sync --abort`)\n", e.Prog, e.Prog)
		e.printf("Full log: %s\n", log)
		return exitQuiet(model.ExitFail)
	}
	return e.sealSync(branch, wt, log)
}

// runLogged runs the sync command with its output in log, framed the way
// each step is framed, and prints the step line. It
// returns whether the command passed and, when not, the failure excerpt.
func (e *Env) runLogged(dir, desc string, s upstream.Sync, log string) (bool, string) {
	header := fmt.Sprintf("=== [%s] %s ===\n$ %s\n", model.PyTime(model.FormatTime(e.now())), desc, s.Cmd)
	_ = os.WriteFile(log, []byte(header), 0o644)
	res, err := e.Syncer.Run(e.Context, dir, s, log, e.ProcEnv)
	ok := err == nil && res.OK()
	data, _ := os.ReadFile(log)
	output := strings.TrimPrefix(string(data), header)
	var footer strings.Builder
	switch {
	case err != nil:
		fmt.Fprintf(&footer, "\n[%v]", err)
		output += "\n" + err.Error()
	case res.TimedOut:
		fmt.Fprintf(&footer, "\n[timed out after %ds]", int(s.Timeout.Seconds()))
		output += fmt.Sprintf("\n[timed out after %ds]", int(s.Timeout.Seconds()))
	}
	fmt.Fprintf(&footer, "\n[exit=%d elapsed=%.1fs]\n\n", res.Code, res.Elapsed.Seconds())
	if f, ferr := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o644); ferr == nil {
		_, _ = f.WriteString(footer.String())
		_ = f.Close()
	}
	status := "OK"
	if !ok {
		status = "FAIL"
	}
	e.printf("  [%s] %s (%.1fs)\n", status, desc, res.Elapsed.Seconds())
	if ok {
		return true, ""
	}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) > 35 {
		lines = lines[len(lines)-35:]
	}
	return false, fmt.Sprintf("Failed step: %s\nCommand: %s\n%s", desc, s.Cmd, strings.Join(lines, "\n"))
}

// mergeHead returns MERGE_HEAD of the worktree, or "".
func mergeHead(g *gitx.Git) string {
	sha, err := g.Out("rev-parse", "-q", "--verify", "MERGE_HEAD")
	if err != nil {
		return ""
	}
	return sha
}

// closeSync: drop the sync worktree and put the still
// empty train back on the commit it started from. Best effort.
func (e *Env) closeSync(branch, wt, pre string) {
	g := e.detachedGit(e.Main)
	if exists(wt) {
		w := e.detachedGit(wt)
		_, _ = w.Run("merge", "--abort")
		if pre != "" {
			_, _ = w.Run("reset", "--hard", pre)
		}
		_ = g.WorktreeRemove(wt, 1)
	} else if pre != "" {
		_ = g.BranchForce(branch, pre)
	}
	_ = g.WorktreePrune()
}

// gitMessage is stderr (or stdout) of a failed git call printed.
func gitMessage(err error) string {
	var ge *gitx.Error
	if errors.As(err, &ge) {
		if msg := strings.TrimSpace(ge.Stderr); msg != "" {
			return msg
		}
		return strings.TrimSpace(ge.Stdout)
	}
	return err.Error()
}

// sealSync: commit the prepared merge and make it the
// floor every unit of the train forks from. log overrides the pending log.
func (e *Env) sealSync(branch, wt, log string) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t := st.Trains[branch]
	if t == nil || t.PendingSync == nil {
		return fail("no upstream sync is open on %s", branch)
	}
	pending := t.PendingSync
	pre := pending.PreSHA
	w := e.git(wt)
	if mergeHead(w) != "" {
		left, err := w.Unmerged()
		if err != nil {
			return err
		}
		if len(left) > 0 {
			return fail("%d conflict(s) still unresolved in %s:\n  %s", len(left), wt, strings.Join(left, "\n  "))
		}
		if _, err := w.Run("-c", "core.editor=true", "commit", "--no-edit", "--cleanup=strip"); err != nil {
			return fail("could not commit the merge in %s: %s", wt, gitMessage(err))
		}
	}
	dirty, err := w.Dirty()
	if err != nil {
		return err
	}
	if dirty {
		return fail("uncommitted or untracked files in %s; commit or remove them, then `%s sync --continue`", wt, e.Prog)
	}
	head, err := e.resolveSHA(wt, "HEAD")
	if err != nil {
		return err
	}
	chain, err := w.RevList("--reverse", "--first-parent", pre+".."+head)
	if err != nil {
		return err
	}
	var parents []string
	if len(chain) > 0 {
		out, err := w.Out("rev-list", "--parents", "-n", "1", chain[0])
		if err != nil {
			return err
		}
		parents = strings.Fields(out)[1:]
	}
	if len(parents) != 2 || parents[0] != pre {
		return fail("the first commit above %s in %s must be the upstream merge (two parents, the train base first); "+
			"fix the history there or run `%s sync --abort`", shortSHA(pre), wt, e.Prog)
	}
	if log == "" {
		log = pending.Log
	}
	resolved := append([]string{}, pending.Conflicts...)
	ev, err := trainEvent(branch, model.TrainSynced{MergeSHA: chain[0], VendorSHA: parents[1], Resolved: resolved, Log: log, ContractSHA: head})
	if err != nil {
		return err
	}
	if ev.Content, err = w.Tree(head); err != nil {
		return err
	}
	cm, err := e.Update(func(st *state.State) (*model.Event, error) {
		if t := st.Trains[branch]; t == nil || t.PendingSync == nil {
			return nil, fail("no upstream sync is open on %s", branch)
		}
		return &ev, nil
	})
	if err != nil {
		return err
	}
	g := e.detachedGit(e.Main)
	_ = g.WorktreeRemove(wt, 1)
	_ = g.WorktreePrune()
	e.clearAutoSyncConflict()

	byHand := ""
	if len(resolved) > 0 {
		byHand = fmt.Sprintf(", %d conflict(s) resolved by hand", len(resolved))
	}
	e.printf("Upstream sync sealed on %s @ %s (upstream %s%s).\n", branch, shortSHA(head), shortSHA(parents[1]), byHand)
	e.printf("Units spawned on this train now fork from it; the train must land with a merge commit (`%s pr --merge` does that).\n", e.Prog)
	var early []string
	for name, u := range cm.State.Units {
		if u.Status == state.UnitOpen && u.TargetTrain == branch && u.ForkPoint != head {
			early = append(early, name)
		}
	}
	if len(early) > 0 {
		sort.Strings(early)
		e.printf("Note: open unit(s) %s were forked before the sync; rebase them onto %s before boarding.\n", strings.Join(early, ", "), shortSHA(head))
	}
	return nil
}
