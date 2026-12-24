package delivery

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/state"
)

// Promotion is what landing branch does to the repo's active train: the first unlanded train stacked on it is its child; when the
// active train is unset or the landed one, the child (else the first
// unlanded train) becomes active.
type Promotion struct {
	Child     string // stacked child, "" when none
	ChildBase string // where the child is replayed to before its next check
	Activate  bool   // active_train changes
	Active    string // the new active train ("" clears it)
}

// Promote computes the promotion for landing branch; base is its base ref.
func Promote(st *state.State, branch, base string) Promotion {
	var p Promotion
	for _, name := range st.TrainNames() {
		t := st.Trains[name]
		if t.ParentTrain == branch && t.Status != state.TrainLanded && name != branch {
			p.Child, p.ChildBase = name, t.Base
			break
		}
	}
	if p.Child == "" {
		p.ChildBase = base
	}
	if active := st.ActiveTrain; active == "" || active == branch || st.Train(active) != nil && st.Train(active).Branch == branch {
		p.Activate, p.Active = true, p.Child
		if p.Active == "" {
			for _, name := range st.TrainNames() {
				if t := st.Trains[name]; t.Status != state.TrainLanded && name != branch {
					p.Active = name
					break
				}
			}
		}
	}
	return p
}

// Pruned is the outcome of log retention.
type Pruned struct {
	Files      int
	Bytes      int64
	KeptTrains []string
}

func parseAt(at string) time.Time {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return time.Time{}
	}
	return t
}

// PruneLogs applies policy logs.keep_trains to dir (<state dir>/logs/go)
// after branch landed: the keep most recently started trains and every
// unlanded train are kept, and a file is removed only when it was last
// written before the oldest kept train started and its path names no
// unlanded unit and no kept train. Without any kept train start time
// nothing is removed.
func PruneLogs(dir string, st *state.State, branch string, keep int) (Pruned, error) {
	landed := func(t *state.Train) bool { return t.Status == state.TrainLanded || t.Branch == branch }
	trains := make([]*state.Train, 0, len(st.Trains))
	for _, name := range st.TrainNames() {
		trains = append(trains, st.Trains[name])
	}
	sort.SliceStable(trains, func(i, j int) bool { return trains[i].CreatedAt > trains[j].CreatedAt })
	var p Pruned
	var tokens []string
	var cutoff time.Time
	for i, t := range trains {
		if i >= keep && landed(t) {
			continue
		}
		p.KeptTrains = append(p.KeptTrains, t.Branch)
		tokens = append(tokens, t.Short())
		at := parseAt(t.CreatedAt)
		if at.IsZero() {
			return Pruned{KeptTrains: p.KeptTrains}, nil // cannot tell what is older
		}
		if cutoff.IsZero() || at.Before(cutoff) {
			cutoff = at
		}
	}
	sort.Strings(p.KeptTrains)
	if cutoff.IsZero() {
		return p, nil
	}
	for _, name := range st.UnitNames() {
		if st.Units[name].Status != state.UnitLanded {
			tokens = append(tokens, name)
		}
	}
	var dirs []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			if path != dir {
				dirs = append(dirs, path)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		if mentions(filepath.ToSlash(rel), tokens) {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		p.Files++
		p.Bytes += info.Size()
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		os.Remove(dirs[i]) // only succeeds when empty
	}
	return p, err
}

// mentions reports whether rel (a slash path) names one of tokens as a whole
// path element or a '-'-separated part of a file name, as log names do
// (unit-<unit>-<ts>.log, train-<slug>-<ts>.log, review-<unit>-r2-<ts>.log).
func mentions(rel string, tokens []string) bool {
	s := "/" + rel
	for _, t := range tokens {
		if t == "" {
			continue
		}
		for _, l := range []string{"/", "-"} {
			for _, r := range []string{"/", "-", "."} {
				if strings.Contains(s, l+t+r) {
					return true
				}
			}
		}
		if strings.HasSuffix(s, "/"+t) || strings.HasSuffix(s, "-"+t) {
			return true
		}
	}
	return false
}
