package judge

import (
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// Phases of a unit: where it stands on its way to a train and who moves it
// next. They are read off a unit or board verdict, so they never disagree
// with the gate.
const (
	PhaseReady           = "ready"            // the board gate passes
	PhaseCheckFailed     = "check-failed"     // a check step failed: the worker fixes it
	PhaseReviewBlocked   = "review-blocked"   // L1 has an open blocker: the worker fixes it
	PhaseBudgetExhausted = "budget-exhausted" // a budget ran out: the owner decides
	PhaseWaitingDeps     = "waiting-deps"     // a unit it builds on is not aboard
	PhaseNeedsCheck      = "needs-check"      // no check receipt for this content
	PhaseReviewing       = "reviewing"        // the L1 review of this head is running
	PhaseNeedsReview     = "needs-review"     // no L1 verdict for this content
	PhaseNeedsEvidence   = "needs-evidence"   // an acceptance case or the contract is missing
	PhaseUnknown         = "unknown"          // the unit or its content cannot be judged
	PhaseBoarded         = "boarded"
	PhaseLanded          = "landed"
)

// phaseOrder: the first non-passing kind in this order names the phase.
// Failures come first (someone must change code), then what only the owner
// can unblock, then evidence that a command run brings.
var phaseOrder = []struct {
	kind   string
	result model.Result // "" matches any non-PASS result
	phase  string
}{
	{ItemSubject, "", PhaseUnknown},
	{ItemCheck, model.FAIL, PhaseCheckFailed},
	{ItemReview, model.FAIL, PhaseReviewBlocked},
	{ItemBudget, "", PhaseBudgetExhausted},
	{ItemDeps, "", PhaseWaitingDeps},
	{ItemCheck, "", PhaseNeedsCheck},
	{ItemReview, "", PhaseNeedsReview},
	{ItemCase, "", PhaseNeedsEvidence},
	{ItemContract, "", PhaseNeedsEvidence},
}

// unitPhase names the phase of unit u from the items of its unit or board
// verdict. reviewing reports an L1 review of the judged head in flight.
func unitPhase(u *state.Unit, items []Item, reviewing bool) string {
	if u != nil {
		switch u.Status {
		case state.UnitBoarded:
			return PhaseBoarded
		case state.UnitLanded:
			return PhaseLanded
		}
	}
	if i := phaseItem(items); i >= 0 {
		for _, o := range phaseOrder {
			if matches(o.kind, o.result, items[i]) {
				if o.phase == PhaseNeedsReview && reviewing {
					return PhaseReviewing
				}
				return o.phase
			}
		}
		return PhaseUnknown
	}
	if u == nil {
		return PhaseUnknown
	}
	return PhaseReady
}

func matches(kind string, result model.Result, it Item) bool {
	return it.Kind == kind && it.Result != model.PASS && (result == "" || it.Result == result)
}

// phaseItem is the index of the item that decides the phase: the first
// match in phaseOrder, else the first item that does not pass; -1 when
// every item passes.
func phaseItem(items []Item) int {
	for _, o := range phaseOrder {
		for i, it := range items {
			if matches(o.kind, o.result, it) {
				return i
			}
		}
	}
	for i, it := range items {
		if it.Result != model.PASS {
			return i
		}
	}
	return -1
}

// PhaseItem is the item of a unit verdict that decides its phase, the one
// to act on first; false when every item passes.
func (v Verdict) PhaseItem() (Item, bool) {
	if i := phaseItem(v.Items); i >= 0 {
		return v.Items[i], true
	}
	return Item{}, false
}
