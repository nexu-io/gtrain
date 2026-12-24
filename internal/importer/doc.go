// Package importer turns legacy state.json and reviews/*.md into
// historical events (actor import:python, rules 0) and re-imports them
// incrementally. It also holds the read side of status, who, log and stats,
// and the on-disk projection cache under projections/.
//
// Two paths reach legacy state:
//
//   - Write commands call Sync before they run: under projections/import.lock
//     it appends what changed since the last import.synced (import.record
//     for every changed train, unit and repo record; history events for
//     reviews, boardings, train starts, seals and landings it has not seen)
//     and refreshes the projection cache.
//   - Read-only commands write nothing and take no lock: Current folds the
//     cache and the log tail and overlays the pending import.record events
//     in memory; Events returns the log plus the pending history.
//
// Imported history keeps its own time and gets a deterministic id (a UUIDv7
// whose timestamp is the fact's time and whose remaining bits hash the fact),
// so importing the same fact twice is a no-op.
package importer
