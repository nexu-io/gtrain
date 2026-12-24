package rules

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Review convergence for incremental reviews.
//
//
// Rule-set version 1:
//  1. A finding blocks only when it is P0/P1 and carries file:line, a
//     trigger, a repro and a category from review.blocker_tags.
//  2. Every other finding is a suggestion: recorded, never blocking.
//  3. At most review.l1.max_heads (3) distinct heads are reviewed. When the
//     review of the last budgeted head ends with open blockers, those that
//     are not data-loss/permission/crash on a real path become follow-ups
//     and budget.exhausted goes to the owner, once. From then on only
//     real-path data-loss/permission/crash findings block.
//  4. A later round accounts for each open blocker (PRIOR lines): fixed and
//     refuted close it, open keeps it; a passing round closes the ones it
//     leaves unmarked, a blocking round keeps them.
//  5. A blocker closed as fixed (or by a pass) that came with a repro turns
//     the repro into a regression check (FindingResolved.Regression).
//  6. The review's note: a decided review supersedes the earlier review
//     notes and, while blockers stay open, posts the digest.
// Incomplete and timed-out reviews cost no head and derive nothing.
//
// The same rules govern the L2 coupling review of a train, for the reviews
// recorded under them (ReviewFinished.Converges; an earlier L2 review keeps
// its verdict and derives nothing): its findings belong to the train,
// review.l2.max_heads bounds the distinct train contents reviewed, and the
// budget (coupling-heads) goes to whoever sealed the train, else to whoever
// asked for the review. L2 differs from L1 in four places:
//   - a blocker also needs real-path=yes and introduced=new, as the L2
//     prompt asks (a defect of one unit alone is L1's), and a review that
//     ends in PASS raises none;
//   - a finding at the place of an open blocker repeats it only when it has
//     the same category, so a crash is not lost behind a purpose finding;
//   - the head position is the number of distinct contents reviewed, so a
//     train that returns to an earlier content does not get its budget back;
//   - rules 5 and 6 are L1's: an L2 repro becomes no check, and the
//     coupling command and patrol report the blockers themselves.

// RuleReviewConvergence is the rule id (derived ids <cause>/review-convergence/<n>).
const RuleReviewConvergence = "review-convergence"

func init() {
	Register(Rule{ID: RuleReviewConvergence, Since: 1, Derive: deriveReviewConvergence})
}

// critical categories still block after the head budget is spent.
var critical = map[string]bool{model.CategoryDataLoss: true, model.CategoryPermission: true, model.CategoryCrash: true}

// whereRe is a source location: path:line, optionally :col or -end.
var whereRe = regexp.MustCompile(`^([^\s:]+):(\d+)(?:[-:]\d+)?$`)

// ParseWhere splits "file:line"; ok is false when where has another form.
func ParseWhere(where string) (file string, line int, ok bool) {
	m := whereRe.FindStringSubmatch(normWhere(where))
	if m == nil {
		return "", 0, false
	}
	fmt.Sscan(m[2], &line)
	return m[1], line, line > 0
}

func normWhere(w string) string { return strings.Trim(w, "`* \t") }

// HasBlockerEvidence reports whether f carries everything a blocker needs.
// Issues explicitly marked introduced=pre_existing never block.
func HasBlockerEvidence(f model.FindingItem, tags []string) bool {
	if f.P != "P0" && f.P != "P1" {
		return false
	}
	if strings.EqualFold(f.Introduced, "pre_existing") {
		return false
	}
	if _, _, ok := ParseWhere(f.Where); !ok {
		return false
	}
	if strings.TrimSpace(f.Trigger) == "" || strings.TrimSpace(f.Repro) == "" {
		return false
	}
	for _, t := range tags {
		if f.Category == t {
			return true
		}
	}
	return false
}

// Critical reports whether a finding still blocks after the head budget.
func Critical(category string, realPath bool) bool { return critical[category] && realPath }

// Classify returns the class of a new finding. limited: the unit's head
// budget is spent, so only critical blockers keep blocking.
func Classify(f model.FindingItem, tags []string, limited bool) string {
	switch {
	case !HasBlockerEvidence(f, tags):
		return model.FindingSuggestion
	case limited && !Critical(f.Category, f.RealPath):
		return model.FindingFollowup
	}
	return model.FindingBlocker
}

// ConvergeInput is one decided L1 review and the unit's review state.
type ConvergeInput struct {
	Verdict   string
	Items     []model.FindingItem
	Prior     []model.PriorMark
	Open      []state.Finding // open blockers before this review, in raise order
	Head      int             // 1-based position of the reviewed content among the unit's reviewed heads
	MaxHeads  int
	Tags      []string
	Escalated bool // the review-heads budget was already exhausted
	L2        bool // an L2 coupling review: see the differences above
}

// Converged is what the rule derives from one review.
type Converged struct {
	Raised       []model.FindingRaised // Review and Round are the caller's
	Resolved     []model.FindingResolved
	Reclassified []model.FindingReclassified
	Exhausted    bool        // emit budget.exhausted (once per unit)
	FollowUps    int         // blockers this review turned into follow-ups
	Open         []OpenBlock // blockers open after the review
	Result       model.Result
}

// OpenBlock is a blocker still open after a review (ID empty for one
// raised by this review).
type OpenBlock struct {
	ID, P, Where, Title string
}

// Converge applies rule-set version 1 to one review. It is pure.
func Converge(in ConvergeInput) Converged {
	var out Converged
	if in.Verdict != model.VerdictPass && in.Verdict != model.VerdictBlock {
		out.Result = model.UNKNOWN
		return out
	}
	maxHeads := in.MaxHeads
	if maxHeads <= 0 {
		maxHeads = 3
	}
	limited := in.Escalated || in.Head > maxHeads
	atLimit := !in.Escalated && in.Head >= maxHeads

	marks := map[string]string{}
	for _, m := range in.Prior {
		marks[m.Finding] = m.Status
	}
	type openItem struct {
		prior *state.Finding
		raise int // index into out.Raised when new
	}
	var open []openItem
	// place names where an open blocker sits, for telling a repeat.
	place := func(where, category string) string {
		if in.L2 {
			return normWhere(where) + "\x1f" + category
		}
		return normWhere(where)
	}
	kept := map[string]bool{}
	for i := range in.Open {
		f := &in.Open[i]
		res := ""
		switch marks[f.ID] {
		case model.PriorFixed:
			res = model.ResolutionFixed
		case model.PriorRefuted:
			res = model.ResolutionRefuted
		case model.PriorOpen:
		default:
			if in.Verdict == model.VerdictPass {
				res = model.ResolutionPassed
			}
		}
		if res == "" {
			open = append(open, openItem{prior: f})
			kept[place(f.Where, f.Category)] = true
			continue
		}
		r := model.FindingResolved{Finding: f.ID, Resolution: res}
		if res != model.ResolutionRefuted {
			r.Regression = f.Repro
		}
		out.Resolved = append(out.Resolved, r)
	}

	for _, it := range in.Items {
		class := Classify(it, in.Tags, limited)
		if in.L2 && class != model.FindingSuggestion &&
			(in.Verdict == model.VerdictPass || !it.RealPath || !strings.EqualFold(it.Introduced, "new")) {
			class = model.FindingSuggestion
		}
		if in.L2 && class == model.FindingFollowup && !in.Escalated {
			// Past the budget with nothing open at its last content: this
			// is the first finding the budget keeps from blocking, and
			// the owner hears of it once.
			out.Exhausted = true
			out.FollowUps++
		}
		if class == model.FindingBlocker && kept[place(it.Where, it.Category)] {
			continue // the reviewer repeats a blocker that is still open
		}
		file, line, _ := ParseWhere(it.Where)
		out.Raised = append(out.Raised, model.FindingRaised{
			P: it.P, File: file, Line: line, Where: it.Where, Title: it.Title, Trigger: it.Trigger,
			Repro: it.Repro, Category: it.Category, RealPath: it.RealPath, Class: class,
		})
		if class == model.FindingBlocker {
			open = append(open, openItem{raise: len(out.Raised) - 1})
		}
	}

	if atLimit && len(open) > 0 {
		out.Exhausted = true
		var still []openItem
		for _, o := range open {
			cat, real := "", false
			if o.prior != nil {
				cat, real = o.prior.Category, o.prior.RealPath
			} else {
				cat, real = out.Raised[o.raise].Category, out.Raised[o.raise].RealPath
			}
			if Critical(cat, real) {
				still = append(still, o)
				continue
			}
			out.FollowUps++
			if o.prior != nil {
				out.Reclassified = append(out.Reclassified, model.FindingReclassified{Finding: o.prior.ID, Class: model.FindingFollowup,
					Reason: fmt.Sprintf("review-head budget spent (%d/%d): only real-path data-loss, permission and crash findings block", in.Head, maxHeads)})
			} else {
				out.Raised[o.raise].Class = model.FindingFollowup
			}
		}
		open = still
	}

	for _, o := range open {
		if o.prior != nil {
			out.Open = append(out.Open, OpenBlock{ID: o.prior.ID, P: o.prior.P, Where: o.prior.Where, Title: o.prior.Title})
		} else {
			r := out.Raised[o.raise]
			out.Open = append(out.Open, OpenBlock{P: r.P, Where: r.Where, Title: r.Title})
		}
	}
	out.Result = model.PASS
	if len(out.Open) > 0 {
		out.Result = model.FAIL
	}
	return out
}

// ReviewHead is the 1-based position content takes among the unit's
// distinct reviewed heads (a new content takes the next one).
func ReviewHead(u *state.Unit, content string) int {
	for i, h := range u.ReviewHeads {
		if h == content {
			return i + 1
		}
	}
	return len(u.ReviewHeads) + 1
}

// HeadBudgetSpent reports whether reviewing content would go past the
// unit's head budget: no automatic L1 is started then, and only critical findings can block.
func HeadBudgetSpent(u *state.Unit, content string, pol *policy.Policy) bool {
	return u.Exhausted[model.BudgetReviewHeads] != "" || ReviewHead(u, content) > pol.Review.L1.MaxHeads
}

// UnitOwner is who decides once the head budget is spent: the session that
// spawned or adopted the unit, when the contacts still say so.
func UnitOwner(u *state.Unit) string {
	owner, at := "", ""
	labels := make([]string, 0, len(u.Contacts))
	for l := range u.Contacts {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	for _, l := range labels {
		c := u.Contacts[l]
		if (c.LastCmd == "spawn" || c.LastCmd == "adopt") && c.At > at {
			owner, at = l, c.At
		}
	}
	return owner
}

func short10(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	if sha == "" {
		return "-"
	}
	return sha
}

// CouplingHead is how many distinct contents of the train an L2 review of
// content makes reviewed: a new content is one more, an earlier one adds
// nothing. Unlike a unit's review head it never goes back, so returning to
// an earlier content does not return the budget.
func CouplingHead(t *state.Train, content string) int {
	n := len(t.CouplingHeads)
	for _, h := range t.CouplingHeads {
		if h == content {
			return n
		}
	}
	return n + 1
}

// CouplingBudgetSpent reports whether an L2 review of content goes past the
// train's head budget, so only critical findings can block.
func CouplingBudgetSpent(t *state.Train, content string, pol *policy.Policy) bool {
	return t.Exhausted[model.BudgetCouplingHeads] != "" || CouplingHead(t, content) > pol.Review.L2.MaxHeads
}

func deriveReviewConvergence(ev model.Event, st *state.State, pol *policy.Policy) []model.Event {
	if ev.Type != model.TypeReviewFinished {
		return nil
	}
	switch ev.Subject.Kind {
	case model.KindUnit:
		return deriveL1Convergence(ev, st, pol)
	case model.KindTrain:
		return deriveL2Convergence(ev, st, pol)
	}
	return nil
}

func deriveL2Convergence(ev model.Event, st *state.State, pol *policy.Policy) []model.Event {
	p, err := model.Decode[model.ReviewFinished](ev)
	if err != nil || p.Level != model.ReviewL2 || !p.Converges || p.Overtaken || (p.Verdict != model.VerdictPass && p.Verdict != model.VerdictBlock) {
		return nil
	}
	t := st.Train(ev.Subject.Name)
	if t == nil {
		return nil
	}
	var open []state.Finding
	for _, f := range st.OpenTrainBlockers(t.Branch) {
		open = append(open, *f)
	}
	head, maxHeads := CouplingHead(t, ev.Content), pol.Review.L2.MaxHeads
	c := Converge(ConvergeInput{
		Verdict: p.Verdict, Items: p.Items, Prior: p.Prior, Open: open, Head: head, MaxHeads: maxHeads,
		Tags: pol.Review.BlockerTags, Escalated: t.Exhausted[model.BudgetCouplingHeads] != "", L2: true,
	})
	var out []model.Event
	add := func(content string, pl model.Payload) {
		e := model.MustNew(ev.Subject, pl)
		e.Content = content
		out = append(out, e)
	}
	for _, r := range c.Raised {
		r.Review, r.Round = ev.ID, t.Coupling.Round
		add(ev.Content, r)
	}
	for _, r := range c.Resolved {
		// An L2 repro is evidence for the next round, not a check of its own.
		r.Review, r.Regression = ev.ID, ""
		add("", r)
	}
	for _, r := range c.Reclassified {
		add("", r)
	}
	if c.Exhausted {
		// Whoever sealed the train decides; failing that whoever asked for
		// this review, then whoever started the train.
		owner := ""
		for _, who := range []string{t.SealedBy, ev.Actor, t.StartedBy} {
			if model.Identified(who) {
				owner = who
				break
			}
		}
		add("", model.BudgetExhausted{Kind: model.BudgetCouplingHeads, Limit: maxHeads, Used: head, Owner: owner,
			Note: fmt.Sprintf("%d reviewed train contents; %d blocker(s) became follow-ups, %d still block", head, c.FollowUps, len(c.Open))})
	}
	return out
}

func deriveL1Convergence(ev model.Event, st *state.State, pol *policy.Policy) []model.Event {
	p, err := model.Decode[model.ReviewFinished](ev)
	if err != nil || p.Level != model.ReviewL1 || p.Overtaken {
		return nil
	}
	u := st.Units[ev.Subject.Name]
	if u == nil || (p.Verdict != model.VerdictPass && p.Verdict != model.VerdictBlock) {
		return nil
	}
	var open []state.Finding
	for _, f := range st.OpenBlockers(u.Name) {
		open = append(open, *f)
	}
	head := ReviewHead(u, ev.Content)
	maxHeads := pol.Review.L1.MaxHeads
	c := Converge(ConvergeInput{
		Verdict: p.Verdict, Items: p.Items, Prior: p.Prior, Open: open, Head: head, MaxHeads: maxHeads,
		Tags: pol.Review.BlockerTags, Escalated: u.Exhausted[model.BudgetReviewHeads] != "",
	})
	round := p.Round
	if n := len(u.ReviewHistory); n > 0 {
		round = u.ReviewHistory[n-1].Round
	}
	subj := ev.Subject
	var out []model.Event
	add := func(content string, pl model.Payload) {
		e := model.MustNew(subj, pl)
		e.Content = content
		out = append(out, e)
	}
	for _, r := range c.Raised {
		r.Review, r.Round = ev.ID, round
		add(ev.Content, r)
	}
	for _, r := range c.Resolved {
		r.Review = ev.ID
		add("", r)
	}
	for _, r := range c.Reclassified {
		add("", r)
	}
	owner := UnitOwner(u)
	if c.Exhausted {
		add("", model.BudgetExhausted{Kind: model.BudgetReviewHeads, Limit: maxHeads, Used: head, Owner: owner,
			Note: fmt.Sprintf("%d reviewed heads; %d blocker(s) became follow-ups, %d still block", head, c.FollowUps, len(c.Open))})
	}

	// Notes: the decided review supersedes the
	// earlier review notes and posts its digest while blockers are open.
	var superseded []int
	for _, n := range u.OpenNotes() {
		if strings.HasPrefix(n.By, "review:") {
			superseded = append(superseded, n.ID)
		}
	}
	if len(superseded) > 0 {
		add("", model.NoteClosed{NoteIDs: superseded, Reason: model.NoteSuperseded})
	}
	if len(c.Open) > 0 || c.Exhausted {
		var b strings.Builder
		verdict := "BLOCK"
		if len(c.Open) == 0 {
			verdict = "PASS"
		}
		fmt.Fprintf(&b, "L1 review of %s: %s", short10(p.SHA), verdict)
		for _, o := range c.Open {
			fmt.Fprintf(&b, "\n  %s %s — %s", o.P, o.Where, o.Title)
		}
		if c.Exhausted {
			who := owner
			if who == "" {
				who = "the unit's owner"
			}
			fmt.Fprintf(&b, "\n  review-head budget spent (%d/%d): %d finding(s) became follow-ups; %s decides", head, maxHeads, c.FollowUps, who)
		}
		fmt.Fprintf(&b, "\n  full report: %s", p.ReportPath)
		add("", model.NotePosted{NoteID: len(u.Notes) + 1, Text: b.String(), By: "review:" + p.Reviewer})
	}
	return out
}
