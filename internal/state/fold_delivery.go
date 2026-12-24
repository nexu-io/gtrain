package state

import (
	"github.com/nexu-io/gtrain/internal/model"
)

// Folds of dispatch, forge observation, merge and land events.

func init() {
	Register(model.TypeTrainDispatched, foldTrainDispatched)
	Register(model.TypePRReady, foldPRReady)
	Register(model.TypePRMerged, foldPRMerged)
	Register(model.TypeCIObserved, foldCIObserved)
	Register(model.TypeHumanConfirmed, foldHumanConfirmed)
	Register(model.TypeTrainLanded, foldTrainLanded)
	Register(model.TypeUnitLanded, foldUnitLanded)
	Register(model.TypeLogsPruned, foldLogsPruned)
	Register(model.TypeReleaseTagged, foldReleaseTagged)
}

func foldTrainDispatched(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainDispatched](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.Status = TrainDispatched
	t.PR = p.PR
	t.Squash = p.Squash
	if !t.Sealed() { // dispatch seals
		t.SealedAt, t.SealedBy, t.SealReason = pyAt(ev), person(ev.Actor), "dispatch"
	}
	return nil
}

func foldPRReady(s *State, ev model.Event) error {
	if _, err := model.Decode[model.PRReady](ev); err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.PR.Draft = false
	return nil
}

func foldPRMerged(s *State, ev model.Event) error {
	p, err := model.Decode[model.PRMerged](ev)
	if err != nil || p.Commit == "" {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	if t.Squash != nil {
		for i, step := range t.Squash.Steps {
			if step.Number == p.Number && step.Head == p.Head {
				t.Squash.Steps[i].Merged = p.Commit
				t.Squash.Steps[i].Queued = false
				break
			}
		}
	}
	return nil
}

func foldCIObserved(s *State, ev model.Event) error {
	p, err := model.Decode[model.CIObserved](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.CI = &CIState{Event: ev.ID, Seq: ev.Seq, At: pyAt(ev), CIObserved: p}
	return nil
}

func foldHumanConfirmed(s *State, ev model.Event) error {
	p, err := model.Decode[model.HumanConfirmed](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.HumanConfirmed = append(t.HumanConfirmed, HumanConfirmation{Event: ev.ID, Seq: ev.Seq, At: pyAt(ev), Actor: ev.Actor, HumanConfirmed: p})
	return nil
}

func landUnit(u *Unit) {
	goUnit(u)
	u.Status = UnitLanded
	u.Notes = nil
}

func foldTrainLanded(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainLanded](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.Status, t.LandedAt = TrainLanded, pyAt(ev)
	if p.Shipped != "" {
		t.Shipped = p.Shipped
	}
	for _, name := range p.Units {
		if u := s.Units[name]; u != nil {
			landUnit(u)
		}
	}
	if p.Activate {
		s.ActiveTrain = p.ActiveTrain
	}
	return nil
}

func foldUnitLanded(s *State, ev model.Event) error {
	if _, err := model.Decode[model.UnitLanded](ev); err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	landUnit(u)
	return nil
}

func foldLogsPruned(s *State, ev model.Event) error {
	_, err := model.Decode[model.LogsPruned](ev) // log only
	return err
}

func foldReleaseTagged(s *State, ev model.Event) error {
	_, err := model.Decode[model.ReleaseTagged](ev) // log only
	return err
}
