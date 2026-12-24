package state

import (
	"fmt"

	"github.com/nexu-io/gtrain/internal/model"
)

// Folds of override.recorded and budget.exhausted. stable contract.

func init() {
	Register(model.TypeOverrideRecorded, foldOverrideRecorded)
	Register(model.TypeBudgetExhausted, foldBudgetExhausted)
}

func foldOverrideRecorded(s *State, ev model.Event) error {
	p, err := model.Decode[model.OverrideRecorded](ev)
	if err != nil {
		return err
	}
	if p.Reason == "" || person(ev.Actor) == "" {
		return fmt.Errorf("an override needs an identity and a reason")
	}
	s.Overrides = append(s.Overrides, Override{
		ID: ev.ID, Seq: ev.Seq, At: pyAt(ev), Actor: ev.Actor, Subject: ev.Subject, Content: ev.Content,
		Gate: p.Gate, Result: p.Result, Reason: p.Reason, Verdict: p.Verdict,
	})
	switch ev.Subject.Kind {
	case model.KindTrain, model.KindContract:
		if t := s.Train(ev.Subject.Name); t != nil {
			t.Overrides = append(t.Overrides, ev.ID)
		}
	case model.KindUnit:
		if u := s.Units[ev.Subject.Name]; u != nil {
			u.Overrides = append(u.Overrides, ev.ID)
		}
	}
	return nil
}

func foldBudgetExhausted(s *State, ev model.Event) error {
	p, err := model.Decode[model.BudgetExhausted](ev)
	if err != nil {
		return err
	}
	set := func(m *map[string]string) {
		if *m == nil {
			*m = map[string]string{}
		}
		(*m)[p.Kind] = ev.ID
	}
	switch ev.Subject.Kind {
	case model.KindTrain:
		t, err := s.trainOf(ev)
		if err != nil {
			return err
		}
		set(&t.Exhausted)
	case model.KindUnit:
		u, err := s.unitOf(ev)
		if err != nil {
			return err
		}
		set(&u.Exhausted)
	default:
		return fmt.Errorf("budget on %s", ev.Subject)
	}
	if s.Budgets == nil { // the payload, for the judge
		s.Budgets = map[string]*Budget{}
	}
	s.Budgets[ev.ID] = &Budget{Event: ev.ID, Seq: ev.Seq, At: pyAt(ev), Subject: ev.Subject, BudgetExhausted: p}
	return nil
}

// OverridesFor returns the overrides recorded on subj, in log order.
func (s *State) OverridesFor(subj model.Subject) []Override {
	var out []Override
	for _, o := range s.Overrides {
		if o.Subject == subj {
			out = append(out, o)
		}
	}
	return out
}
