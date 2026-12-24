package state

import (
	"encoding/json"
	"fmt"

	"github.com/nexu-io/gtrain/internal/model"
)

// Folds of import.record and import.synced.

func init() {
	Register(model.TypeImportRecord, foldImportRecord)
	Register(model.TypeImportSynced, foldImportSynced)
}

// pyRepo is the repository-level part of state.json.
type pyRepo struct {
	ActiveTrain   string               `json:"active_train"`
	PendingBoard  *model.PendingBoard  `json:"pending_board"`
	PendingReplay *model.PendingReplay `json:"pending_replay"`
}

func foldImportRecord(s *State, ev model.Event) error {
	p, err := model.Decode[model.ImportRecord](ev)
	if err != nil {
		return err
	}
	raw := append(json.RawMessage(nil), p.Record...)
	switch p.Kind {
	case model.ImportTrain:
		t := &Train{}
		if err := json.Unmarshal(raw, t); err != nil {
			return fmt.Errorf("train %q: %w", p.Name, err)
		}
		if t.Branch == "" {
			t.Branch = p.Name
		}
		if t.Units == nil {
			t.Units = []model.TrainUnit{}
		}
		t.Owner, t.Raw = OwnerPython, raw
		s.Trains[p.Name] = t
	case model.ImportUnit:
		u := &Unit{}
		if err := json.Unmarshal(raw, u); err != nil {
			return fmt.Errorf("unit %q: %w", p.Name, err)
		}
		if u.Name == "" {
			u.Name = p.Name
		}
		u.Owner, u.Raw = OwnerPython, raw
		s.Units[p.Name] = u
	case model.ImportRepo:
		var r pyRepo
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("repo: %w", err)
		}
		s.ActiveTrain, s.PendingBoard, s.PendingReplay = r.ActiveTrain, r.PendingBoard, r.PendingReplay
	default:
		return fmt.Errorf("unknown import kind %q", p.Kind)
	}
	return nil
}

func foldImportSynced(s *State, ev model.Event) error {
	p, err := model.Decode[model.ImportSynced](ev)
	if err != nil {
		return err
	}
	s.Import = &ImportCursor{Event: ev.ID, Seq: ev.Seq, At: ev.At, ImportSynced: p}
	return nil
}
