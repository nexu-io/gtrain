package rules

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// Lifecycle rules. Rule-set version 1.
//
// Derived events (registered, replayed by `replay --rules`):
//   - attempts-budget: a unit that starts its last allowed worker run
//     (budgets.attempts_per_unit; attempts count when they start) gets
//     budget.exhausted{attempts}; it waits for a person from then on.
//
// Limits (pure, versioned predicates; the command that opens a train or
// boards a unit calls them before it acts and refuses with the first
// reason; replay can re-run them with another version):
//   - StartLimits (start): stack-on-sealed, stack-depth, one-collecting.
//   - UnsealLimits (unseal): one-collecting.
//   - BoardLimits (board): fix-only, ride-alone, train-capacity.

// Rule ids.
const (
	RuleAttemptsBudget = "attempts-budget"

	LimitStackOnSealed = "stack-on-sealed" // stack only on a sealed (or landed) train
	LimitStackDepth    = "stack-depth"     // at most MaxStackDepth unlanded trains in a stack
	LimitOneCollecting = "one-collecting"  // one train collects units at a time
	LimitFixOnly       = "fix-only"        // a sealed train takes only --fix boards and drops
	LimitWindowClosed  = "window-closed"   // a train past its scheduled seal_at takes no new non-fix units
	LimitRideAlone     = "ride-alone"      // a unit touching sensitive paths rides alone
	LimitCapacity      = "train-capacity"  // units per train, halved after failing train checks
)

// MaxStackDepth is the default cap on unlanded trains in a stack (0 = unlimited).
// A repository may set schedule.max_stack_depth > 0 in .train/policy to cap it.
const MaxStackDepth = 0

func init() {
	Register(Rule{ID: RuleAttemptsBudget, Since: 1, Derive: deriveAttemptsBudget})
}

// deriveAttemptsBudget: when a unit starts its last allowed worker run
// (budgets.attempts_per_unit), the budget is exhausted (once): whatever
// that run delivers, further work on the unit waits for a person.
func deriveAttemptsBudget(ev model.Event, st *state.State, pol *policy.Policy) []model.Event {
	if ev.Type != model.TypeUnitRunStarted || ev.Subject.Kind != model.KindUnit {
		return nil
	}
	u := st.Units[ev.Subject.Name]
	limit := pol.Budgets.AttemptsPerUnit
	if u == nil || limit <= 0 || u.Attempts < limit || u.Exhausted[model.BudgetAttempts] != "" {
		return nil
	}
	d, err := model.New(ev.Subject, model.BudgetExhausted{
		Kind: model.BudgetAttempts, Limit: limit, Used: u.Attempts, Owner: identified(ev.Actor),
		Note: fmt.Sprintf("worker attempt %d of %d started; further work on the unit waits for a person", u.Attempts, limit),
	})
	if err != nil {
		return nil
	}
	return []model.Event{d}
}

// identified is the actor as an owner: "" when nobody said who they are.
func identified(actor string) string {
	switch actor {
	case model.ActorUnidentified, model.ActorSystem, model.ActorImport:
		return ""
	}
	return actor
}

// Limit is one lifecycle limit a command would go past.
type Limit struct {
	Rule   string `json:"rule"`
	Reason string `json:"reason"`
}

// LimitIDs returns the rule ids of limits.
func LimitIDs(limits []Limit) []string {
	out := make([]string, len(limits))
	for i, l := range limits {
		out[i] = l.Rule
	}
	return out
}

type limitRule[T any] struct {
	id           string
	since, until int
	check        func(T) string // the refusal, or "" when the limit holds
}

func applyLimits[T any](version int, rules []limitRule[T], in T) []Limit {
	var out []Limit
	for _, r := range rules {
		if r.since > version || (r.until != 0 && version >= r.until) {
			continue
		}
		if why := r.check(in); why != "" {
			out = append(out, Limit{Rule: r.id, Reason: why})
		}
	}
	return out
}

// Collecting returns the trains that still take new units — neither closed
// (landed/retired) nor sealed — sorted by branch.
func Collecting(st *state.State) []*state.Train {
	var out []*state.Train
	for _, name := range st.TrainNames() {
		if t := st.Trains[name]; !t.Closed() && !t.Sealed() {
			out = append(out, t)
		}
	}
	return out
}

// StackChain returns t followed by the unclosed trains it is stacked on,
// nearest first.
func StackChain(st *state.State, t *state.Train) []*state.Train {
	chain, seen := []*state.Train{t}, map[string]bool{t.Branch: true}
	for cur := t; cur.ParentTrain != ""; {
		parent := st.Trains[cur.ParentTrain]
		if parent == nil || parent.Closed() || seen[parent.Branch] {
			break
		}
		chain = append(chain, parent)
		seen[parent.Branch] = true
		cur = parent
	}
	return chain
}

func short(branch string) string { return strings.TrimPrefix(branch, "train/") }

// StartInput is what `start` decides on.
type StartInput struct {
	State  *state.State
	Policy *policy.Policy // optional; schedule.max_stack_depth overrides MaxStackDepth
	Branch string         // the train to start
	Parent *state.Train   // --stack parent; nil when not stacking
	Prog   string         // program name for the remedies in the reasons
}

func (in StartInput) maxStackDepth() int {
	if in.Policy != nil {
		return in.Policy.Schedule.MaxStackDepth
	}
	return MaxStackDepth
}

var startLimits = []limitRule[StartInput]{
	{id: LimitStackOnSealed, since: 1, check: func(in StartInput) string {
		p := in.Parent
		if p == nil || p.Closed() || p.Sealed() {
			return ""
		}
		return fmt.Sprintf("%s is still collecting units, so a train stacked on it would have to follow every change to it. "+
			"Board onto %s instead, or seal it (`%s seal %s`) and stack on the sealed train. Pass --force --reason \"<why>\" to stack anyway.",
			p.Branch, p.Branch, in.Prog, short(p.Branch))
	}},
	{id: LimitStackDepth, since: 1, check: func(in StartInput) string {
		limit := in.maxStackDepth()
		if in.Parent == nil || limit <= 0 {
			return ""
		}
		chain := StackChain(in.State, in.Parent)
		if len(chain)+1 <= limit {
			return ""
		}
		below := chain[len(chain)-1].Branch
		return fmt.Sprintf("%s is already at stack depth %d (root unlanded %s); policy schedule.max_stack_depth caps the stack at %d. "+
			"Land %s first, or keep finished units open until then. Pass --force --reason \"<why>\" to stack anyway.",
			in.Parent.Branch, len(chain), below, limit, below)
	}},
	{id: LimitOneCollecting, since: 1, check: func(in StartInput) string {
		others := Collecting(in.State)
		if len(others) == 0 {
			return ""
		}
		return fmt.Sprintf("%s is still collecting units; one shared rolling train collects at a time. "+
			"Board onto it (`%s board <unit> --train %s`), or seal it (`%s seal %s`) and start %s with `--stack` on it. "+
			"Do not open a separate feature train for normal work; for an emergency parallel train, pass --force --reason \"<why>\".",
			branches(others), in.Prog, short(others[0].Branch), in.Prog, short(others[0].Branch), in.Branch)
	}},
}

// StartLimits returns the limits starting in.Branch would go past, in the
// order the legacy writer checked them.
func StartLimits(version int, in StartInput) []Limit { return applyLimits(version, startLimits, in) }

// UnsealInput is what `unseal` decides on.
type UnsealInput struct {
	State *state.State
	Train *state.Train
	Prog  string
}

var unsealLimits = []limitRule[UnsealInput]{
	{id: LimitOneCollecting, since: 1, check: func(in UnsealInput) string {
		others := Collecting(in.State)
		if len(others) == 0 {
			return ""
		}
		return fmt.Sprintf("%s is collecting units; one train collects at a time. "+
			"Board fixes onto %s with `%s board <unit> --fix` instead, or pass --force.", branches(others), in.Train.Branch, in.Prog)
	}},
}

// UnsealLimits returns the limits reopening in.Train would go past.
func UnsealLimits(version int, in UnsealInput) []Limit { return applyLimits(version, unsealLimits, in) }

// BoardInput is what boarding one unit onto a train decides on.
type BoardInput struct {
	State  *state.State
	Policy *policy.Policy
	Train  *state.Train
	Unit   string
	Files  []string // paths the unit changes (diff fork...head)
	Fix    bool     // board --fix
	// Aboard are units boarded earlier in the same command and not yet in
	// Train.Units (board validates every unit before it touches git).
	Aboard []model.TrainUnit
	Now    time.Time // clock for timed window checks; zero skips window-closed
	Prog   string
}

func (in BoardInput) aboard() []model.TrainUnit {
	return append(append([]model.TrainUnit(nil), in.Train.Units...), in.Aboard...)
}

var boardLimits = []limitRule[BoardInput]{
	{id: LimitFixOnly, since: 1, check: func(in BoardInput) string {
		if !in.Train.Sealed() || in.Fix {
			return ""
		}
		where := fmt.Sprintf("start the next train with `%s start <name> --stack %s`", in.Prog, short(in.Train.Branch))
		if others := Collecting(in.State); len(others) > 0 {
			where = fmt.Sprintf("board it onto %s (`--train %s`)", others[0].Branch, short(others[0].Branch))
		}
		return fmt.Sprintf("%s is sealed: it only takes fixes and drops. If this unit fixes what is on it, pass --fix; otherwise %s.", in.Train.Branch, where)
	}},
	{id: LimitWindowClosed, since: 1, check: func(in BoardInput) string {
		if in.Fix || in.Now.IsZero() || !in.Train.WindowExpired(in.Now) {
			return ""
		}
		sealAt, _ := in.Train.SealTime()
		return fmt.Sprintf("%s collecting window closed at %s. Seal it (`%s seal %s`) and board onto the next train (`%s start --stack %s`), or run `%s board %s` without --train to auto-rollover.",
			in.Train.Branch, sealAt.Format("15:04"), in.Prog, short(in.Train.Branch), in.Prog, short(in.Train.Branch), in.Prog, in.Unit)
	}},
	{id: LimitRideAlone, since: 1, check: func(in BoardInput) string {
		s := in.Policy.Sensitive
		if !s.RideAlone || len(s.Paths) == 0 {
			return ""
		}
		aboard := in.aboard()
		if hits := SensitiveFiles(s, in.Files); len(hits) > 0 && len(aboard) > 0 {
			return fmt.Sprintf("unit '%s' touches sensitive paths (%s) and rides alone, but %s already carries %d unit(s). "+
				"Seal %s and board it onto a train of its own (`%s start <name> --stack %s`).",
				in.Unit, sample(hits), in.Train.Branch, len(aboard), short(in.Train.Branch), in.Prog, short(in.Train.Branch))
		}
		for _, e := range aboard {
			if len(SensitiveFiles(s, e.Files)) > 0 {
				return fmt.Sprintf("%s carries '%s', which touches sensitive paths and rides alone; board '%s' onto another train.",
					in.Train.Branch, e.Name, in.Unit)
			}
		}
		return ""
	}},
	{id: LimitCapacity, since: 1, check: func(in BoardInput) string {
		if in.Fix && in.Train.Sealed() {
			return "" // a fix repairs a full train; it never waits for room
		}
		c := in.Policy.Budgets.TrainCapacity
		outcomes := TrainCheckOutcomes(in.State)
		limit, failed := c.Effective(outcomes)
		n := len(in.aboard())
		if n < limit {
			return ""
		}
		why := ""
		if limit < c.Max {
			why = fmt.Sprintf(", halved because %d of the last %d train checks failed", failed, min(len(outcomes), c.HalveWhen.Window))
		}
		return fmt.Sprintf("%s is full: it carries %d unit(s) and takes at most %d%s (budgets.train_capacity). "+
			"Seal it (`%s seal %s`) and board onto the next train (`%s start <name> --stack %s`).",
			in.Train.Branch, n, limit, why, in.Prog, short(in.Train.Branch), in.Prog, short(in.Train.Branch))
	}},
}

// BoardLimits returns the limits boarding in.Unit onto in.Train would go
// past, fix-only first, then ride-alone and capacity.
func BoardLimits(version int, in BoardInput) []Limit { return applyLimits(version, boardLimits, in) }

// TrainCheckOutcomes returns the outcome of every train-level check in log
// order (true = passed): the input of the capacity budget.
func TrainCheckOutcomes(st *state.State) []bool {
	checks := append([]state.TrainCheck(nil), st.TrainChecks...)
	sort.SliceStable(checks, func(i, j int) bool { return checks[i].Seq < checks[j].Seq })
	out := make([]bool, len(checks))
	for i, c := range checks {
		out[i] = c.OK
	}
	return out
}

// TrainSealThreshold returns the active unit count at which a collecting train
// is considered full and auto-seals for dispatch: the smaller positive bound of
// policy.schedule.seal_at_units and policy.budgets.train_capacity.Effective.
func TrainSealThreshold(st *state.State, pol *policy.Policy) int {
	if pol == nil {
		pol = policy.Default()
	}
	capLimit, _ := pol.Budgets.TrainCapacity.Effective(TrainCheckOutcomes(st))
	return pol.Schedule.EffectiveSealAtUnits(capLimit)
}

// SensitiveFiles returns the files matching the sensitive paths.
func SensitiveFiles(s policy.Sensitive, files []string) []string {
	var out []string
	for _, f := range files {
		if policy.MatchAny(s.Paths, f) {
			out = append(out, f)
		}
	}
	return out
}

func branches(ts []*state.Train) string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = t.Branch
	}
	return strings.Join(names, ", ")
}

func sample(files []string) string {
	if len(files) > 3 {
		return strings.Join(files[:3], ", ") + ", ..."
	}
	return strings.Join(files, ", ")
}
