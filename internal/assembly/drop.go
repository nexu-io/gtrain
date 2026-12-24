package assembly

import (
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
)

// DropOptions are the arguments of `drop <unit>`.
type DropOptions struct {
	Train      string // resolved train branch
	Unit       string
	Restore    bool // --restore-worktree
	Cascade    bool // also evict the boarded units built on it
	IgnoreDeps bool // evict only this unit even if others were built on it
}

// Drop: evict a boarded unit (and with
// Cascade its dependents) by replaying the rest of the train on its floor.
func (e *Env) Drop(o DropOptions) error {
	st, err := e.State()
	if err != nil {
		return err
	}
	t, err := e.train(st, o.Train)
	if err != nil {
		return err
	}
	if !t.HasUnit(o.Unit) {
		return Failf("unit '%s' is not aboard %s", o.Unit, t.Branch)
	}
	// Entries boarded before positional deps were recorded get them
	// narrowed now, so position alone does not drag them out.
	units := append([]model.TrainUnit(nil), t.Units...)
	changed := false
	for i := range units {
		en := &units[i]
		if en.DepsPosition != nil || len(en.DependsOn) == 0 {
			continue
		}
		if n := Narrow(e.git(), t, en.DepsNamed, nil, en.DependsOn, en.ForkPoint, en.SourceHead); n != nil {
			en.DependsOn, en.DepsPosition = n.DependsOn, n.DepsPosition
			changed = true
		}
	}
	if changed {
		ev := model.MustNew(model.TrainSubject(t.Branch), model.TrainUpdated{Reason: "narrowed", Units: &units})
		if _, err := e.Commit(ev); err != nil {
			return err
		}
		if st, err = e.State(); err != nil {
			return err
		}
		t = st.Train(t.Branch)
	}

	dependents, closure := Dependents(t.Units, o.Unit)
	if len(dependents) > 0 && !o.Cascade && !o.IgnoreDeps {
		return Failf("boarded unit(s) %s were built on top of '%s'. Pass --cascade to evict them together, or --ignore-deps to keep them aboard.",
			strings.Join(dependents, ", "), o.Unit)
	}
	evict := map[string]bool{o.Unit: true}
	if o.Cascade {
		evict = closure
	}
	hits := func(list []string) bool {
		for _, d := range list {
			if evict[d] {
				return true
			}
		}
		return false
	}

	var notes []string
	var above []string
	for _, u := range t.Units {
		if evict[u.Name] {
			continue
		}
		for _, d := range u.DepsPosition {
			if evict[d] && !contains(u.DependsOn, d) {
				above = append(above, u.Name)
				break
			}
		}
	}
	sort.Strings(above)
	if len(above) > 0 {
		notes = append(notes, strings.Join(above, ", ")+" stay aboard: written with what was evicted underneath, but editing none of it. "+
			"If one of them calls into it, the train check fails and `"+e.Prog+" bisect` names the unit.")
	}
	var openDeps []string
	for _, name := range st.UnitNames() {
		if u := st.Units[name]; u.Status == "open" && hits(u.DependsOn) {
			openDeps = append(openDeps, name)
		}
	}
	if len(openDeps) > 0 {
		notes = append(notes, "open unit(s) "+strings.Join(openDeps, ", ")+" were built on top of what was evicted; `"+e.Prog+" board` refuses them until it is back aboard.")
	}
	var children []string
	for _, name := range st.TrainNames() {
		if c := st.Trains[name]; c.ParentTrain == t.Branch && c.Status != "landed" {
			children = append(children, c.Branch)
		}
	}
	if len(children) > 0 {
		notes = append(notes, "stacked train(s) "+strings.Join(children, ", ")+" are replayed onto the new tip before their next check (or now: `"+e.Prog+" restack <train>`)")
	}
	for _, name := range children {
		c := st.Trains[name]
		var riding []string
		for _, u := range c.Units {
			if hits(u.DependsOn) {
				riding = append(riding, u.Name)
			}
		}
		sort.Strings(riding)
		if len(riding) > 0 {
			notes = append(notes, c.Branch+" carries "+strings.Join(riding, ", ")+", built on what was evicted: drop them there too (`"+
				e.Prog+" drop <unit> --train "+shortTrain(c.Branch)+"`)")
		}
	}

	fin := model.ReplayFinish{Op: "drop", RestoreWorktree: o.Restore, Notes: notes}
	var remaining []model.TrainUnit
	for _, u := range t.Units {
		if evict[u.Name] {
			fin.Evicted = append(fin.Evicted, model.ReplayEvicted{Name: u.Name, SourceHead: u.SourceHead})
		} else {
			remaining = append(remaining, u)
		}
	}
	return e.startReplay(st, t, t.BaseSHA, remaining, fin)
}
