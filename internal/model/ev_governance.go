package model

import "encoding/json"

// Governance: gate overrides and budgets. stable contract: written by
// rules.RecordOverride and by budget rules (review heads, attempts and
// capacity). Fold: internal/state/fold_governance.go.

const (
	TypeOverrideRecorded = "override.recorded"
	TypeBudgetExhausted  = "budget.exhausted"
)

// Budget kinds.
const (
	BudgetReviewHeads   = "review-heads"   // review.l1.max_heads distinct heads reviewed
	BudgetCouplingHeads = "coupling-heads" // review.l2.max_heads distinct train contents reviewed
	BudgetAttempts      = "attempts"       // budgets.attempts_per_unit runs
	BudgetTrainCapacity = "train-capacity" // budgets.train_capacity (after halving)
)

// OverrideRecorded: someone went past a gate whose verdict was not PASS.
// The verdict itself is unchanged; this event is the trace, shown in status
// and the PR body. Subject and Content are the verdict's.
type OverrideRecorded struct {
	Meta
	Gate    string          `json:"gate"`
	Result  Result          `json:"result"` // the verdict's result (FAIL or UNKNOWN)
	Reason  string          `json:"reason"`
	Verdict json.RawMessage `json:"verdict"` // the judge.Verdict as computed
}

// BudgetExhausted: a budget ran out. The judge answers UNKNOWN for the
// subject with a remedy that points at Owner.
type BudgetExhausted struct {
	Meta
	Kind  string `json:"kind"`
	Limit int    `json:"limit"`
	Used  int    `json:"used"`
	Owner string `json:"owner,omitempty"` // who decides next
	Note  string `json:"note,omitempty"`
}

func (OverrideRecorded) EventType() string { return TypeOverrideRecorded }
func (BudgetExhausted) EventType() string  { return TypeBudgetExhausted }

func init() {
	register(OverrideRecorded{})
	register(BudgetExhausted{})
}
