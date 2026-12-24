package state

import (
	"fmt"

	"github.com/nexu-io/gtrain/internal/model"
)

// Folds of train lifecycle, contract and sync events.

func init() {
	Register(model.TypeTrainStarted, foldTrainStarted)
	Register(model.TypeTrainActivated, foldTrainActivated)
	Register(model.TypeTrainSealed, foldTrainSealed)
	Register(model.TypeTrainUnsealed, foldTrainUnsealed)
	Register(model.TypeContractOpened, foldContractOpened)
	Register(model.TypeContractSealed, foldContractSealed)
	Register(model.TypeSyncStarted, foldSyncStarted)
	Register(model.TypeSyncPaused, foldSyncPaused)
	Register(model.TypeSyncAborted, foldSyncAborted)
	Register(model.TypeTrainSynced, foldTrainSynced)
	Register(model.TypeTrainRetired, foldTrainRetired)
}

func foldTrainStarted(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainStarted](ev)
	if err != nil {
		return err
	}
	name := ev.Subject.Name
	if ev.Subject.Kind != model.KindTrain {
		return fmt.Errorf("subject %s is not a train", ev.Subject)
	}
	if _, exists := s.Trains[name]; exists {
		return fmt.Errorf("train %q already exists", name)
	}
	s.Trains[name] = &Train{
		Branch:      name,
		Base:        p.Base,
		BaseSHA:     p.BaseSHA,
		ParentTrain: p.ParentTrain,
		Status:      TrainAssembling,
		Units:       []model.TrainUnit{},
		PR:          model.PR{Draft: true},
		CreatedAt:   pyAt(ev),
		Owner:       OwnerGo,
		WindowStart: p.WindowStart,
		SealAt:      p.WindowEnd,
	}
	if model.Identified(ev.Actor) {
		s.Trains[name].StartedBy = ev.Actor
	}
	if p.Activate {
		s.ActiveTrain = name
	}
	return nil
}

func foldTrainActivated(s *State, ev model.Event) error {
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	s.ActiveTrain = t.Branch
	return nil
}

func foldTrainSealed(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainSealed](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.SealedAt, t.SealedBy = pyAt(ev), person(ev.Actor)
	if p.Reason != "" {
		t.SealReason = p.Reason
	} else if p.Auto {
		t.SealReason = "dispatch"
	} else {
		t.SealReason = "manual"
	}
	return nil
}

func foldTrainUnsealed(s *State, ev model.Event) error {
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.SealedAt, t.SealedBy, t.SealReason = "", "", ""
	// Explicit manual unseal hands cutoff control back to the operator so
	// patrol/window checks do not immediately re-seal an intentionally reopened train.
	t.SealAt = ""
	return nil
}

func (s *State) contract(train string) *Contract {
	c := s.Contracts[train]
	if c == nil {
		c = &Contract{Train: train}
		s.Contracts[train] = c
	}
	return c
}

func foldContractOpened(s *State, ev model.Event) error {
	p, err := model.Decode[model.ContractOpened](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.ContractWorktree = p.Worktree
	c := s.contract(t.Branch)
	c.Worktree, c.OpenedAt = p.Worktree, pyAt(ev)
	return nil
}

func foldContractSealed(s *State, ev model.Event) error {
	p, err := model.Decode[model.ContractSealed](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.ContractSHA, t.ContractWorktree = p.SHA, ""
	c := s.contract(t.Branch)
	c.SHA, c.Content, c.Worktree = p.SHA, ev.Content, ""
	c.SealedAt, c.SealedBy, c.Seq = pyAt(ev), person(ev.Actor), ev.Seq
	return nil
}

func foldSyncStarted(s *State, ev model.Event) error {
	p, err := model.Decode[model.SyncStarted](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.PendingSync = &PendingSync{PreSHA: p.PreSHA, Worktree: p.Worktree, At: pyAt(ev)}
	return nil
}

func foldSyncPaused(s *State, ev model.Event) error {
	p, err := model.Decode[model.SyncPaused](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	if t.PendingSync == nil {
		return fmt.Errorf("train %q has no open sync", t.Branch)
	}
	goTrain(t)
	t.PendingSync.Log, t.PendingSync.Conflicts = p.Log, p.Conflicts
	return nil
}

func foldSyncAborted(s *State, ev model.Event) error {
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.PendingSync = nil
	return nil
}

func foldTrainSynced(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainSynced](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.Sync = &model.SyncRecord{MergeSHA: p.MergeSHA, VendorSHA: p.VendorSHA, Resolved: p.Resolved, Log: p.Log, At: pyAt(ev)}
	if t.Sync.Resolved == nil {
		t.Sync.Resolved = []string{}
	}
	t.ContractSHA = p.ContractSHA
	t.CheckedSHA, t.CheckedContent = "", ""
	t.PendingSync = nil
	return nil
}

func foldTrainRetired(s *State, ev model.Event) error {
	p, err := model.Decode[model.TrainRetired](ev)
	if err != nil {
		return err
	}
	t, err := s.trainOf(ev)
	if err != nil {
		return err
	}
	goTrain(t)
	t.Status = TrainRetired
	t.PendingSync = nil
	for _, entry := range t.Units {
		if u := s.Units[entry.Name]; u != nil && u.Status == UnitBoarded && u.BoardedTrain == t.Branch {
			goUnit(u)
			u.Status = UnitRetired
			u.Notes = nil
		}
	}
	if p.Activate {
		s.ActiveTrain = p.ActiveTrain
	}
	return nil
}
