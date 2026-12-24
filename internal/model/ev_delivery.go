package model

// Dispatch, forge observations, merge and land.
// Fold: internal/state/fold_delivery.go.

const (
	TypeTrainDispatched = "train.dispatched"
	TypePRReady         = "pr.ready"
	TypePRMerged        = "pr.merged"
	TypeCIObserved      = "ci.observed"
	TypeHumanConfirmed  = "human.confirmed"
	TypeTrainLanded     = "train.landed"
	TypeUnitLanded      = "unit.landed"
	TypeLogsPruned      = "logs.pruned"
	TypeReleaseTagged   = "release.tagged"
)

// CIReceiptCheck is the check name of the receipt `ci` writes for each new
// CI observation (Kind ReceiptCI, Content = tree of the PR head). The merge
// gate reads it with Receipts.Latest(<tree of PR head>, CIReceiptCheck).
const CIReceiptCheck = "ci"

// SquashPlan binds an ordered batch to the tested history and remote.
type SquashPlan struct {
	Repo   string       `json:"repo"`
	Base   string       `json:"base"`
	Parent string       `json:"parent"`
	Tip    string       `json:"tip"`
	Steps  []SquashStep `json:"steps"`
}
type SquashStep struct {
	Number int    `json:"number"`
	Head   string `json:"head"`
	Tree   string `json:"tree"`
	Queued bool   `json:"queued,omitempty"`
	Merged string `json:"merged,omitempty"`
}

// TrainDispatched: the train branch was pushed and its PR created or
// updated. Subject train; Content = tree of Head. Fold:
// status dispatched, pr = PR, and sealed (sealed_at/by) if it was not.
type TrainDispatched struct {
	Squash *SquashPlan `json:"squash,omitempty"`
	Meta
	PR       PR     `json:"pr"`
	Head     string `json:"head"`
	Remote   string `json:"remote"`
	Title    string `json:"title"`
	BodyFile string `json:"body_file,omitempty"`
	Created  bool   `json:"created,omitempty"` // a new PR (vs. an update of the existing one)
}

// PRReady: the PR left draft. Fold: pr.draft = false.
type PRReady struct {
	Meta
	Number int `json:"number"`
}

// PRMerged: `pr --merge` asked the forge to merge. Logged; `land` follows.
type PRMerged struct {
	Commit string `json:"commit,omitempty"`
	Meta
	Number int    `json:"number"`
	Style  string `json:"style"` // "rebase" | "merge"
	Head   string `json:"head"`
}

// CIObserved is an observation of the PR and its remote checks, bound to the
// PR head it saw. Subject train; Content = tree of HeadSHA when known.
// Fold: train ci = the latest observation.
type CIObserved struct {
	Meta
	Number    int        `json:"number"`
	URL       string     `json:"url,omitempty"`
	State     string     `json:"state"` // OPEN | MERGED | CLOSED | UNKNOWN
	Draft     bool       `json:"draft"`
	Mergeable string     `json:"mergeable,omitempty"`
	HeadSHA   string     `json:"head_sha"`
	HeadRef   string     `json:"head_ref,omitempty"`
	BaseRef   string     `json:"base_ref,omitempty"`
	Checks    []CICheck  `json:"checks"`
	Reviews   []CIReview `json:"reviews,omitempty"`
	// Result is the forge's view of mergeability at HeadSHA: FAIL on a
	// failing check, conflicts, requested changes or a closed PR; UNKNOWN
	// while checks are pending or none are reported; PASS otherwise.
	// Problems says why it is not PASS.
	Result   Result   `json:"result,omitempty"`
	Problems []string `json:"problems,omitempty"`
	Receipt  string   `json:"receipt,omitempty"` // id of the CIReceiptCheck receipt, when Content is known
}

// CICheck is one remote check. Bucket: "pass" | "fail" | "pending".
type CICheck struct {
	Name      string `json:"name"`
	Bucket    string `json:"bucket"`
	State     string `json:"state,omitempty"`
	URL       string `json:"url,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// CIReview is one PR review as the forge reports it.
type CIReview struct {
	Author string `json:"author"`
	State  string `json:"state"` // APPROVED | CHANGES_REQUESTED | DISMISSED | COMMENTED
	Bot    bool   `json:"bot,omitempty"`
}

// HumanConfirmed: a person confirmed a gate (sensitive paths need one before
// merge). Source "pr-approval" (non-bot approval observed on the PR) or "tty"
// (interactive confirmation with no agent identity). Subject train.
type HumanConfirmed struct {
	Meta
	Gate   string `json:"gate"`
	Source string `json:"source"`
	Login  string `json:"login,omitempty"`
	Number int    `json:"number,omitempty"`
	Head   string `json:"head"`
}

// TrainLanded: the train is in its base. Fold: status landed, landed_at;
// every unit in Units landed with its notes discarded; when Activate, repo
// active_train = ActiveTrain ("" clears it).
type TrainLanded struct {
	Meta
	Units       []string `json:"units"`
	Activate    bool     `json:"activate,omitempty"`
	ActiveTrain string   `json:"active_train,omitempty"`
	Merged      bool     `json:"merged,omitempty"` // --merged: landed by assertion, not ancestry
	Forced      bool     `json:"forced,omitempty"` // --force: the ancestry check was skipped
	// Shipped is the base commit the train became, kept so a release tag
	// that failed can still be taken after the branch is gone.
	Shipped string `json:"shipped,omitempty"`
}

// UnitLanded marks one unit landed outside a train.landed (rare; import).
type UnitLanded struct {
	Meta
	Train string `json:"train"`
}

// LogsPruned records log retention at land; it changes no state.
type LogsPruned struct {
	Meta
	Files      int      `json:"files"`
	Bytes      int64    `json:"bytes"`
	KeptTrains []string `json:"kept_trains"`
}

// ReleaseTagged records the release tag pushed for a landed commit; it
// changes no state.
type ReleaseTagged struct {
	Meta
	Version string `json:"version"`
	Tag     string `json:"tag"`
	Commit  string `json:"commit"`
}

func (TrainDispatched) EventType() string { return TypeTrainDispatched }
func (PRReady) EventType() string         { return TypePRReady }
func (PRMerged) EventType() string        { return TypePRMerged }
func (CIObserved) EventType() string      { return TypeCIObserved }
func (HumanConfirmed) EventType() string  { return TypeHumanConfirmed }
func (TrainLanded) EventType() string     { return TypeTrainLanded }
func (UnitLanded) EventType() string      { return TypeUnitLanded }
func (LogsPruned) EventType() string      { return TypeLogsPruned }
func (ReleaseTagged) EventType() string   { return TypeReleaseTagged }

func init() {
	register(TrainDispatched{})
	register(PRReady{})
	register(PRMerged{})
	register(CIObserved{})
	register(HumanConfirmed{})
	register(TrainLanded{})
	register(UnitLanded{})
	register(LogsPruned{})
	register(ReleaseTagged{})
}
