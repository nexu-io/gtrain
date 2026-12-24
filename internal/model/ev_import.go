package model

import "encoding/json"

// Legacy state import. Fold: internal/state/fold_import.go.
//
// Imported history is written with Actor ActorImport, Rules 0 and Meta.Imported.
// Any catalog type may be imported as history (review.finished for every
// review_history entry and every version of an unreferenced reviews/L1-*.md,
// unit.created, unit.boarded, ...): those events feed `log` and `stats` but
// do not change the projection. The views show a review imported from a
// report file only while no newer version and no recorded review names the
// file. The projection of a legacy-managed train or unit is its latest
// import.record.

const (
	TypeImportRecord = "import.record"
	TypeImportSynced = "import.synced"
)

// Import record kinds.
const (
	ImportTrain = "train" // Name: branch; Record: state.json trains[branch]
	ImportUnit  = "unit"  // Name: unit; Record: state.json units[name]
	ImportRepo  = "repo"  // Record: {"active_train", "pending_board", "pending_replay"}
)

// ImportRecord carries one raw legacy record. Subject: train, unit, or repo.
// Fold: the record replaces the projection's record verbatim (owner python,
// Raw kept for byte-faithful output).
type ImportRecord struct {
	Meta
	Kind   string          `json:"kind"`
	Name   string          `json:"name,omitempty"`
	Record json.RawMessage `json:"record"`
}

// ImportSynced is the importer's cursor: what it saw last. The next import
// runs only when state.json or reviews/ differ from it.
type ImportSynced struct {
	Meta
	StateSize   int64  `json:"state_size"`
	StateMTime  string `json:"state_mtime"`
	StateHash   string `json:"state_hash"`
	Reviews     int    `json:"reviews"`
	ReviewsHash string `json:"reviews_hash"`
	Records     int    `json:"records"` // import.record events written by this pass
	History     int    `json:"history"` // history events written by this pass
	// Hashes maps every legacy record seen ("train:<branch>", "unit:<name>",
	// "repo") to a hash of its content, so the next pass imports only the
	// records that changed.
	Hashes map[string]string `json:"hashes,omitempty"`
}

func (ImportRecord) EventType() string { return TypeImportRecord }
func (ImportSynced) EventType() string { return TypeImportSynced }

func init() {
	register(ImportRecord{})
	register(ImportSynced{})
}
