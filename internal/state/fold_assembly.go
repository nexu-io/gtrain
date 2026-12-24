package state

import (
	"fmt"

	"github.com/nexu-io/gtrain/internal/model"
)

// Folds of boarding, eviction, replay and staleness events.

func init() {
	Register(model.TypeUnitBoarded, foldUnitBoarded)
	Register(model.TypeBoardPaused, foldBoardPaused)
	Register(model.TypeBoardAborted, foldBoardAborted)
	Register(model.TypeUnitDropped, foldUnitDropped)
	Register(model.TypeTrainRestacked, foldTrainRestacked)
	Register(model.TypeTrainUpdated, foldTrainUpdated)
	Register(model.TypeReplayPaused, foldReplayPaused)
	Register(model.TypeReplayAborted, foldReplayAborted)
	Register(model.TypeTrainStale, foldTrainStale)
	Register(model.TypeBisectFinished, foldBisectFinished)
}

// resetGates clears stale results whenever a train's content changes:
// the train check and the L2 verdict no longer apply.
func resetGates(t *Train) {
	t.CheckedSHA, t.CheckedContent = "", ""
	t.Coupling = Coupling{}
}

// resetGatesIfChanged clears check and L2 evidence unless the replayed train
// landed on the exact same git tree hash. A history-only restack onto a landed
// parent with an identical tree preserves pre-warmed check and L2 verdicts so
// the child train can dispatch immediately without re-running them.
func resetGatesIfChanged(t *Train, content string) {
	if content == "" || t.CheckedContent == "" || t.CheckedContent != content {
		t.CheckedSHA, t.CheckedContent = "", ""
	}
	if content == "" || t.Coupling.Content == "" || t.Coupling.Content != content {
		t.Coupling = Coupling{}
	}
}

func foldUnitBoarded(s *State, ev model.Event) error {
	p, err := model.Decode[model.UnitBoarded](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	t, err := s.mustTrain(p.Train)
	if err != nil {
		return err
	}
	entry := p.Entry
	if entry.Name == "" {
		entry.Name = u.Name
	}
	if entry.Name != u.Name {
		return fmt.Errorf("entry %q boarded under unit %q", entry.Name, u.Name)
	}
	goTrain(t)
	goUnit(u)
	t.Units = append(t.Units, entry)
	resetGates(t)
	u.Status, u.BoardedTrain = UnitBoarded, t.Branch
	if p.WorktreeRemoved {
		u.WorktreeRemoved = true
	}
	if pb := s.PendingBoard; pb != nil && pb.Unit == u.Name && pb.Train == t.Branch {
		s.PendingBoard = nil
	}
	return nil
}

func foldBoardPaused(s *State, ev model.Event) error {
	p, err := model.Decode[model.BoardPaused](ev)
	if err != nil {
		return err
	}
	pending := p.Pending
	s.PendingBoard = &pending
	return nil
}

func foldBoardAborted(s *State, ev model.Event) error {
	s.PendingBoard = nil
	return nil
}

func foldUnitDropped(s *State, ev model.Event) error {
	p, err := model.Decode[model.UnitDropped](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	goUnit(u)
	u.BoardedTrain = ""
	if p.Restored {
		u.Status = UnitOpen
		if p.Worktree != "" {
			u.Worktree = p.Worktree
		}
		u.WorktreeRemoved = false
	} else {
		u.Status = UnitEvicted
		u.Notes = nil
	}
	return nil
}

func foldTrainRestacked(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainRestacked](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.BaseSHA = p.BaseSHA
	if p.Base != "" {
		t.Base = p.Base
	}
	if p.ClearParent {
		t.ParentTrain = ""
	}
	t.ContractSHA = p.ContractSHA
	switch {
	case p.DropSync:
		t.Sync = nil
	case p.Sync != nil:
		sync := *p.Sync
		t.Sync = &sync
	}
	t.Units = p.Units
	if t.Units == nil {
		t.Units = []model.TrainUnit{}
	}
	if p.Op == "restack" {
		resetGatesIfChanged(t, ev.Content)
	} else {
		resetGates(t)
	}
	t.StaleReason = ""
	if pr := s.PendingReplay; pr != nil && pr.Train == t.Branch {
		s.PendingReplay = nil
	}
	return nil
}

func foldTrainUpdated(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainUpdated](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	if p.Units != nil {
		t.Units = *p.Units
	}
	return nil
}

func foldReplayPaused(s *State, ev model.Event) error {
	p, err := model.Decode[model.ReplayPaused](ev)
	if err != nil {
		return err
	}
	pending := p.Pending
	s.PendingReplay = &pending
	return nil
}

func foldReplayAborted(s *State, ev model.Event) error {
	s.PendingReplay = nil
	return nil
}

func foldTrainStale(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainStale](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.StaleReason = p.Reason
	return nil
}

func foldBisectFinished(s *State, ev model.Event) error {
	_, err := model.Decode[model.BisectFinished](ev) // log only
	return err
}
