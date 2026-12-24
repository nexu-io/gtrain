package admission

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/state"
)

// ReceiptStore is what admission reads and writes receipts through
// (ledger.Receipts).
type ReceiptStore interface {
	judge.Receipts
	Put(*model.Receipt) error
}

// AdmitDeps are what an admission may use. It runs the case in throwaway
// checkouts only; it never touches the unit worktree or writes events.
type AdmitDeps struct {
	State    *state.State
	Receipts ReceiptStore
	Git      *gitx.Git // main checkout
	Env      []string  // environment of the case runs
	LogDir   string
	Actor    string
	Now      func() time.Time
	Out      io.Writer // progress lines; nil discards
	// Timeout bounds one run of the case: the flag, else the case's own,
	// else policy checks.timeout.
	Timeout time.Duration
}

// AdmitRequest names the case and the proof to collect.
type AdmitRequest struct {
	Case     string
	Unit     string
	Observed bool   // prove it by a failure on the fork point (or At)
	At       string // with Observed: an ancestor of the fork point
}

// AdmitResult is the outcome. Event is the case.admitted to record (nil
// when the case failed on the unit head, was already admitted, or a proof
// run was a setup failure).
type AdmitResult struct {
	Case        string
	Unit        string
	Head        string
	Content     string
	CaseHash    string
	HarnessHash string
	Run         *model.Receipt       // the case at the unit head
	Already     *state.CaseAdmission // a valid earlier admission for these hashes
	Admission   *model.CaseAdmitted
	Event       *model.Event
	// Setup says why a proof run failed for a reason other than the case
	// failing (an exit outside fail_exit_codes, output not matching
	// fail_output, a timeout): nothing is admitted and nothing recorded.
	Setup string
}

// Admitted reports a valid admission and a passing run at the head.
func (r *AdmitResult) Admitted() bool {
	if r.Run == nil || r.Run.Result != model.PASS {
		return false
	}
	return r.Setup == "" && ((r.Already != nil && r.Already.OK) || (r.Admission != nil && r.Admission.OK))
}

// Admit runs case req.Case on the unit head, then, unless it is already
// admitted for its current definition and harness, collects the proof that
// it can fail: every declared fault injected into the head makes it fail,
// or (Observed) it fails on the unit's fork point or an ancestor with only
// the case's declaration and harness taken from the head. A run proves a
// failure only with an exit in fail_exit_codes and, when declared, output
// matching fail_output; any other failure is a setup failure. Every run
// leaves a receipt.
func Admit(ctx context.Context, d AdmitDeps, req AdmitRequest) (*AdmitResult, error) {
	if d.State == nil || d.Receipts == nil || d.Git == nil {
		return nil, errors.New("admission: state, receipts and git are required")
	}
	if req.At != "" && !req.Observed {
		return nil, errors.New("--at applies only with --observed")
	}
	g := *d.Git
	if g.Ctx == nil {
		g.Ctx = ctx
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Out == nil {
		d.Out = io.Discard
	}
	if d.LogDir == "" { // the output is needed to match fail_output
		tmp, err := os.MkdirTemp("", "train-case-logs-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmp)
		d.LogDir = tmp
	}
	u := d.State.Units[req.Unit]
	if u == nil {
		return nil, fmt.Errorf("unit '%s' is not registered", req.Unit)
	}
	if u.ForkPoint == "" {
		return nil, fmt.Errorf("unit '%s' has no fork point", u.Name)
	}
	head, _, err := UnitHead(&g, d.State, u)
	if err != nil {
		return nil, err
	}
	content, err := g.Tree(head)
	if err != nil {
		return nil, err
	}
	pol, err := PolicyAt(&g, head)
	if err != nil {
		return nil, err
	}
	c := pol.Acceptance.Case(req.Case)
	if c == nil {
		return nil, fmt.Errorf("no acceptance case %q in %s at %s (commit its declaration to the unit first)", req.Case, policy.Path, short(head))
	}
	harnessHash, harness, err := HarnessHash(&g, head, c.Harness)
	if err != nil {
		return nil, err
	}
	if len(harness) == 0 {
		return nil, fmt.Errorf("case %q: its harness %v matches no file at %s; list the files of its test code under harness", c.ID, c.Harness, short(head))
	}
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = time.Duration(c.Timeout)
	}
	if timeout <= 0 {
		timeout = time.Duration(pol.Checks.Timeout)
	}
	r := &AdmitResult{Case: c.ID, Unit: u.Name, Head: head, Content: content, CaseHash: c.Hash(), HarnessHash: harnessHash}
	a := &admitter{ctx: ctx, d: d, g: &g, c: c, r: r, timeout: timeout, harness: harness}

	sn, err := export(&g, head)
	if err != nil {
		return nil, err
	}
	defer sn.remove()
	fmt.Fprintf(d.Out, "running case %s on %s (tree %s) ...\n", c.ID, short(head), short(content))
	if r.Run, err = a.run(sn.dir, content, head, judge.CaseCheck(c.ID), "head", nil); err != nil {
		return nil, err
	}
	if r.Run.Result != model.PASS {
		return r, nil
	}
	if prev := d.State.Admitted(c.ID, r.CaseHash, r.HarnessHash); prev != nil && prev.OK {
		r.Already = prev
		return r, nil
	}
	adm := &model.CaseAdmitted{CaseHash: r.CaseHash, HarnessHash: r.HarnessHash, Unit: u.Name}
	if req.Observed {
		adm.Method = model.AdmitObserved
		if err := a.observed(u.ForkPoint, req.At, adm); err != nil {
			return nil, err
		}
		if r.Setup != "" {
			return r, nil
		}
	} else {
		if len(c.Faults) == 0 {
			return nil, fmt.Errorf("case %q declares no faults; prove it fails with --observed (a failure on the unit's fork point or an ancestor)", c.ID)
		}
		adm.Method = model.AdmitFault
		if err := a.faults(sn, adm); err != nil {
			return nil, err
		}
		if r.Setup != "" {
			return r, nil
		}
	}
	ev, err := model.New(model.CaseSubject(c.ID), *adm)
	if err != nil {
		return nil, err
	}
	ev.Content = content
	ev.Actor = d.Actor
	r.Admission, r.Event = adm, &ev
	return r, nil
}

type admitter struct {
	ctx     context.Context
	d       AdmitDeps
	g       *gitx.Git
	c       *policy.Case
	r       *AdmitResult
	timeout time.Duration
	harness []string // harness paths at the head
}

// run executes the case in dir and stores a receipt for check bound to
// content.
func (a *admitter) run(dir, content, commit, check, label string, env map[string]string) (*model.Receipt, error) {
	childEnv := a.d.Env
	if childEnv == nil {
		childEnv = os.Environ()
	}
	childEnv = append([]string(nil), childEnv...)
	for k, v := range env {
		childEnv = proc.Setenv(childEnv, k, v)
	}
	started := a.d.Now().UTC()
	logPath := ""
	if a.d.LogDir != "" {
		logPath = filepath.Join(a.d.LogDir, fmt.Sprintf("case-%s-%s-%s.log", ledger.Slug(a.c.ID), ledger.Slug(label), started.Format("20060102T150405.000000000")))
	}
	res, err := proc.Run(a.ctx, proc.Cmd{Shell: a.c.Run, Dir: dir, Env: childEnv, LogPath: logPath, Timeout: a.timeout})
	rc := &model.Receipt{
		Kind: model.ReceiptCase, Check: check, DefHash: a.r.CaseHash, Content: content, Commit: commit,
		Subject: model.UnitSubject(a.r.Unit), Level: "unit", Origin: "local", Actor: a.d.Actor,
		Started: started.Format(time.RFC3339Nano), Log: logPath,
	}
	switch {
	case err != nil:
		rc.Result, rc.ExitCode, rc.Problems = model.UNKNOWN, -1, []string{"could not start: " + err.Error()}
	case res.TimedOut || res.Canceled:
		rc.Result, rc.ExitCode, rc.TimedOut = model.UNKNOWN, res.Code, true
		rc.Problems = []string{fmt.Sprintf("no result within %s", a.timeout)}
	case res.Code == 0:
		rc.Result = model.PASS
	default:
		rc.Result, rc.ExitCode = model.FAIL, res.Code
	}
	if logPath != "" {
		rc.Tail = tail(logPath, 20)
	}
	finished := a.d.Now().UTC()
	rc.Finished, rc.Elapsed = finished.Format(time.RFC3339Nano), finished.Sub(started).Seconds()
	if err := a.d.Receipts.Put(rc); err != nil {
		return nil, err
	}
	fmt.Fprintf(a.d.Out, "  %-24s %s%s\n", label, rc.Result, exitNote(rc))
	return rc, nil
}

func exitNote(rc *model.Receipt) string {
	switch {
	case rc.TimedOut:
		return " (timed out)"
	case len(rc.Problems) > 0:
		return " (" + rc.Problems[0] + ")"
	case rc.Result == model.FAIL:
		return fmt.Sprintf(" (exit %d)", rc.ExitCode)
	}
	return ""
}

// proof reads a run that should fail. failed: the case failed by its own
// definition (an exit in fail_exit_codes, output matching fail_output).
// setup: it failed some other way, so it proves nothing. Both empty: it
// passed.
func (a *admitter) proof(rc *model.Receipt) (failed bool, setup string) {
	switch {
	case rc.Result == model.PASS:
		return false, ""
	case rc.Result != model.FAIL || rc.Dirty:
		return false, "no result" + exitNote(rc)
	case !a.c.Fails(rc.ExitCode, readLog(rc.Log)):
		why := fmt.Sprintf("exit %d is not one of the case's fail_exit_codes %v", rc.ExitCode, a.c.FailExitCodes)
		if slices.Contains(a.c.FailExitCodes, rc.ExitCode) {
			why = fmt.Sprintf("exit %d without output matching the case's fail_output %q", rc.ExitCode, a.c.FailOutput)
		}
		if rc.Log != "" {
			why += " (log: " + rc.Log + ")"
		}
		return false, why
	}
	return true, ""
}

func readLog(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// faults injects every declared fault into the head checkout in turn; the
// admission holds when the case fails under each of them. Fault runs are
// receipted under their own check name, so they never stand in for the
// case's result on the head.
func (a *admitter) faults(sn *snapshot, adm *model.CaseAdmitted) error {
	adm.OK = true
	for _, f := range a.c.Faults {
		fr, err := a.fault(sn, f)
		if err != nil || a.r.Setup != "" {
			return err
		}
		adm.OK = adm.OK && fr.Caught
		adm.Faults = append(adm.Faults, fr)
	}
	return nil
}

func (a *admitter) fault(sn *snapshot, f policy.Fault) (model.FaultResult, error) {
	fr := model.FaultResult{Fault: f.ID}
	label := "fault " + f.ID
	restore, why, err := a.inject(sn.dir, f)
	defer restore()
	if err != nil {
		return fr, err
	}
	if why != "" {
		fr.Reason = why
		fmt.Fprintf(a.d.Out, "  %-24s not injected: %s\n", label, why)
		return fr, nil
	}
	tree, err := sn.tree(a.g)
	if err != nil {
		return fr, err
	}
	rc, err := a.run(sn.dir, tree, a.r.Head, FaultCheck(a.c.ID, f.ID), label, f.Env)
	if err != nil {
		return fr, err
	}
	failed, setup := a.proof(rc)
	switch {
	case setup != "":
		a.r.Setup = "with fault " + f.ID + " injected: " + setup
	case failed:
		fr.Caught = true
	default:
		fr.Reason = "the case passes with the fault injected"
	}
	return fr, nil
}

// FaultCheck is the receipt check name of a case run with a fault injected.
func FaultCheck(caseID, fault string) string { return judge.CaseCheck(caseID) + ":fault:" + fault }

// inject applies a fault's edits in dir. why says why the fault cannot be
// injected (the find text is absent, or it edits the harness); restore
// puts the files back and may be called more than once.
func (a *admitter) inject(dir string, f policy.Fault) (restore func(), why string, err error) {
	saved := map[string][]byte{}
	restore = func() {
		for p, b := range saved {
			_ = os.WriteFile(p, b, 0o644)
		}
	}
	harness := map[string]bool{}
	for _, p := range a.harness {
		harness[p] = true
	}
	for _, e := range f.Edits {
		if harness[e.File] || policy.MatchAny(a.c.Harness, e.File) {
			restore()
			return restore, fmt.Sprintf("it edits the harness file %s; a fault must break the code under test", e.File), nil
		}
		p := filepath.Join(dir, filepath.FromSlash(e.File))
		b, ok := saved[p]
		if !ok {
			if b, err = os.ReadFile(p); err != nil {
				restore()
				if errors.Is(err, os.ErrNotExist) {
					return restore, fmt.Sprintf("%s does not exist at %s", e.File, short(a.r.Head)), nil
				}
				return restore, "", err
			}
			saved[p] = b
		}
		cur, err := os.ReadFile(p)
		if err != nil {
			restore()
			return restore, "", err
		}
		if !strings.Contains(string(cur), e.Find) {
			restore()
			return restore, fmt.Sprintf("the find text of the edit of %s is not in the file at %s", e.File, short(a.r.Head)), nil
		}
		if err := os.WriteFile(p, []byte(strings.ReplaceAll(string(cur), e.Find, e.Replace)), 0o644); err != nil {
			restore()
			return restore, "", err
		}
	}
	return restore, "", nil
}

// observed runs the case on the fork point or an ancestor of it with only
// the case's declaration (.train/policy) and its harness taken from the
// head, nothing else from the unit, and records whether it failed there. A
// receipt already stored for that exact content that proves the failure is
// reused.
func (a *admitter) observed(fork, at string, adm *model.CaseAdmitted) error {
	target := fork
	if at != "" {
		sha, err := a.g.RevParse(at + "^{commit}")
		if err != nil {
			return fmt.Errorf("--at %s does not name a commit", at)
		}
		ok, err := a.g.IsAncestor(sha, fork)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("--at %s is not the unit's fork point %s or an ancestor of it", short(sha), short(fork))
		}
		target = sha
	}
	sn, err := export(a.g, target)
	if err != nil {
		return err
	}
	defer sn.remove()
	if err := a.overlay(sn.dir, target); err != nil {
		return err
	}
	tree, err := sn.tree(a.g)
	if err != nil {
		return err
	}
	label := "on " + short(target)
	rc, err := a.d.Receipts.Latest(tree, judge.CaseCheck(a.c.ID))
	if err != nil {
		return err
	}
	if a.reusable(rc) {
		fmt.Fprintf(a.d.Out, "  %-24s %s%s, receipt %s\n", label, rc.Result, exitNote(rc), rc.ID)
	} else if rc, err = a.run(sn.dir, tree, target, judge.CaseCheck(a.c.ID), label, nil); err != nil {
		return err
	}
	failed, setup := a.proof(rc)
	if setup != "" {
		a.r.Setup = "on " + short(target) + ": " + setup
		return nil
	}
	adm.ObservedReceipt, adm.ObservedContent, adm.ObservedCommit = rc.ID, tree, target
	adm.OK = failed
	return nil
}

// reusable: a stored receipt of the current definition that proves the
// failure (its log still readable when fail_output must match).
func (a *admitter) reusable(rc *model.Receipt) bool {
	if rc == nil || rc.DefHash != a.r.CaseHash {
		return false
	}
	failed, _ := a.proof(rc)
	return failed
}

// overlay lays the head's harness (mode included) and the head's
// .train/policy, which declares the case, over the checkout of target;
// harness files of target that the head no longer has are removed.
func (a *admitter) overlay(dir, target string) error {
	before, err := blobEntries(a.g, target, a.c.Harness)
	if err != nil {
		return err
	}
	after, err := blobEntries(a.g, a.r.Head, append([]string{policy.Path}, a.c.Harness...))
	if err != nil {
		return err
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(p))); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	for p, e := range after {
		blob, err := a.g.Run("cat-file", "blob", e.blob)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		_ = os.Remove(dst)
		switch e.mode {
		case "120000":
			err = os.Symlink(blob, dst)
		case "100755":
			err = os.WriteFile(dst, []byte(blob), 0o755)
		default:
			err = os.WriteFile(dst, []byte(blob), 0o644)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func tail(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
