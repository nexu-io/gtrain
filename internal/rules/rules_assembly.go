package rules

import (
	"fmt"
	"regexp"
	"strconv"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Assembly rules.

// RuleStaleStacked marks the trains stacked on a train whose tip moved:
// a unit boarded on it, it was replayed (drop, restack), or it landed. The
// stacked train is not replayed here; it catches up right before its next
// train check, coupling or dispatch (assembly.RefreshStale).
const RuleStaleStacked = "stale-stacked"

func init() {
	Register(Rule{ID: RuleStaleStacked, Since: Current, Derive: deriveStale})
}

var behindRe = regexp.MustCompile(`^(\d+) commit\(s\) behind (.+)$`)

func deriveStale(ev model.Event, st *state.State, _ *policy.Policy) []model.Event {
	var parent string
	var reason func(cur string) string
	switch ev.Type {
	case model.TypeUnitBoarded:
		p, err := model.Decode[model.UnitBoarded](ev)
		if err != nil || len(p.Entry.TrainSHAs) == 0 {
			return nil
		}
		t := st.Train(p.Train)
		if t == nil {
			return nil
		}
		parent = t.Branch
		n := len(p.Entry.TrainSHAs)
		reason = func(cur string) string {
			if cur == "" {
				return fmt.Sprintf("%d commit(s) behind %s", n, parent)
			}
			if m := behindRe.FindStringSubmatch(cur); m != nil && m[2] == parent {
				k, _ := strconv.Atoi(m[1])
				return fmt.Sprintf("%d commit(s) behind %s", k+n, parent)
			}
			return cur // already rewritten or landed
		}
	case model.TypeTrainRestacked, model.TypeTrainLanded:
		t := st.Train(ev.Subject.Name)
		if ev.Subject.Kind != model.KindTrain || t == nil {
			return nil
		}
		parent = t.Branch
		what := parent + " was rewritten"
		if ev.Type == model.TypeTrainLanded {
			what = parent + " landed"
		}
		reason = func(string) string { return what }
	default:
		return nil
	}
	var out []model.Event
	for _, name := range st.TrainNames() {
		c := st.Trains[name]
		if c.ParentTrain != parent || c.Status == state.TrainLanded || c.Owner == state.OwnerPython {
			continue
		}
		if r := reason(c.StaleReason); r != c.StaleReason {
			out = append(out, model.MustNew(model.TrainSubject(c.Branch), model.TrainStale{Reason: r}))
		}
	}
	return out
}
