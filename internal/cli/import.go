package cli

import (
	"github.com/nexu-io/gtrain/internal/importer"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// Hooks into legacy state import.

// importHook runs before every command, before the notes banner. Write
// commands append what changed in legacy state.json and reviews/ since
// the last import.synced and refresh the projection cache; read-only
// commands write nothing here (loadState overlays the import in memory).
func importHook(c *Ctx) error {
	if c.Cmd.ReadOnly {
		return nil
	}
	warnings, err := importer.Sync(c.Ledger)
	warnImport(c, warnings)
	return err
}

func warnImport(c *Ctx, warnings []string) {
	for _, w := range warnings {
		c.Eprintf("  warning: import: %s\n", w)
	}
}

// loadState builds the projection behind Ctx.State from the projections/
// cache and the log tail. For read-only commands it also folds, in memory
// only, legacy records that changed since the last import.
func loadState(c *Ctx) (*state.State, error) {
	if c.Cmd == nil || !c.Cmd.ReadOnly {
		return importer.Load(c.Ledger)
	}
	st, _, err := importer.Current(c.Ledger, c.Now())
	return st, err
}

// currentState is loadState for status and who, which also report the
// legacy records the in-memory import had to skip.
func currentState(c *Ctx) (*state.State, error) {
	st, warnings, err := importer.Current(c.Ledger, c.Now())
	warnImport(c, warnings)
	return st, err
}

// currentEvents is the log with the pending import, for log and stats.
func currentEvents(c *Ctx) ([]model.Event, error) {
	events, warnings, err := importer.Events(c.Ledger, c.Now())
	warnImport(c, warnings)
	return events, err
}
