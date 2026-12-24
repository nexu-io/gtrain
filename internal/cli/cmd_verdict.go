package cli

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/admission"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

//

func init() {
	register(Command{
		Name:     "verdict",
		Group:    GroupVerdict,
		Summary:  "print the PASS/FAIL/UNKNOWN verdict, missing evidence and remedies",
		ReadOnly: true,
		Spec: Spec{
			Flags: []Flag{
				{Name: "gate", Kind: Value, Choices: []string{"unit", "board", "train", "dispatch", "merge"},
					Help: "gate to judge (default: board for an open unit, unit otherwise; dispatch, merge or train by the train's status)"},
				{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "the train (default: TRAIN_NAME, then the active train); for a unit, the train it would board"},
				{Name: "all", Kind: Bool, Help: "judge the board gate of every open unit: one line each with its phase, first blocker and next command"},
			},
			Positionals: []Positional{{Name: "object", Nargs: Opt,
				Help: "unit or train to judge, optionally as unit:<name> or train:<name> (default: the unit of this worktree, else the train)"}},
		},
		Run: runVerdict,
	})
}

func runVerdict(c *Ctx) error {
	st, err := c.State()
	if err != nil {
		return err
	}
	if c.Args.Bool("all") {
		if c.Args.String("object") != "" || c.Args.String("gate") != "" {
			return Usagef("--all judges the board gate of every open unit; it takes no object or --gate")
		}
		return runVerdictAll(c, st)
	}
	subj, err := verdictSubject(c, st)
	if err != nil {
		return err
	}
	gate, err := verdictGate(c, st, subj)
	if err != nil {
		return err
	}
	v := judgeOne(c, st, verdictPolicy(c), gate, subj)
	if c.JSON {
		if err := c.PrintJSON(v); err != nil {
			return err
		}
	} else {
		c.Printf("%s", v.Text())
	}
	return Exit(v.ExitCode())
}

// verdictPolicy: the gates judge with the policy committed at the trunk
// (Input reads it at the merge base), so a broken working-tree policy only
// costs its local settings (the forge among them): a warning, not an abort.
func verdictPolicy(c *Ctx) *policy.Policy {
	pol, err := c.Policy()
	if err != nil {
		c.Eprintf("  warning: %v; judging with the committed trunk policy\n", err)
		pol = policy.Default()
	}
	return pol
}

// judgeOne gathers the evidence for gate on subj and asks the judge.
// Evidence that cannot be gathered is missing evidence: UNKNOWN, in the
// verdict's own shape.
func judgeOne(c *Ctx, st *state.State, pol *policy.Policy, gate judge.Gate, subj model.Subject) judge.Verdict {
	var f forge.Forge
	if gate == judge.GateDispatch || gate == judge.GateMerge {
		f, _ = c.Forge() // unavailable forge → forge facts unknown → UNKNOWN
	}
	explicit := ""
	if subj.Kind == model.KindUnit {
		explicit = c.Args.String("train")
		if u := st.Units[subj.Name]; explicit == "" && u.Status == state.UnitOpen && u.TargetTrain == "" {
			explicit = c.Session
		}
	}
	in, err := admission.Input(c.Context, admission.Deps{
		State: st, Receipts: c.Ledger.Receipts(), Policy: pol, Git: c.Git(), Forge: f, Plan: c.Plan, Prog: c.Prog, Train: explicit,
	}, gate, subj)
	if err != nil {
		return judge.Verdict{Gate: gate, Subject: subj, Result: model.UNKNOWN, Phase: judge.PhaseUnknown,
			Items: []judge.Item{{Kind: judge.ItemSubject, Name: subj.Name, Result: model.UNKNOWN, Note: "cannot gather the evidence: " + err.Error(),
				Remedy: []string{c.Remedy("status")}}},
			Remedy: []string{c.Remedy("status")}}
	}
	return c.Judge.Evaluate(in)
}

// verdictWorkers bounds the units judged at once: each one exports its
// head and plans it, which is git and disk bound.
const verdictWorkers = 4

// runVerdictAll judges the board gate of every open unit, in name order,
// and prints one line per unit (or, with --json, every verdict). It reads
// only, like verdict, and always exits 0: the answer is the list.
func runVerdictAll(c *Ctx, st *state.State) error {
	var names []string
	for name, u := range st.Units {
		if u.Status == state.UnitOpen {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	pol := verdictPolicy(c)
	out := make([]judge.Verdict, len(names))
	var wg sync.WaitGroup
	sem := make(chan struct{}, verdictWorkers)
	for i, name := range names {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			out[i] = judgeOne(c, st, pol, judge.GateBoard, model.UnitSubject(name))
		}()
	}
	wg.Wait()
	if c.JSON {
		return c.PrintJSON(out)
	}
	if len(out) == 0 {
		c.Printf("no open units\n")
		return nil
	}
	var wp, wn int
	for _, v := range out {
		wp, wn = max(wp, len(v.Phase)), max(wn, len(v.Subject.Name))
	}
	for _, v := range out {
		it, blocked := v.PhaseItem()
		what := ""
		if blocked {
			what = it.Kind + " " + it.Name
			if it.Note != "" {
				what += ": " + it.Note
			}
		}
		line := fmt.Sprintf("%-*s  %-7s  %-*s  %s", wp, v.Phase, v.Result, wn, v.Subject.Name, what)
		c.Printf("%s\n", strings.TrimRight(line, " "))
		switch {
		case !blocked:
		case len(it.Remedy) > 0:
			c.Printf("%*s  -> %s\n", wp, "", it.Remedy[0])
		case it.Log != "":
			c.Printf("%*s  -> fix it: %s\n", wp, "", it.Log)
		}
	}
	return nil
}

// verdictSubject resolves the object: unit:<name> or train:<name>, a bare
// name (a unit or a train, never both), or the unit of this worktree, else
// the train.
func verdictSubject(c *Ctx, st *state.State) (model.Subject, error) {
	obj := c.Args.String("object")
	if obj == "" {
		if u := c.UnitHere(st); u != nil {
			return model.UnitSubject(u.Name), nil
		}
		t, err := c.ResolveTrain(st, c.Args.String("train"))
		if err != nil {
			return model.Subject{}, err
		}
		return model.TrainSubject(t.Branch), nil
	}
	if name, ok := strings.CutPrefix(obj, "unit:"); ok {
		if st.Units[name] == nil {
			return model.Subject{}, Failf("unit '%s' not found in state", name)
		}
		return model.UnitSubject(name), nil
	}
	if name, ok := strings.CutPrefix(obj, "train:"); ok {
		t, err := c.ResolveTrain(st, name)
		if err != nil {
			return model.Subject{}, err
		}
		return model.TrainSubject(t.Branch), nil
	}
	u, t := st.Units[obj], st.Train(obj)
	switch {
	case u != nil && t != nil:
		return model.Subject{}, Usagef("'%s' names both a unit and a train; write unit:%s or train:%s", obj, obj, obj)
	case u != nil:
		return model.UnitSubject(obj), nil
	case t != nil:
		return model.TrainSubject(t.Branch), nil
	}
	return model.Subject{}, Failf("no unit or train named '%s'", obj)
}

// verdictGate is --gate, or the gate the subject faces next.
func verdictGate(c *Ctx, st *state.State, subj model.Subject) (judge.Gate, error) {
	g := judge.Gate(c.Args.String("gate"))
	unitGate := g == judge.GateUnit || g == judge.GateBoard
	if subj.Kind == model.KindUnit {
		if g == "" {
			if st.Units[subj.Name].Status == state.UnitOpen {
				return judge.GateBoard, nil
			}
			return judge.GateUnit, nil
		}
		if !unitGate {
			return "", Usagef("--gate %s judges a train, and %s is a unit", g, subj.Name)
		}
		return g, nil
	}
	if g == "" {
		switch st.Train(subj.Name).Status {
		case state.TrainAssembling:
			return judge.GateDispatch, nil
		case state.TrainDispatched:
			return judge.GateMerge, nil
		}
		return judge.GateTrain, nil
	}
	if unitGate {
		return "", Usagef("--gate %s judges a unit, and %s is a train", g, subj.Name)
	}
	return g, nil
}
