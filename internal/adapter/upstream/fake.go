package upstream

import (
	"context"
	"sync"

	"github.com/nexu-io/gtrain/internal/proc"
)

// Fake runs a Go function instead of the sync command (for example one that
// merges a branch in dir with gitx). stable contract.
type Fake struct {
	mu   sync.Mutex
	Runs []Sync
	Do   func(dir string, s Sync) (proc.Result, error)
}

func (f *Fake) Run(ctx context.Context, dir string, s Sync, logPath string, env []string) (proc.Result, error) {
	f.mu.Lock()
	f.Runs = append(f.Runs, s)
	f.mu.Unlock()
	if f.Do == nil {
		return proc.Result{}, nil
	}
	return f.Do(dir, s)
}
