package model

// legacy records that event payloads carry. JSON names are exactly
// legacy state.json keys, so imported records map 1:1.
// Fields marked "Go" are additions the legacy writer never writes.

// TrainUnit is one boarded unit of a train (state.json trains[b].units[i]).
type TrainUnit struct {
	Name         string   `json:"name"`
	SourceBranch string   `json:"source_branch"`
	SourceHead   string   `json:"source_head"`
	ForkPoint    string   `json:"fork_point"`
	DependsOn    []string `json:"depends_on"`
	DepsNamed    []string `json:"deps_named"`
	// DepsPosition is nil on entries written before it existed; narrowing
	// treats nil (not empty) as "never computed".
	DepsPosition     []string `json:"deps_position"`
	Fix              bool     `json:"fix"`
	ResolvedConflict bool     `json:"resolved_conflict"`
	TrainSHAs        []string `json:"train_shas"`
	Files            []string `json:"files"`
	Summary          string   `json:"summary"`
	ReviewSHA        string   `json:"review_sha"`
	ReviewRounds     int      `json:"review_rounds"`
	Reviewer         string   `json:"reviewer"`
	BoardedAt        string   `json:"boarded_at"`

	Content  string `json:"content,omitempty"`  // Go: tree of source_head
	Override string `json:"override,omitempty"` // Go: override.recorded event id if boarded past a non-PASS verdict
}

// PR is a train's pull request (state.json trains[b].pr).
type PR struct {
	Host   string `json:"host"` // forge kind: forgejo | managed | github | unknown
	Number int    `json:"number"`
	URL    string `json:"url"`
	Draft  bool   `json:"draft"`
}

// SyncRecord is the upstream sync layer of a train (trains[b].sync).
type SyncRecord struct {
	MergeSHA         string   `json:"merge_sha"`
	VendorSHA        string   `json:"vendor_sha"`
	Resolved         []string `json:"resolved"`
	Log              string   `json:"log"`
	At               string   `json:"at"`
	ReplayedConflict bool     `json:"replayed_conflict,omitempty"`
}

// PendingBoard is a paused, conflicted board (state.json pending_board).
type PendingBoard struct {
	Train            string `json:"train"`
	Unit             string `json:"unit"`
	PreBoardTrainSHA string `json:"pre_board_train_sha"`
	Worktree         string `json:"worktree"`
	Fix              bool   `json:"fix"`
	// Override is the override.recorded event id this board went past the
	// gate with (Go); board --continue records it on the entry.
	Override string `json:"override,omitempty"`
}

// PendingReplay is a paused drop/restack replay (state.json pending_replay).
type PendingReplay struct {
	Train          string       `json:"train"`
	Worktree       string       `json:"worktree"`
	NewBaseSHA     string       `json:"new_base_sha"`
	NewContractSHA string       `json:"new_contract_sha"`
	DropSync       bool         `json:"drop_sync"`
	Queue          []ReplayStep `json:"queue"`
	Done           []TrainUnit  `json:"done"`
	PreSHA         string       `json:"pre_sha"`
	Finish         ReplayFinish `json:"finish"`
	// NewSync is the rebuilt upstream sync record once the sync step of
	// the replay completed; nil until then.
	NewSync *SyncRecord `json:"new_sync,omitempty"`
	// Start is the train record the replay started from (Go): the branch
	// moves only from Start.Tip, and only while the train still has it.
	Start *ReplayStart `json:"start,omitempty"`
}

// ReplayStart is the part of a train record a replay reads or rewrites,
// captured when it starts (Go).
type ReplayStart struct {
	Tip         string      `json:"tip"`
	Status      string      `json:"status"`
	Base        string      `json:"base"`
	BaseSHA     string      `json:"base_sha"`
	ParentTrain string      `json:"parent_train"`
	ContractSHA string      `json:"contract_sha"`
	Sync        *SyncRecord `json:"sync,omitempty"`
	Units       []TrainUnit `json:"units"`
}

// ReplayStep is one queued step of a replay: kind "unit", "contract" or "sync".
type ReplayStep struct {
	Kind          string      `json:"kind"`
	Entry         *TrainUnit  `json:"entry,omitempty"`
	Commits       []string    `json:"commits,omitempty"`
	MergeSHA      string      `json:"merge_sha,omitempty"`
	VendorSHA     string      `json:"vendor_sha,omitempty"`
	Record        *SyncRecord `json:"record,omitempty"`
	ResolvedAgain bool        `json:"resolved_again,omitempty"`
}

// ReplayFinish says what to do when a replay completes.
type ReplayFinish struct {
	Op              string          `json:"op"` // "drop" | "restack"
	Evicted         []ReplayEvicted `json:"evicted,omitempty"`
	RestoreWorktree bool            `json:"restore_worktree,omitempty"`
	OntoRef         string          `json:"onto_ref,omitempty"`
	Base            string          `json:"base,omitempty"`
	Notes           []string        `json:"notes,omitempty"`
}

// ReplayEvicted names a unit a drop evicts.
type ReplayEvicted struct {
	Name       string `json:"name"`
	SourceHead string `json:"source_head"`
}

// ReviewFinding is the legacy finding shape ({p, where, title}).
type ReviewFinding struct {
	P     string `json:"p"`
	Where string `json:"where"`
	Title string `json:"title"`
}
