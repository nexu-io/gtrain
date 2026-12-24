package judge

import (
	"fmt"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// CaseCheck is the check name under which acceptance-case runs are stored
// in the receipt store.
func CaseCheck(id string) string { return "case:" + id }

// Evaluate computes the verdict for in.Gate. It reads only in:
// the projection, the receipt lookup and the caller's facts. Overrides
// recorded on the subject never change the result.
func Evaluate(in Input) Verdict {
	e := &eval{in: in, st: in.State, pol: in.Policy, seen: map[string]bool{}}
	if e.st == nil {
		e.st = state.New()
	}
	if e.pol == nil {
		e.pol = policy.Default()
	}
	switch in.Gate {
	case GateUnit, GateBoard:
		e.unit()
		v := e.verdict()
		if in.Subject.Kind == model.KindUnit {
			v.Phase = unitPhase(e.st.Units[in.Subject.Name], v.Items, e.reviewing)
		}
		return v
	case GateTrain, GateDispatch, GateMerge:
		e.train()
	default:
		e.add(Item{Kind: ItemSubject, Name: string(in.Gate), Result: model.UNKNOWN, Note: "unknown gate"},
			e.cmd("verdict", in.Subject.String()))
	}
	return e.verdict()
}

type eval struct {
	in     Input
	st     *state.State
	pol    *policy.Policy
	items  []Item
	remedy []string
	seen   map[string]bool
	// reviewing: an L1 review of the judged head is running.
	reviewing bool
	// checksPassed: all gating check items passed for the judged content.
	checksPassed bool
	// l1Passed: the unit's L1 item passed for the judged content.
	l1Passed bool
	// l2Passed: the train's L2 item passed for the judged content.
	l2Passed bool
}

// add records an item and, unless it passed, its remedies (deduplicated,
// in order of first appearance).
func (e *eval) add(it Item, remedies ...string) {
	if it.Kind == ItemReview && it.Name == model.ReviewL1 && it.Result != model.PASS {
		for _, f := range e.st.OpenBlockers(e.in.Subject.Name) {
			it.Blockers = append(it.Blockers, f.ID)
		}
	}
	if it.Result == model.PASS {
		e.items = append(e.items, it)
		return
	}
	for _, r := range remedies {
		if r == "" {
			continue
		}
		it.Remedy = append(it.Remedy, r)
		if !e.seen[r] {
			e.seen[r] = true
			e.remedy = append(e.remedy, r)
		}
	}
	e.items = append(e.items, it)
}

func (e *eval) verdict() Verdict {
	rs := make([]model.Result, len(e.items))
	for i, it := range e.items {
		rs[i] = it.Result
	}
	v := Verdict{
		Gate: e.in.Gate, Subject: e.in.Subject, Content: e.in.Content, Result: model.Worst(rs...),
		Items: e.items, JudgeRef: e.in.JudgeRef, JudgeRefAt: e.in.JudgeRefAt,
	}
	if v.Items == nil {
		v.Items = []Item{}
	}
	if v.Result != model.PASS {
		v.Remedy = e.remedy
	}
	return v
}

// cmd is a remedy that runs this program: "<prog> arg …", shell-quoted as
// cli.Ctx.Remedy does.
func (e *eval) cmd(args ...string) string { return command(e.in.Prog, args...) }

// reverdict asks for this verdict again: the remedy for evidence that only
// time brings (a review in flight, an unreachable forge).
func (e *eval) reverdict() string {
	return e.cmd("verdict", e.in.Subject.String(), "--gate", string(e.in.Gate))
}

func command(prog string, args ...string) string {
	parts := make([]string, 0, len(args)+1)
	if prog != "" {
		parts = append(parts, prog)
	}
	for _, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"$`\\|&;<>()*?[]#~!{}") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, " ")
}

func short(h string) string {
	if len(h) > 7 {
		return h[:7]
	}
	return h
}

func shortOf(h string) string {
	if h == "" {
		return "(unknown)"
	}
	return short(h)
}

// bound reports whether evidence recorded with content (tree) and sha
// (commit) is about the content under judgement. Records without a tree
// (imported history) match only when their commit is the head itself.
func (e *eval) bound(content, sha string) bool {
	if content != "" {
		return content == e.in.Content
	}
	return sha != "" && sha == e.in.Facts.Head
}

// where names what evidence was bound to: "tree 9d03e77" or "commit 1a2b3c4".
func where(content, sha string) string {
	if content != "" {
		return "tree " + short(content)
	}
	return "commit " + short(sha)
}

func list(items []string, max int) string {
	if len(items) <= max {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:max], ", "), len(items)-max)
}

func (e *eval) wrongSubject(kind model.SubjectKind) {
	e.add(Item{Kind: ItemSubject, Name: e.in.Subject.String(), Result: model.UNKNOWN,
		Note: fmt.Sprintf("the %s gate judges a %s", e.in.Gate, kind)}, e.cmd("verdict", e.in.Subject.String()))
}

// contentKnown: without a tree no evidence can bind; the check names it.
func (e *eval) contentKnown(check string) bool {
	if e.in.Content != "" {
		return true
	}
	e.add(Item{Kind: ItemSubject, Name: e.in.Subject.Name, Result: model.UNKNOWN, Note: "no content to judge"}, check)
	return false
}

// addRerun adds it with rerun as its remedy when it is UNKNOWN (a FAIL
// needs a fix first, which changes the content anyway).
func (e *eval) addRerun(it Item, rerun ...string) {
	if it.Result == model.UNKNOWN {
		e.add(it, rerun...)
		return
	}
	e.add(it)
}

// ---- unit and board ---------------------------------------------------

func (e *eval) unit() {
	if e.in.Subject.Kind != model.KindUnit {
		e.wrongSubject(model.KindUnit)
		return
	}
	name := e.in.Subject.Name
	u := e.st.Units[name]
	if u == nil {
		e.add(Item{Kind: ItemSubject, Name: name, Result: model.UNKNOWN,
			Note: fmt.Sprintf("unit '%s' is not registered (use `%s` or `%s`)", name, e.cmd("spawn"), e.cmd("adopt"))},
			e.cmd("adopt", name))
		return
	}
	if !e.contentKnown(e.cmd("check", name)) {
		return
	}
	t := e.st.Train(e.in.Train)
	e.checks(e.cmd("check", name), u.CheckSteps, unitCheck(u))
	e.l1(u)
	if e.in.Gate == GateBoard {
		e.deps(u, t)
	}
	e.cases(u)
	e.contract(u, t)
	// The review-heads budget only stops automatic reviews: once it is
	// spent only critical findings block, so an L1 that passes this head
	// settles it. Likewise, the attempts budget stops further automated
	// `gtrain run` retries, not boarding a unit whose current head already
	// passed all gating checks and L1. Without passing evidence the owner
	// still decides.
	e.budgets(u.Exhausted, name, func(kind string) bool {
		switch kind {
		case model.BudgetReviewHeads:
			return e.l1Passed
		case model.BudgetAttempts:
			return e.checksPassed && e.l1Passed
		default:
			return false
		}
	})
	if e.in.Gate == GateBoard && t != nil {
		if id := t.Exhausted[model.BudgetTrainCapacity]; id != "" {
			e.budgets(map[string]string{model.BudgetTrainCapacity: id}, name, nil)
		}
	}
}

// lastCheck is the check record a plan without steps falls back on.
type lastCheck struct {
	ran, ok, dirty bool
	content, sha   string
	log            string
}

func unitCheck(u *state.Unit) lastCheck {
	if u.Check == nil {
		return lastCheck{}
	}
	c := u.Check
	return lastCheck{ran: true, ok: c.OK, dirty: c.Dirty, content: c.Content, sha: c.SHA, log: c.LogPath}
}

func trainCheck(st *state.State, t *state.Train) lastCheck {
	for i := len(st.TrainChecks) - 1; i >= 0; i-- {
		if c := st.TrainChecks[i]; c.Train == t.Branch {
			return lastCheck{ran: true, ok: c.OK, content: c.Content, sha: c.SHA, log: t.LastCheckLog}
		}
	}
	if t.CheckedSHA != "" { // imported: legacy state keeps only the passing tip
		return lastCheck{ran: true, ok: true, content: t.CheckedContent, sha: t.CheckedSHA, log: t.LastCheckLog}
	}
	return lastCheck{}
}

// checks judges every required step by its latest receipt on the content.
// A plan without gating steps falls back on the last check record (an empty plan passes a unit check), so the content is checked even when
// nothing or only advisory steps apply to it.
func (e *eval) checks(rerun string, passes map[string]state.StepPass, last lastCheck) {
	gating := 0
	for _, r := range e.in.Required {
		if !r.Advisory {
			gating++
		}
	}
	allPassed := true
	if gating == 0 {
		none := "the plan has no steps"
		if len(e.in.Required) > 0 {
			none = "the plan has no gating steps"
		}
		it := Item{Kind: ItemCheck, Name: "(plan)"}
		switch {
		case !last.ran:
			it.Result, it.Note = model.UNKNOWN, none+" and no check ran"
		case !e.bound(last.content, last.sha):
			it.Result, it.Note = model.UNKNOWN, fmt.Sprintf("%s; the last check is bound to %s, content changed", none, where(last.content, last.sha))
		case last.dirty:
			it.Result, it.Note = model.UNKNOWN, none+"; the last check ran on a dirty worktree"
		case !last.ok:
			it.Result, it.Note, it.Log = model.FAIL, none+"; the last check failed", last.log
		default:
			it.Result, it.Note = model.PASS, none+"; the last check passed"
		}
		if it.Result != model.PASS {
			allPassed = false
		}
		e.addRerun(it, rerun)
	}
	for _, r := range e.in.Required {
		var prev *state.StepPass
		if p, ok := passes[r.Name]; ok {
			prev = &p
		}
		it := e.receipt(ItemCheck, r.Name, r.Name, r.DefHash, prev)
		if r.Advisory {
			// Advisory says the unit has no recorded pass of this repro; a
			// passing receipt only means that record is still to come.
			lead := "not gating, this repro has never passed on the unit"
			if it.Result == model.PASS {
				lead = "not gating until a check of the unit records this pass"
			}
			it.Note = strings.TrimSuffix(lead+": "+it.Note, ": ")
			it.Result = model.PASS
			e.add(it)
			continue
		}
		if it.Result != model.PASS {
			allPassed = false
		}
		e.addRerun(it, rerun)
	}
	e.checksPassed = allPassed
}

// receipt judges the latest receipt of check on the content.
func (e *eval) receipt(kind, name, check, defHash string, prev *state.StepPass) Item {
	it := Item{Kind: kind, Name: name, Result: model.UNKNOWN}
	var rc *model.Receipt
	var err error
	if e.in.Receipts != nil {
		rc, err = e.in.Receipts.Latest(e.in.Content, check)
	}
	switch {
	case err != nil:
		it.Note = "cannot read the receipt: " + err.Error()
	case rc == nil && prev != nil && (prev.Content != "" || prev.SHA != "") && !e.bound(prev.Content, prev.SHA):
		it.Note = fmt.Sprintf("last pass bound to %s, content changed", where(prev.Content, prev.SHA))
	case rc == nil:
		it.Note = "no receipt for this content"
	case defHash != "" && rc.DefHash != defHash:
		it.Note, it.Receipt = "the receipt is from another definition of the step (policy or plan changed)", rc.ID
	default:
		it.Result, it.Note = receiptResult(rc)
		it.Receipt = rc.ID
		if it.Result != model.PASS {
			it.Log = rc.Log
		}
	}
	return it
}

// receiptResult reads one receipt: an untrustworthy observation (timeout,
// dirty tree, recorded problems) is UNKNOWN, not FAIL.
func receiptResult(rc *model.Receipt) (model.Result, string) {
	switch {
	case rc.TimedOut:
		return model.UNKNOWN, "timed out"
	case rc.Dirty:
		return model.UNKNOWN, "ran on a dirty worktree"
	case len(rc.Problems) > 0:
		return model.UNKNOWN, strings.Join(rc.Problems, "; ")
	case rc.Result == model.FAIL:
		return model.FAIL, fmt.Sprintf("failed (exit %d)", rc.ExitCode)
	case rc.Result == model.PASS && rc.ReusedFrom != "":
		return model.PASS, "reused receipt, inputs unchanged"
	case rc.Result == model.PASS:
		return model.PASS, ""
	}
	return model.UNKNOWN, "the run could not be observed"
}

// l1 judges the unit's current L1 review. A block counts only while one of
// its blocker findings is open: suggestions and
// follow-ups never block, and a resolved or reclassified blocker no longer
// does. A block recorded without findings (--record, imported) stands.
func (e *eval) l1(u *state.Unit) {
	it := Item{Kind: ItemReview, Name: model.ReviewL1}
	rerun := e.cmd("review", u.Name)
	rev := u.Review
	if rev == nil || !e.bound(rev.Content, rev.SHA) {
		if run := u.ReviewRunning; run != nil && e.in.Facts.Head != "" && run.SHA == e.in.Facts.Head {
			it.Result, it.Note, it.Log = model.UNKNOWN, fmt.Sprintf("L1 review of %s is still running; ask again when it finishes", short(run.SHA)), run.Log
			e.reviewing = true
			e.add(it, e.reverdict())
			return
		}
		it.Result = model.UNKNOWN
		if rev == nil {
			it.Note = "no L1 review"
		} else {
			it.Note = fmt.Sprintf("last verdict bound to %s, content changed", where(rev.Content, rev.SHA))
		}
		e.add(it, rerun)
		return
	}
	switch rev.Verdict {
	case model.VerdictPass:
		it.Result, it.Note = model.PASS, "pass ("+rev.Reviewer+")"
		e.l1Passed = true
		e.add(it)
	case model.VerdictBlock:
		open, total := e.openBlockers(rev.Event)
		switch {
		case total > 0 && len(open) == 0:
			it.Result, it.Note = model.PASS, "blocked, but no blocker is open (resolved or reclassified)"
			e.l1Passed = true
		case len(open) > 0:
			f := open[0]
			it.Result, it.Note, it.Log = model.FAIL, fmt.Sprintf("%d open blocker(s): %s (%s)", len(open), f.Title, f.Where), rev.ReportPath
		default:
			it.Result, it.Note, it.Log = model.FAIL, "blocked ("+rev.Reviewer+")", rev.ReportPath
		}
		e.add(it)
	default:
		it.Result, it.Note, it.Log = model.UNKNOWN, fmt.Sprintf("review %s: no decision", orDash(rev.Verdict)), rev.ReportPath
		e.add(it, rerun)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// openBlockers returns the open blocker findings of a review (ordered by
// file, line, id) and how many findings the review raised.
func (e *eval) openBlockers(review string) ([]*state.Finding, int) {
	if review == "" {
		return nil, 0
	}
	var open []*state.Finding
	total := 0
	for _, f := range e.st.Findings {
		if f.Review != review {
			continue
		}
		total++
		if f.Class == model.FindingBlocker && f.Status != "resolved" {
			open = append(open, f)
		}
	}
	sort.Slice(open, func(i, j int) bool {
		a, b := open[i], open[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.ID < b.ID
	})
	return open, total
}

// stack returns the train and the unlanded trains it is stacked on,
// nearest first.
func (e *eval) stack(t *state.Train) []*state.Train {
	chain, seen := []*state.Train{t}, map[string]bool{t.Branch: true}
	for cur := t; cur.ParentTrain != ""; {
		p := e.st.Train(cur.ParentTrain)
		if p == nil || p.Status == state.TrainLanded || seen[p.Branch] {
			break
		}
		chain = append(chain, p)
		seen[p.Branch] = true
		cur = p
	}
	return chain
}

// deps requires every unit this one was built on to be aboard the target
// train (or an unlanded train under it) or landed.
func (e *eval) deps(u *state.Unit, t *state.Train) {
	if len(u.DependsOn) == 0 {
		return
	}
	aboard := map[string]string{}
	if t != nil {
		for _, tr := range e.stack(t) {
			for _, entry := range tr.Units {
				if _, ok := aboard[entry.Name]; !ok {
					aboard[entry.Name] = tr.Branch
				}
			}
		}
	}
	for _, d := range u.DependsOn {
		it := Item{Kind: ItemDeps, Name: d}
		dep := e.st.Units[d]
		switch {
		case aboard[d] != "":
			it.Result, it.Note = model.PASS, "aboard"
			if aboard[d] != t.Branch {
				it.Note = "aboard " + aboard[d]
			}
			e.add(it)
		case dep != nil && dep.Status == state.UnitLanded:
			it.Result, it.Note = model.PASS, "landed"
			e.add(it)
		case t == nil:
			it.Result, it.Note = model.UNKNOWN, "no target train to board onto"
			e.add(it, e.cmd("board", d))
		default:
			it.Result = model.UNKNOWN
			it.Note = fmt.Sprintf("not aboard %s; board it first, or rebase the unit off it", t.Branch)
			e.add(it, e.cmd("board", d, "--train", t.Short()))
		}
	}
}

// cases requires every acceptance case the policy asks for to be admitted
// for its current definition and harness, and to pass on the content.
func (e *eval) cases(u *state.Unit) {
	f := e.in.Facts
	if len(f.Uncovered) > 0 {
		e.add(Item{Kind: ItemCase, Name: "(none)", Result: model.UNKNOWN,
			Note: fmt.Sprintf("no acceptance case covers %s; declare one under acceptance.cases in %s, check it, then admit it",
				list(f.Uncovered, 3), policy.Path)}, e.cmd("policy", "check"))
	}
	for _, c := range f.Cases {
		args := []string{"admit", c.ID, "--unit", u.Name}
		if len(c.Faults) == 0 {
			args = append(args, "--observed")
		}
		it := Item{Kind: ItemCase, Name: c.ID, Result: model.UNKNOWN}
		adm := e.st.Admitted(c.ID, c.CaseHash, c.HarnessHash)
		switch {
		case adm == nil && len(e.st.Cases[c.ID]) > 0:
			it.Note = "admitted for another definition or harness; prove again that it can fail"
		case adm == nil:
			it.Note = "not admitted: nothing proves the case can fail"
		case !adm.OK:
			it.Note = "admission failed: " + admissionFailure(adm)
		default:
			it = e.receipt(ItemCase, c.ID, CaseCheck(c.ID), c.CaseHash, nil)
			switch it.Result {
			case model.PASS:
				it.Note = "admitted (" + adm.Method + "), passes"
			case model.FAIL:
				it.Note = "admitted (" + adm.Method + "), " + it.Note + " on this content"
			}
		}
		e.addRerun(it, e.cmd(args...))
	}
}

func admissionFailure(a *state.CaseAdmission) string {
	if a.Method == model.AdmitObserved {
		return fmt.Sprintf("no failure observed on %s", shortOf(a.ObservedCommit))
	}
	var missed []string
	for _, f := range a.Faults {
		if !f.Caught {
			s := "fault " + f.Fault + " not caught"
			if f.Reason != "" {
				s += " (" + f.Reason + ")"
			}
			missed = append(missed, s)
		}
	}
	if len(missed) == 0 {
		return a.Method
	}
	return strings.Join(missed, "; ")
}

// contract requires an open unit to have forked above the train's sealed
// contract: one sealed after the fork leaves the unit on an old floor. A
// boarded unit was cherry-picked onto the train already.
func (e *eval) contract(u *state.Unit, t *state.Train) {
	if t == nil || u.Status != state.UnitOpen {
		return
	}
	c := e.st.Contracts[t.Branch]
	if c == nil || c.SHA == "" {
		return
	}
	it := Item{Kind: ItemContract, Name: t.Short(), Result: model.UNKNOWN}
	in := e.in.Facts.ContractInFork
	switch {
	case in == nil:
		it.Note = fmt.Sprintf("cannot tell whether the unit forked above contract %s", short(c.SHA))
		e.add(it, e.reverdict())
	case *in:
		it.Result, it.Note = model.PASS, "forked above contract "+short(c.SHA)
		e.add(it)
	default:
		floor := t.ContractSHA
		if floor == "" {
			floor = c.SHA
		}
		it.Note = fmt.Sprintf("contract sealed at %s after the unit forked at %s; rebase the unit onto %s", short(c.SHA), shortOf(u.ForkPoint), short(floor))
		if wt := e.in.Facts.Worktree; wt != "" {
			e.add(it, e.cmd("rebase", u.Name, "--onto", floor))
		} else {
			rebase := command("git", "rebase", "--onto", floor, u.ForkPoint, u.Branch)
			e.add(it, e.cmd("note", u.Name, fmt.Sprintf("rebase onto the sealed contract of %s: %s, then %s",
				t.Branch, rebase, e.cmd("adopt", u.Name, "--base", floor, "--train", t.Short()))))
		}
	}
}

// budgets turns exhausted budgets into UNKNOWN items whose remedy reaches
// the owner through a note on noteUnit. skip filters out kinds.
func (e *eval) budgets(exhausted map[string]string, noteUnit string, skip func(string) bool) {
	kinds := make([]string, 0, len(exhausted))
	for k := range exhausted {
		if skip == nil || !skip(k) {
			kinds = append(kinds, k)
		}
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		b := e.st.Budgets[exhausted[kind]]
		owner, usage := "a person", ""
		if b != nil {
			if b.Owner != "" {
				owner = b.Owner
			}
			usage = fmt.Sprintf(" (%d/%d)", b.Used, b.Limit)
		}
		note := fmt.Sprintf("%s budget exhausted%s; %s decides", kind, usage, owner)
		if b != nil && b.Note != "" {
			note += ": " + b.Note
		}
		ask := fmt.Sprintf("the %s budget of %s is exhausted%s", kind, e.in.Subject, usage)
		var remedy string
		if noteUnit != "" {
			remedy = e.cmd("note", noteUnit, fmt.Sprintf("%s: %s; decide whether it passes the %s gate (--override --reason)",
				owner, ask, e.in.Gate))
		} else {
			remedy = e.overrideCmd(fmt.Sprintf("%s; owner: %s", ask, owner))
		}
		e.add(Item{Kind: ItemBudget, Name: kind, Result: model.UNKNOWN, Note: note}, remedy)
	}
}

// overrideCmd is the command the owner runs, under their own identity, to
// proceed past a train gate anyway (it records override.recorded; the
// verdict stays as it is). The reason states facts only.
func (e *eval) overrideCmd(reason string) string {
	short := strings.TrimPrefix(e.in.Subject.Name, "train/")
	if e.in.Gate == GateMerge {
		return e.cmd("pr", "--merge", "--train", short, "--override", "--reason", reason)
	}
	return e.cmd("dispatch", "--train", short, "--override", "--reason", reason)
}

// ---- train, dispatch and merge -----------------------------------------

func (e *eval) train() {
	if e.in.Subject.Kind != model.KindTrain {
		e.wrongSubject(model.KindTrain)
		return
	}
	t := e.st.Train(e.in.Subject.Name)
	if t == nil {
		e.add(Item{Kind: ItemSubject, Name: e.in.Subject.Name, Result: model.UNKNOWN,
			Note: fmt.Sprintf("train '%s' not found in state", e.in.Subject.Name)}, e.cmd("status"))
		return
	}
	if !e.contentKnown(e.cmd("check", "--train", t.Short())) {
		return
	}
	switch e.in.Gate {
	case GateMerge:
		e.pr(t)
		if t.PR.Number != 0 {
			e.ci(t)
		}
		e.human(t)
	default:
		e.checks(e.cmd("check", "--train", t.Short()), t.CheckSteps, trainCheck(e.st, t))
		e.coupling(t)
		if e.in.Gate == GateDispatch {
			e.openPRs(t)
		}
	}
	noteUnit := ""
	if len(t.Units) > 0 {
		noteUnit = t.Units[0].Name
	}
	// A full train is what dispatch is for: capacity only stops boarding.
	// The coupling-heads budget is L1's review-heads for a train: once it is
	// spent only critical findings block, so an L2 that passes this content
	// settles it, and merge follows a dispatch that already answered it.
	e.budgets(t.Exhausted, noteUnit, func(k string) bool {
		return k == model.BudgetTrainCapacity || (k == model.BudgetCouplingHeads && (e.l2Passed || e.in.Gate == GateMerge))
	})
}

// coupling: the L2 evidence on the content, for any train with units or an
// upstream sync layer (the coupling command records an automatic pass for a
// single-unit train). As for L1, open blockers decide, not the
// reviewer's verdict: a BLOCK whose findings are suggestions or follow-ups
// passes, one that raised no finding stands. A train with neither has
// nothing to dispatch; a sync-only train dispatches once an L2 review of its
// sync layer, which had no L1 review, passes.
func (e *eval) coupling(t *state.Train) {
	it := Item{Kind: ItemReview, Name: model.ReviewL2}
	if !t.Reviewable() {
		it.Result, it.Note = model.PASS, "no boarded units"
		if e.in.Gate == GateDispatch {
			it.Result, it.Note = model.FAIL, t.Branch+" has no boarded units to dispatch"
		}
		e.add(it)
		return
	}
	rerun := e.cmd("coupling", "--train", t.Short())
	c := t.Coupling
	switch {
	case c.Verdict == "":
		it.Result, it.Note = model.UNKNOWN, "no L2 coupling review"
	case !c.BoundTo(e.in.Content, e.in.Facts.Head):
		it.Result, it.Note = model.UNKNOWN, fmt.Sprintf("last verdict bound to %s, content changed", where(c.Content, c.SHA))
	case c.Verdict != model.VerdictPass && c.Verdict != model.VerdictBlock:
		it.Result, it.Note, it.Log = model.UNKNOWN, fmt.Sprintf("review %s: no decision", c.Verdict), c.ReportPath
	default:
		open := e.st.OpenTrainBlockers(t.Branch)
		for _, f := range open {
			it.Blockers = append(it.Blockers, f.ID)
		}
		switch it.Result = e.st.L2Status(t); {
		case len(open) > 0:
			it.Note, it.Log = fmt.Sprintf("%d open blocker(s): %s (%s)", len(open), open[0].Title, open[0].Where), c.ReportPath
		case it.Result == model.FAIL:
			it.Note, it.Log = "blocked: "+c.Summary, c.ReportPath
		case c.Verdict == model.VerdictBlock:
			it.Note = "blocked, but no blocker is open (suggestions or follow-ups only)"
		default:
			it.Note = "pass"
		}
		e.l2Passed = it.Result == model.PASS
	}
	e.addRerun(it, rerun)
}

// openPRs: the open train PRs, the train's own included, must stay
// within forge.max_open_prs. Facts count
// the others; the train's PR, existing or about to be opened, is one more.
// Apply the bound on every dispatch.
func (e *eval) openPRs(t *state.Train) {
	it := Item{Kind: ItemPRs, Name: "open"}
	f := e.in.Facts
	max := e.pol.Forge.MaxOpenPRs
	switch {
	case f.OpenPRs < 0:
		reason := f.ForgeError
		if reason == "" {
			reason = "the forge was not asked"
		}
		it.Result, it.Note = model.UNKNOWN, "open train PRs unknown: "+reason
		e.add(it, e.reverdict())
		return
	case e.pol.Forge.PerPRSquash && f.OpenPRs <= max:
		it.Result, it.Note = model.PASS, fmt.Sprintf("%d open train PR(s), no new PR", f.OpenPRs)
	case f.OpenPRs+1 > max:
		it.Result = model.FAIL
		it.Note = fmt.Sprintf("WIP PR limit reached (%d open train PRs: %s; max allowed is %d). Land or close existing PRs first",
			f.OpenPRs, list(f.OpenPRList, 5), max)
		if t.PR.Number != 0 {
			it.Note = fmt.Sprintf("WIP PR limit exceeded (PR #%d and %d other open train PRs: %s; max allowed is %d). Land or close other PRs first",
				t.PR.Number, f.OpenPRs, list(f.OpenPRList, 5), max)
		}
	case t.PR.Number != 0:
		it.Result, it.Note = model.PASS, fmt.Sprintf("PR #%d and %d other open train PR(s), max %d", t.PR.Number, f.OpenPRs, max)
	default:
		it.Result, it.Note = model.PASS, fmt.Sprintf("%d open train PR(s), max %d", f.OpenPRs, max)
	}
	e.add(it)
}

// pr: the remote PR head must be the train tip.
func (e *eval) pr(t *state.Train) {
	it := Item{Kind: ItemPR, Name: "head", Result: model.UNKNOWN}
	short := t.Short()
	if t.PR.Number == 0 {
		it.Note = "no PR yet"
		e.add(it, e.cmd("dispatch", "--train", short))
		return
	}
	f := e.in.Facts
	head := f.PRHead
	if head == "" && t.CI != nil && t.CI.Number == t.PR.Number {
		head = t.CI.HeadSHA
	}
	switch {
	case head == "":
		reason := f.ForgeError
		if reason == "" {
			reason = "never observed"
		}
		it.Note = fmt.Sprintf("head of PR #%d unknown: %s", t.PR.Number, reason)
		e.add(it, e.cmd("ci", "--train", short))
	case head != f.Head:
		it.Note = fmt.Sprintf("remote PR head %s != local train %s", shortOf(head), shortOf(f.Head))
		e.add(it, e.cmd("dispatch", "--train", short))
	default:
		it.Result, it.Note = model.PASS, fmt.Sprintf("PR #%d head is the train tip", t.PR.Number)
		e.add(it)
	}
}

// ci judges the remote CI of the train tip. The latest observation names
// the PR and the head it saw; the result is the CI receipt `ci` wrote with
// that observation (one source: the receipt, bound to the content, with the
// conclusion it recorded). Another train or commit with the same tree has
// receipts of its own, so the receipt is the one the observation names, not
// the latest for the tree. Pending or unreported checks are UNKNOWN.
func (e *eval) ci(t *state.Train) {
	it := Item{Kind: ItemCI, Name: "remote", Result: model.UNKNOWN}
	short := t.Short()
	rerun := e.cmd("ci", "--train", short)
	o := t.CI
	switch {
	case o == nil:
		it.Note = "no CI observation"
		e.add(it, rerun)
		return
	case o.Number != t.PR.Number:
		it.Note = fmt.Sprintf("CI observed on PR #%d; the train's PR is #%d", o.Number, t.PR.Number)
		e.add(it, rerun)
		return
	case o.HeadSHA != e.in.Facts.Head:
		it.Note = fmt.Sprintf("CI observed on %s; the train tip is %s", shortOf(o.HeadSHA), shortOf(e.in.Facts.Head))
		e.add(it, rerun)
		return
	}
	var rc *model.Receipt
	var err error
	if e.in.Receipts != nil && o.Receipt != "" {
		rc, err = e.in.Receipts.Get(e.in.Content, model.CIReceiptCheck, o.Receipt)
	}
	switch {
	case err != nil:
		it.Note = "cannot read the CI receipt: " + err.Error()
		e.add(it, rerun)
		return
	case rc == nil || rc.Kind != model.ReceiptCI:
		it.Note = fmt.Sprintf("no CI receipt for tree %s", shortOf(e.in.Content))
		e.add(it, rerun)
		return
	case rc.Subject != model.TrainSubject(t.Branch) || rc.Commit != o.HeadSHA:
		it.Note = fmt.Sprintf("CI receipt %s records %s @ %s, not PR #%d of %s @ %s",
			rc.ID, rc.Subject, shortOf(rc.Commit), o.Number, t.Branch, shortOf(o.HeadSHA))
		e.add(it, rerun)
		return
	}
	it.Receipt = rc.ID
	note := strings.Join(rc.Problems, "; ")
	switch rc.Result {
	case model.PASS:
		passed := 0
		for _, c := range o.Checks {
			if c.Bucket == "pass" {
				passed++
			}
		}
		it.Result, it.Note = model.PASS, fmt.Sprintf("%d CI check(s) passed", passed)
		e.add(it)
	case model.FAIL:
		it.Result, it.Note, it.Log = model.FAIL, note, rc.Log
		for _, c := range o.Checks {
			if c.Bucket == "fail" && c.URL != "" {
				it.Log = c.URL
				break
			}
		}
		if o.Mergeable == "false" || o.Mergeable == "CONFLICTING" {
			// The one FAIL a train command fixes: replay onto the base.
			e.add(it, e.cmd("restack", short), e.cmd("dispatch", "--train", short))
			return
		}
		e.add(it)
	default:
		if note == "" {
			note = "CI result unknown"
		}
		it.Note = note
		e.add(it, rerun)
	}
}

// human: a train touching sensitive paths needs a person's confirmation of
// its tip before it merges.
func (e *eval) human(t *state.Train) {
	touched := e.pol.Sensitive.Touched(e.in.Facts.Files)
	if !e.pol.Sensitive.RequireHuman || len(touched) == 0 {
		return
	}
	it := Item{Kind: ItemHuman, Name: string(GateMerge)}
	for i := len(t.HumanConfirmed) - 1; i >= 0; i-- {
		h := t.HumanConfirmed[i]
		if h.Head != e.in.Facts.Head || (h.Gate != "" && h.Gate != string(GateMerge)) {
			continue
		}
		who := h.Login
		if who == "" {
			who = h.Actor
		}
		it.Result, it.Note = model.PASS, fmt.Sprintf("confirmed by %s (%s)", who, h.Source)
		e.add(it)
		return
	}
	short := t.Short()
	it.Result = model.UNKNOWN
	it.Note = fmt.Sprintf("sensitive paths (%s) need a person: a non-bot approval of PR #%d, recorded by `%s`, or `%s` from a terminal without an agent identity",
		list(touched, 3), t.PR.Number, e.cmd("ci", "--train", short), e.cmd("pr", "--merge", "--train", short))
	e.add(it, e.cmd("ci", "--train", short))
}
