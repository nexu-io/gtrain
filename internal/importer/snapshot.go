package importer

import (
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/state"
)

// SnapshotPath names the shared projection cache.
func SnapshotPath(l *ledger.Ledger) string { return l.SnapshotPath() }

// Load reads the checkpoint and unprojected tail without writing.
func Load(l *ledger.Ledger) (*state.State, error) { return l.Project(false) }

// Refresh rebuilds a missing or stale checkpoint.
func Refresh(l *ledger.Ledger) error {
	_, err := l.Project(true)
	return err
}
