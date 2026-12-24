// Package judge computes gate verdicts from receipts and events. It calls
// no model, runs no git and does no I/O except through Input.Receipts; the
// caller gathers every observed fact into Input. It must never import
// internal/rules (enforced by internal/archtest).
//

package judge

import (
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Gate names.
type Gate string

const (
	GateUnit     Gate = "unit"     // a unit's own evidence (verdict <unit>)
	GateTrain    Gate = "train"    // a train's own evidence (verdict <train>)
	GateBoard    Gate = "board"    // unit → train
	GateDispatch Gate = "dispatch" // train → PR
	GateMerge    Gate = "merge"    // PR → base
)

// Item kinds.
const (
	ItemCheck    = "check"
	ItemReview   = "review"
	ItemDeps     = "deps"
	ItemCase     = "case"
	ItemContract = "contract"
	ItemCI       = "ci"
	ItemHuman    = "human"
	ItemBudget   = "budget"
	ItemPRs      = "prs"

	ItemPR      = "pr"      // the train's pull request and its head
	ItemSubject = "subject" // the unit or train record itself
)

// Receipts is the read side of the receipt store (ledger.Receipts).
type Receipts interface {
	Latest(content, check string) (*model.Receipt, error)
	// Get reads the receipt id of check bound to content; nil, nil when
	// there is none.
	Get(content, check, id string) (*model.Receipt, error)
}

// Required is one check the merged plan requires, with the hash of its
// current definition; a receipt with another def_hash is stale.
type Required struct {
	Name    string `json:"name"`
	DefHash string `json:"def_hash"`
	// Advisory: the check is reported and gates nothing (a regression
	// repro that has never passed on its unit).
	Advisory bool `json:"advisory,omitempty"`
}

// Facts are observations the caller made outside the ledger (git, forge).
type Facts struct {
	Head    string   `json:"head,omitempty"`  // commit the content was taken from
	Files   []string `json:"files,omitempty"` // paths the subject changes against its base
	OpenPRs int      `json:"open_prs"`        // open train PRs on the forge; -1 unknown
	PRHead  string   `json:"pr_head,omitempty"`
	// ContractInFork reports whether the train's sealed contract commit is
	// an ancestor of the unit's fork point; nil when unknown or no contract.
	ContractInFork *bool `json:"contract_in_fork,omitempty"`

	// OpenPRList names the counted open train PRs ("#12 (head)").
	OpenPRList []string `json:"open_pr_list,omitempty"`
	// ForgeError says why forge facts (OpenPRs, PRHead) are unknown.
	ForgeError string `json:"forge_error,omitempty"`
	// Cases are the acceptance cases the policy requires for the changed
	// files, with the hashes of their current definition and harness.
	Cases []CaseFact `json:"cases,omitempty"`
	// Uncovered are changed files that need a case but no case covers.
	Uncovered []string `json:"uncovered,omitempty"`
	// Worktree is the unit's checkout, named in remedies; "" when removed.
	Worktree string `json:"worktree,omitempty"`
}

// CaseFact is one required acceptance case as declared at the subject's
// head.
type CaseFact struct {
	ID          string   `json:"id"`
	CaseHash    string   `json:"case_hash"`
	HarnessHash string   `json:"harness_hash"`
	Faults      []string `json:"faults,omitempty"` // declared fault ids; none: admit --observed
}

// Input is everything a verdict may depend on.
type Input struct {
	Gate     Gate
	Subject  model.Subject
	Content  string // tree hash the verdict is about
	State    *state.State
	Receipts Receipts
	Policy   *policy.Policy
	Required []Required
	Facts    Facts
	// Prog prefixes remedy commands so they
	// run as printed.
	Prog string

	// Train is the train a unit gate is about: the board target, or the
	// train the unit is boarded on. "" when there is none.
	Train string
	// JudgeRef is judge_ref from the policy at JudgeRefAt, the merge base of
	// the subject with its trunk (never the working tree).
	JudgeRef   string
	JudgeRefAt string
}

// Item is one line of evidence.
type Item struct {
	Kind    string       `json:"kind"`
	Name    string       `json:"name"`
	Result  model.Result `json:"result"`
	Note    string       `json:"note,omitempty"`
	Log     string       `json:"log,omitempty"`
	Receipt string       `json:"receipt,omitempty"`
	// Blockers pins a failed L1 item to the exact findings the owner saw.
	Blockers []string `json:"blockers,omitempty"`
	// Remedy are the commands that bring this item's missing evidence,
	// a subset of the verdict's; none on a passing item.
	Remedy []string `json:"remedy,omitempty"`
}

// Verdict is the three-valued answer for one gate.
type Verdict struct {
	Gate    Gate          `json:"gate"`
	Subject model.Subject `json:"subject"`
	Content string        `json:"content"`
	Result  model.Result  `json:"result"`
	Items   []Item        `json:"items"`
	Remedy  []string      `json:"remedy,omitempty"` // runnable commands, in order

	// The pinned judge version and the commit its policy was
	// read from.
	JudgeRef   string `json:"judge_ref,omitempty"`
	JudgeRefAt string `json:"judge_ref_at,omitempty"`

	// Phase is where a judged unit stands (Phase* constants); "" for a
	// train.
	Phase string `json:"phase,omitempty"`
}

// ExitCode maps the result to 0/1/2.
func (v Verdict) ExitCode() int { return v.Result.ExitCode() }

// Judge is what commands call, so tests can inject a fake.
type Judge interface {
	Evaluate(Input) Verdict
}

// Func adapts a function to Judge.
type Func func(Input) Verdict

func (f Func) Evaluate(in Input) Verdict { return f(in) }

// Default is the real judge.
var Default Judge = Func(Evaluate)
