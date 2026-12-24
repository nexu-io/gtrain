package model

// Check runs. Fold: internal/state/fold_check.go.

const TypeCheckFinished = "check.finished"

// Check levels.
const (
	LevelUnit  = "unit"
	LevelTrain = "train"
)

// Step statuses in a CheckFinished.
const (
	StepOK        = "ok"
	StepFail      = "fail"
	StepReused    = "reused"    // not run: a receipt for the same inputs passed
	StepSkipped   = "skipped"   // not run: another step failed first
	StepCancelled = "cancelled" // killed: another step failed first
	StepTimeout   = "timeout"   // killed by its timeout (receipt UNKNOWN)
)

// CheckFinished: a check plan ran on a unit (subject unit, Level unit) or a
// train (subject train, Level train). Content = tree of SHA.
// Fold: unit check record and check_steps (ok steps set,
// failed steps popped, skipped/cancelled kept; untouched when Dirty); train
// checked_sha (only when OK), last_check_log, check_steps (untouched when
// Custom); unit scopes ∪= AddScopes; repo train-check history.
type CheckFinished struct {
	Meta
	Level     string      `json:"level"`
	SHA       string      `json:"sha"`
	OK        bool        `json:"ok"`
	Dirty     bool        `json:"dirty,omitempty"`  // unit check with --allow-dirty: no receipts, never evidence
	Custom    bool        `json:"custom,omitempty"` // --cmd override instead of the plan
	Fresh     bool        `json:"fresh,omitempty"`  // --fresh: reuse disabled
	Steps     []CheckStep `json:"steps"`
	LogPath   string      `json:"log_path"`
	AddScopes []string    `json:"add_scopes,omitempty"`
}

// CheckStep is one step of a check run.
type CheckStep struct {
	Name      string  `json:"name"`
	Cmd       string  `json:"cmd"`
	Status    string  `json:"status"` // Step*
	Elapsed   float64 `json:"elapsed"`
	Receipt   string  `json:"receipt,omitempty"` // receipt id (for reused steps: the reused receipt)
	DefHash   string  `json:"def_hash,omitempty"`
	ReusedSHA string  `json:"reused_sha,omitempty"` // commit the reused pass was recorded at
}

func (CheckFinished) EventType() string { return TypeCheckFinished }

func init() { register(CheckFinished{}) }
