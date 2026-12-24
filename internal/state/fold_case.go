package state

import (
	"fmt"

	"github.com/nexu-io/gtrain/internal/model"
)

// Fold of case.admitted.

func init() {
	Register(model.TypeCaseAdmitted, foldCaseAdmitted)
}

func foldCaseAdmitted(s *State, ev model.Event) error {
	p, err := model.Decode[model.CaseAdmitted](ev)
	if err != nil {
		return err
	}
	if ev.Subject.Kind != model.KindCase {
		return fmt.Errorf("subject %s is not a case", ev.Subject)
	}
	id := ev.Subject.Name
	s.Cases[id] = append(s.Cases[id], CaseAdmission{Event: ev.ID, Seq: ev.Seq, At: pyAt(ev), Actor: ev.Actor, CaseAdmitted: p})
	return nil
}

// Admitted returns the latest admission of case id for the given hashes, or
// nil. The case counts as evidence only when the result has OK set.
func (s *State) Admitted(id, caseHash, harnessHash string) *CaseAdmission {
	list := s.Cases[id]
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].CaseHash == caseHash && list[i].HarnessHash == harnessHash {
			return &list[i]
		}
	}
	return nil
}
