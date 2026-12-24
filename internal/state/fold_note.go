package state

import (
	"fmt"

	"github.com/nexu-io/gtrain/internal/model"
)

// Folds of note events.

func init() {
	Register(model.TypeNotePosted, foldNotePosted)
	Register(model.TypeNoteSeen, foldNoteSeen)
	Register(model.TypeNoteClosed, foldNoteClosed)
}

func noteIndex(u *Unit, id int) (int, error) {
	for i := range u.Notes {
		if u.Notes[i].ID == id {
			return i, nil
		}
	}
	return -1, fmt.Errorf("unit %q has no note #%d", u.Name, id)
}

func foldNotePosted(s *State, ev model.Event) error {
	p, err := model.Decode[model.NotePosted](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	goUnit(u)
	at := pyAt(ev)
	for _, id := range p.Closes {
		i, err := noteIndex(u, id)
		if err != nil {
			return err
		}
		if u.Notes[i].Closed == nil {
			u.Notes[i].Closed = &NoteClosed{Reason: model.NoteReplied, At: at, By: person(ev.Actor)}
		}
	}
	by := p.By
	if by == "" {
		by = ev.Actor
	}
	u.Notes = append(u.Notes, Note{ID: p.NoteID, Text: p.Text, By: by, At: at, Reply: p.Reply})
	if p.By == "" {
		s.touch(u, ev.Actor, "note", at, "")
	}
	return nil
}

func foldNoteSeen(s *State, ev model.Event) error {
	p, err := model.Decode[model.NoteSeen](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	i, err := noteIndex(u, p.NoteID)
	if err != nil {
		return err
	}
	goUnit(u)
	if u.Notes[i].Seen == nil {
		u.Notes[i].Seen = &NoteSeen{By: ev.Actor, At: pyAt(ev), Head: p.Head}
	}
	return nil
}

func foldNoteClosed(s *State, ev model.Event) error {
	p, err := model.Decode[model.NoteClosed](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	goUnit(u)
	for _, id := range p.NoteIDs {
		i, err := noteIndex(u, id)
		if err != nil {
			return err
		}
		if u.Notes[i].Closed == nil {
			u.Notes[i].Closed = &NoteClosed{Reason: p.Reason, At: pyAt(ev), Head: p.Head, By: p.By}
		}
	}
	return nil
}
