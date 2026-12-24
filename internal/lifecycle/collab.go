package lifecycle

import (
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// Join: register the caller on a unit so
// coordinators can find it; --reach says how, in the caller's own words.
func Join(e *Env, unit, reach string) error {
	if !e.Identity.Known() {
		return fail("to register on a unit, %s", model.IdentifyHint)
	}
	reach = strings.TrimSpace(reach)
	me := e.Identity.Label
	var name string
	if _, err := e.Update(func(st *state.State) (*model.Event, error) {
		u, err := e.unit(st, unit)
		if err != nil {
			return nil, err
		}
		if err := e.RequireGo(model.UnitSubject(u.Name), u.Owner); err != nil {
			return nil, err
		}
		name = u.Name
		if reach == "" {
			reach = u.Contacts[me].Reach
		}
		ev, err := unitEvent(u.Name, model.UnitJoined{Reach: reach})
		return &ev, err
	}); err != nil {
		return err
	}
	if reach != "" {
		e.printf("%s registered on unit '%s' (reach: %s)\n", me, name, reach)
	} else {
		e.printf("%s registered on unit '%s' (no --reach given; notes are the only way to reach you)\n", me, name)
	}
	return nil
}

// Note: leave a note on a unit (closing the
// notes it replies to), or withdraw the caller's own open notes.
func Note(e *Env, unit, text string, clear bool) error {
	if !e.Identity.Known() {
		return fail("a note needs an author: %s", model.IdentifyHint)
	}
	me := e.Identity.Label
	var u *state.Unit
	var withdrawn, answered []int
	var readers []string
	_, err := e.Update(func(st *state.State) (*model.Event, error) {
		withdrawn, answered, readers = nil, nil, nil
		var err error
		if u, err = e.unit(st, unit); err != nil {
			return nil, err
		}
		if err := e.RequireGo(model.UnitSubject(u.Name), u.Owner); err != nil {
			return nil, err
		}
		if clear {
			for _, n := range u.OpenNotes() {
				if n.By == me {
					withdrawn = append(withdrawn, n.ID)
				}
			}
			if len(withdrawn) == 0 {
				return nil, nil
			}
			ev, err := unitEvent(u.Name, model.NoteClosed{NoteIDs: withdrawn, Reason: model.NoteWithdrawn})
			return &ev, err
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return nil, fail("nothing to say: %s note %s \"<text>\"  (`--clear` withdraws yours; `%s who %s` lists notes)", e.Prog, u.Name, e.Prog, u.Name)
		}
		if u.Status == state.UnitLanded {
			return nil, fail("unit '%s' has landed; notes end with their unit", u.Name)
		}
		for _, n := range u.OpenNotes() {
			if n.By != me {
				answered = append(answered, n.ID)
			}
		}
		for c := range u.Contacts {
			if c != me {
				readers = append(readers, c)
			}
		}
		sort.Strings(readers)
		ev, err := unitEvent(u.Name, model.NotePosted{NoteID: len(u.Notes) + 1, Text: text, Reply: len(answered) > 0, Closes: answered})
		return &ev, err
	})
	if err != nil {
		return err
	}
	if clear {
		e.printf("Withdrew %d note(s) on '%s'.\n", len(withdrawn), u.Name)
		return nil
	}
	who := strings.Join(readers, ", ")
	if who == "" {
		who = "whoever next works on this unit"
	}
	e.printf("Note left on '%s'; shown on their next %s command to: %s.\n", u.Name, e.Prog, who)
	if len(answered) > 0 {
		e.printf("Closed %d note(s) this replies to.\n", len(answered))
	}
	return nil
}
