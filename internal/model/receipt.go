package model

// Receipt kinds.
const (
	ReceiptCheck  = "check"  // one step of a check plan
	ReceiptReview = "review" // a review run (report path in Log)
	ReceiptCI     = "ci"     // a remote CI result observed through the forge
	ReceiptCase   = "case"   // an acceptance-case run (admission or evidence)
)

// Receipt is the immutable record of one run. It is written once under
// <state dir>/receipts/<content>/<check-slug>.<id>.json and never modified;
// a rerun writes a new receipt and the latest one wins.
type Receipt struct {
	ID    string `json:"id"`    // UUIDv7, so the lexical order is the time order
	Kind  string `json:"kind"`  // ReceiptCheck, ReceiptReview, ...
	Check string `json:"check"` // the step / check name as the plan names it
	// DefHash is sha256 of the canonical JSON of the check definition from the
	// merged plan (plan.Step.Hash). A receipt whose DefHash differs from the
	// current plan is stale: the judge answers UNKNOWN.
	DefHash string `json:"def_hash"`
	// Content is the git tree hash the run executed against.
	Content string `json:"content"`
	// InputKey hashes the declared inputs of the step (go-module-closure or
	// input-files); equal keys let a receipt be reused for other content.
	InputKey string  `json:"input_key,omitempty"`
	Commit   string  `json:"commit,omitempty"` // informational HEAD the tree came from
	Subject  Subject `json:"subject"`
	Level    string  `json:"level,omitempty"` // "unit" | "train"
	// Result: PASS or FAIL for a run that ran to completion; UNKNOWN for a run
	// that could not be observed (timeout, start failure, dirty tree).
	Result   Result   `json:"result"`
	ExitCode int      `json:"exit_code"`
	TimedOut bool     `json:"timed_out,omitempty"`
	Problems []string `json:"problems,omitempty"` // why the observation is not trustworthy
	Dirty    bool     `json:"dirty,omitempty"`
	Origin   string   `json:"origin"` // "local" | "ci" | "forge"
	Actor    string   `json:"actor"`
	Started  string   `json:"started"`  // RFC3339Nano UTC
	Finished string   `json:"finished"` // RFC3339Nano UTC
	Elapsed  float64  `json:"elapsed"`  // seconds
	Log      string   `json:"log,omitempty"`
	Tail     string   `json:"tail,omitempty"` // last lines of output, short
	// ReusedFrom is set on a receipt written for new content that carries a
	// passing result forward because the inputs did not change; it names the
	// receipt that actually ran.
	ReusedFrom string `json:"reused_from,omitempty"`
}
