package model

// Boarding, eviction, replay and staleness.
// Fold: internal/state/fold_assembly.go.

const (
	TypeUnitBoarded    = "unit.boarded"
	TypeBoardPaused    = "board.paused"
	TypeBoardAborted   = "board.aborted"
	TypeUnitDropped    = "unit.dropped"
	TypeTrainRestacked = "train.restacked"
	TypeTrainUpdated   = "train.updated"
	TypeReplayPaused   = "replay.paused"
	TypeReplayAborted  = "replay.aborted"
	TypeTrainStale     = "train.stale"
	TypeBisectFinished = "bisect.finished"
)

// UnitBoarded: the unit's commits were cherry-picked onto Train. Subject
// unit; Content = tree of the unit head. Fold: Entry appended to the train,
// train checked_sha and coupling reset; unit status boarded, boarded_train;
// worktree_removed when WorktreeRemoved; pending_board popped when it was
// this unit's (board --continue).
type UnitBoarded struct {
	Meta
	Train           string    `json:"train"`
	Entry           TrainUnit `json:"entry"`
	WorktreeRemoved bool      `json:"worktree_removed,omitempty"`
}

// BoardPaused: a cherry-pick conflicted; the board waits for --continue.
// Subject train. Fold: repo pending_board.
type BoardPaused struct {
	Meta
	Pending PendingBoard `json:"pending"`
}

// BoardAborted: `board --abort`. Fold: pops pending_board.
type BoardAborted struct {
	Meta
}

// UnitDropped: the unit left Train (drop). Subject unit. Fold: boarded_train
// cleared; Restored → status open, worktree = Worktree, worktree_removed
// cleared; else status evicted and notes discarded.
type UnitDropped struct {
	Meta
	Train    string `json:"train"`
	Restored bool   `json:"restored,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	Head     string `json:"head,omitempty"`
}

// TrainRestacked: a replay finished (Op "restack" or "drop") and the train
// branch moved to Final. Subject train. Fold: base_sha, contract_sha, sync,
// units replaced; base / parent_train per Base / ClearParent; checked_sha,
// coupling and stale reason reset; pending_replay popped when it was this
// train's.
type TrainRestacked struct {
	Meta
	Op          string      `json:"op"`
	BaseSHA     string      `json:"base_sha"`
	Base        string      `json:"base,omitempty"` // new target base ref; empty: unchanged
	ClearParent bool        `json:"clear_parent,omitempty"`
	ContractSHA string      `json:"contract_sha"`
	Sync        *SyncRecord `json:"sync,omitempty"`
	DropSync    bool        `json:"drop_sync,omitempty"`
	Units       []TrainUnit `json:"units"`
	OntoRef     string      `json:"onto_ref,omitempty"`
	Final       string      `json:"final"` // new train tip
	Notes       []string    `json:"notes,omitempty"`
}

// TrainUpdated patches a train's boarded entries (dependency backfill or
// narrowing on train entries). Units nil: unchanged.
type TrainUpdated struct {
	Meta
	Reason string       `json:"reason"`
	Units  *[]TrainUnit `json:"units,omitempty"`
}

// ReplayPaused: a replay conflicted; repo pending_replay holds the job.
// Subject train.
type ReplayPaused struct {
	Meta
	Pending PendingReplay `json:"pending"`
}

// ReplayAborted: `restack --abort`. Fold: pops pending_replay.
type ReplayAborted struct {
	Meta
}

// TrainStale: a lower train moved; this stacked train must be replayed
// before its next check or dispatch. Cleared by train.restacked.
type TrainStale struct {
	Meta
	Reason string `json:"reason"` // "<parent> landed" | "<n> commit(s) behind <parent>" | "<parent> was rewritten"
}

// BisectFinished records a bisect run for the log; it changes no state.
type BisectFinished struct {
	Meta
	Cmd     string   `json:"cmd,omitempty"`
	Steps   []string `json:"steps,omitempty"` // only these train check steps ran
	SHA     string   `json:"sha,omitempty"`   // the train head it bisected; "" on older records
	Check   int64    `json:"check,omitempty"` // seq of the plan check of that head it started from; 0 when there was none
	Result  string   `json:"result"`          // "culprit" | "passes" | "base-fails" | "undecided"
	Culprit string   `json:"culprit,omitempty"`
	Rounds  int      `json:"rounds"`
	Logs    []string `json:"logs,omitempty"`
}

func (UnitBoarded) EventType() string    { return TypeUnitBoarded }
func (BoardPaused) EventType() string    { return TypeBoardPaused }
func (BoardAborted) EventType() string   { return TypeBoardAborted }
func (UnitDropped) EventType() string    { return TypeUnitDropped }
func (TrainRestacked) EventType() string { return TypeTrainRestacked }
func (TrainUpdated) EventType() string   { return TypeTrainUpdated }
func (ReplayPaused) EventType() string   { return TypeReplayPaused }
func (ReplayAborted) EventType() string  { return TypeReplayAborted }
func (TrainStale) EventType() string     { return TypeTrainStale }
func (BisectFinished) EventType() string { return TypeBisectFinished }

func init() {
	register(UnitBoarded{})
	register(BoardPaused{})
	register(BoardAborted{})
	register(UnitDropped{})
	register(TrainRestacked{})
	register(TrainUpdated{})
	register(ReplayPaused{})
	register(ReplayAborted{})
	register(TrainStale{})
	register(BisectFinished{})
}
