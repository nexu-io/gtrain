package model

// Acceptance-case admission. Subject case:<id>.
// Fold: internal/state/fold_case.go.

const TypeCaseAdmitted = "case.admitted"

// Admission methods.
const (
	AdmitFault    = "fault"    // a declared injected fault was caught
	AdmitObserved = "observed" // a real failure on the unit's base or an ancestor
)

// CaseAdmitted records an admission attempt. Valid admission = the latest
// event for (case, case_hash, harness_hash) with OK; a change to the case or
// its harness changes the key and the case falls back to UNKNOWN.
type CaseAdmitted struct {
	Meta
	CaseHash        string        `json:"case_hash"`
	HarnessHash     string        `json:"harness_hash"`
	OK              bool          `json:"ok"`
	Method          string        `json:"method"`
	Faults          []FaultResult `json:"faults,omitempty"`
	ObservedReceipt string        `json:"observed_receipt,omitempty"`
	ObservedContent string        `json:"observed_content,omitempty"`
	ObservedCommit  string        `json:"observed_commit,omitempty"`
	Unit            string        `json:"unit,omitempty"`
}

// FaultResult is the outcome of one injected fault.
type FaultResult struct {
	Fault  string `json:"fault"`
	Caught bool   `json:"caught"`
	Reason string `json:"reason,omitempty"`
}

func (CaseAdmitted) EventType() string { return TypeCaseAdmitted }

func init() { register(CaseAdmitted{}) }
