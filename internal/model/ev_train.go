package model

// Train lifecycle, contract floor and upstream sync events.
// Fold: internal/state/fold_train.go.

const (
	TypeTrainStarted   = "train.started"
	TypeTrainActivated = "train.activated"
	TypeTrainSealed    = "train.sealed"
	TypeTrainUnsealed  = "train.unsealed"
	TypeContractOpened = "contract.opened"
	TypeContractSealed = "contract.sealed"
	TypeSyncStarted    = "sync.started"
	TypeSyncPaused     = "sync.paused"
	TypeSyncAborted    = "sync.aborted"
	TypeTrainSynced    = "train.synced"
	TypeTrainRetired   = "train.retired"
)

// TrainStarted: `start` created the train branch. Subject train:<branch>.
// Fold: new train record, status assembling, owner go; repo active_train when
// Activate (unless --no-switch / TRAIN_NAME preserved it).
type TrainStarted struct {
	Meta
	Base        string `json:"base"`     // target trunk ref; root base when stacked
	BaseSHA     string `json:"base_sha"` // commit the branch was created at
	ParentTrain string `json:"parent_train,omitempty"`
	Activate    bool   `json:"activate,omitempty"`
	// WindowStart and WindowEnd record the fixed-cadence collecting window
	// (RFC3339, e.g. 4h slot). Empty for legacy or --no-window trains.
	WindowStart string `json:"window_start,omitempty"`
	WindowEnd   string `json:"window_end,omitempty"`
	// Forced lists the lifecycle limits `start --force` went past (rule
	// ids, e.g. "one-collecting"), so a forced start leaves a trace.
	Forced      []string `json:"forced,omitempty"`
	ForceReason string   `json:"force_reason,omitempty"`
}

// TrainActivated: repo active_train switched to the subject train
// (`start` naming an existing train).
type TrainActivated struct {
	Meta
}

// TrainSealed: the train takes only fixes and drops from now on.
// Fold: sealed_at = at, sealed_by = actor (empty when unidentified).
type TrainSealed struct {
	Meta
	Auto   bool   `json:"auto,omitempty"`   // sealed by dispatch or schedule rather than `seal`
	Reason string `json:"reason,omitempty"` // "manual" | "dispatch" | "schedule" | "capacity"
}

// TrainUnsealed: the train collects units again. Fold: clears sealed_*.
type TrainUnsealed struct {
	Meta
	Forced []string `json:"forced,omitempty"` // limits `unseal --force` went past
}

// ContractOpened: `contract --open` created the contract worktree.
// Subject contract:<train branch>.
type ContractOpened struct {
	Meta
	Worktree string `json:"worktree"`
}

// ContractSealed: `contract --seal` froze the floor. Subject
// contract:<train branch>; Content = tree of SHA. Fold: train contract_sha.
// Evidence of units forked below this point goes stale (judge).
type ContractSealed struct {
	Meta
	SHA string `json:"sha"`
}

// SyncStarted: an upstream sync worktree was prepared. Subject train.
// Fold: train pending_sync = {pre_sha, worktree, at}.
type SyncStarted struct {
	Meta
	PreSHA   string `json:"pre_sha"`
	Worktree string `json:"worktree"`
	Cmd      string `json:"cmd,omitempty"`
	Auto     bool   `json:"auto,omitempty"` // started by `start`
}

// SyncPaused: the sync command ran and left conflicts for a person.
// Fold: pending_sync.log / pending_sync.conflicts.
type SyncPaused struct {
	Meta
	Log       string   `json:"log"`
	Conflicts []string `json:"conflicts,omitempty"`
}

// SyncAborted: the open sync was closed without sealing (aborted, nothing to
// merge, command failed, or auto-sync conflicts). Fold: pops pending_sync.
type SyncAborted struct {
	Meta
	Reason string `json:"reason"` // "aborted" | "nothing" | "failed" | "conflicts"
	Log    string `json:"log,omitempty"`
}

// TrainSynced: the upstream merge was sealed as the train's floor.
// Fold: sync record, contract_sha, checked_sha cleared, pending_sync popped.
type TrainSynced struct {
	Meta
	MergeSHA    string   `json:"merge_sha"`
	VendorSHA   string   `json:"vendor_sha"`
	Resolved    []string `json:"resolved"`
	Log         string   `json:"log"`
	ContractSHA string   `json:"contract_sha"` // HEAD of the sync worktree (merge + commits on top)
}

// TrainRetired: `retire --train` closed an unmerged scratch/abandoned train.
// Fold: status retired, optional active_train switch, boarded units retired.
type TrainRetired struct {
	Meta
	Reason      string `json:"reason,omitempty"`
	Activate    bool   `json:"activate,omitempty"`
	ActiveTrain string `json:"active_train,omitempty"`
}

func (TrainStarted) EventType() string   { return TypeTrainStarted }
func (TrainActivated) EventType() string { return TypeTrainActivated }
func (TrainSealed) EventType() string    { return TypeTrainSealed }
func (TrainUnsealed) EventType() string  { return TypeTrainUnsealed }
func (ContractOpened) EventType() string { return TypeContractOpened }
func (ContractSealed) EventType() string { return TypeContractSealed }
func (SyncStarted) EventType() string    { return TypeSyncStarted }
func (SyncPaused) EventType() string     { return TypeSyncPaused }
func (SyncAborted) EventType() string    { return TypeSyncAborted }
func (TrainSynced) EventType() string    { return TypeTrainSynced }
func (TrainRetired) EventType() string   { return TypeTrainRetired }

func init() {
	register(TrainStarted{})
	register(TrainActivated{})
	register(TrainSealed{})
	register(TrainUnsealed{})
	register(ContractOpened{})
	register(ContractSealed{})
	register(SyncStarted{})
	register(SyncPaused{})
	register(SyncAborted{})
	register(TrainSynced{})
	register(TrainRetired{})
}
