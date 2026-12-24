package assembly

import (
	"errors"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// Dependency rules. A named dependency (`spawn --on`) is a
// dependency. A positional one (a unit boarded below the fork point) is only
// a candidate: a trial merge onto the train floor without those units keeps
// the ones whose files the change actually edits.

// Floor is the top of a train's floor: the contract (sync merge plus
// contract commits) or the base.
func Floor(t *state.Train) string {
	if t.ContractSHA != "" {
		return t.ContractSHA
	}
	return t.BaseSHA
}

// InferPositional: the units boarded on t
// whose train commits are already below forkSHA.
func InferPositional(g *gitx.Git, t *state.Train, forkSHA string) []string {
	below, err := g.RevList(Floor(t) + ".." + forkSHA)
	if err != nil {
		return []string{}
	}
	set := map[string]bool{}
	for _, s := range below {
		set[s] = true
	}
	out := []string{}
	for _, u := range t.Units {
		for _, s := range u.TrainSHAs {
			if set[s] {
				out = append(out, u.Name)
				break
			}
		}
	}
	return out
}

// TrialMerge: merging the change fork..head onto
// floor (the train without the candidate units) in one step shows the files
// where it edits what a candidate wrote. It returns the candidates owning
// such a file and the conflicted files; ok is false when it cannot tell
// (floor not below the fork, merge-tree failing, or no owner found). A
// change that only calls into another unit's code merges cleanly and is not
// found here.
func TrialMerge(g *gitx.Git, floor, forkPoint, head string, candidates map[string][]string) (owners, conflicted []string, ok bool) {
	if len(candidates) == 0 {
		return []string{}, []string{}, true
	}
	if anc, err := g.IsAncestor(floor, forkPoint); err != nil || !anc {
		return nil, nil, false
	}
	_, err := g.Run("merge-tree", "--write-tree", "--name-only", "--no-messages", "--merge-base="+forkPoint, floor, head)
	if err == nil {
		return []string{}, []string{}, true
	}
	var ge *gitx.Error
	if gitx.ExitCode(err) != 1 || !errors.As(err, &ge) {
		return nil, nil, false
	}
	lines := strings.Split(ge.Stdout, "\n")
	files := map[string]bool{}
	for _, l := range lines[1:] {
		if l = strings.TrimSpace(l); l != "" {
			conflicted = append(conflicted, l)
			files[l] = true
		}
	}
	keys := make([]string, 0, len(candidates))
	for k := range candidates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, name := range keys {
		for _, f := range candidates[name] {
			if files[f] {
				owners = append(owners, name)
				break
			}
		}
	}
	if len(owners) == 0 {
		return nil, nil, false
	}
	return owners, conflicted, true
}

// Narrowed is the outcome of narrowing one record's positional deps.
type Narrowed struct {
	DependsOn    []string // named + kept positional
	DepsPosition []string // the full positional list
	Kept         []string
	Dropped      []string
}

// Narrow filters dependencies for a unit or a boarded entry: positional is nil
// when it was never computed (then it is depends_on minus named). It
// returns nil when there is nothing to narrow or the trial merge cannot
// tell. Positional deps not boarded on t are always kept.
func Narrow(g *gitx.Git, t *state.Train, named, positional, dependsOn []string, forkPoint, head string) *Narrowed {
	if positional == nil {
		positional = []string{}
		for _, d := range dependsOn {
			if !contains(named, d) {
				positional = append(positional, d)
			}
		}
	}
	if len(positional) == 0 {
		return nil
	}
	files := map[string][]string{}
	for _, e := range t.Units {
		files[e.Name] = e.Files
	}
	known := map[string][]string{}
	for _, d := range positional {
		if f, ok := files[d]; ok {
			known[d] = f
		}
	}
	owners, _, ok := TrialMerge(g, Floor(t), forkPoint, head, known)
	if !ok {
		return nil
	}
	n := &Narrowed{DepsPosition: append([]string{}, positional...), Kept: []string{}, Dropped: []string{}}
	for _, d := range positional {
		if _, isKnown := known[d]; contains(owners, d) || !isKnown {
			n.Kept = append(n.Kept, d)
		} else {
			n.Dropped = append(n.Dropped, d)
		}
	}
	n.DependsOn = append([]string{}, named...)
	for _, d := range n.Kept {
		if !contains(named, d) {
			n.DependsOn = append(n.DependsOn, d)
		}
	}
	return n
}

// Dependents returns the boarded units that depend on name, directly or
// through each other, in train order (name excluded), and the closure set
// including name.
func Dependents(units []model.TrainUnit, name string) ([]string, map[string]bool) {
	closure := map[string]bool{name: true}
	for grew := true; grew; {
		grew = false
		for _, u := range units {
			if closure[u.Name] {
				continue
			}
			for _, d := range u.DependsOn {
				if closure[d] {
					closure[u.Name] = true
					grew = true
					break
				}
			}
		}
	}
	var deps []string
	for _, u := range units {
		if closure[u.Name] && u.Name != name {
			deps = append(deps, u.Name)
		}
	}
	return deps, closure
}
