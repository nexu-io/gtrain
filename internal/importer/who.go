package importer

import (
	"fmt"
	"io"
	"strings"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// WhoView is what `who` reads.
type WhoView struct {
	State *state.State
	Unit  string // the named unit; "" lists every unit not landed with contacts or notes
	Me    string // caller identity label, "" when unidentified
	Prog  string
	Git   func(dir string) *gitx.Git
}

// WhoUnit is one unit in `who --json`.
type WhoUnit struct {
	Name         string       `json:"name"`
	Status       string       `json:"status"`
	BoardedTrain string       `json:"boarded_train"`
	Contacts     []WhoContact `json:"contacts"`
	Notes        []state.Note `json:"notes"`
}

// WhoContact is one registered session, most recent first.
type WhoContact struct {
	Label string `json:"label"`
	state.Contact
}

// WhoReport is `who --json`.
type WhoReport struct {
	Me    *string   `json:"me"`
	Units []WhoUnit `json:"units"`
}

// Report collects the units to show. Notes are settled in memory as the legacy reader
// does before printing (a seen note whose unit HEAD moved shows as
// handled); nothing is written.
func (v *WhoView) Report() (*WhoReport, error) {
	st := v.State
	var units []*state.Unit
	if v.Unit != "" {
		u := st.Units[v.Unit]
		if u == nil {
			return nil, fmt.Errorf("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", v.Unit, v.Prog, v.Prog)
		}
		units = []*state.Unit{u}
	} else {
		for _, name := range st.UnitNames() {
			u := st.Units[name]
			if !u.Closed() && (len(u.Contacts) > 0 || len(u.Notes) > 0) {
				units = append(units, u)
			}
		}
	}
	r := &WhoReport{Units: []WhoUnit{}}
	if v.Me != "" {
		me := v.Me
		r.Me = &me
	}
	for _, u := range units {
		wu := WhoUnit{Name: u.Name, Status: u.Status, BoardedTrain: u.BoardedTrain, Contacts: []WhoContact{}, Notes: v.settled(u)}
		for _, l := range contactsByAt(u, "", true) {
			wu.Contacts = append(wu.Contacts, WhoContact{Label: l, Contact: u.Contacts[l]})
		}
		r.Units = append(r.Units, wu)
	}
	return r, nil
}

// settled returns a settled copy of the unit's notes.
func (v *WhoView) settled(u *state.Unit) []state.Note {
	notes := append([]state.Note{}, u.Notes...)
	head, looked := "", false
	for i, n := range notes {
		if n.Closed != nil || n.Seen == nil || n.Seen.Head == "" {
			continue
		}
		if !looked {
			looked = true
			if pathExists(u.Worktree) {
				out, _ := v.Git(u.Worktree).Run("rev-parse", "HEAD")
				head = strings.TrimSpace(out)
			}
		}
		if head != "" && head != n.Seen.Head {
			notes[i].Closed = &state.NoteClosed{Reason: model.NoteHandled, Head: head}
		}
	}
	return notes
}

// Text prints the report in the legacy format.
func (v *WhoView) Text(w io.Writer, r *WhoReport) error {
	var b strings.Builder
	if r.Me != nil {
		fmt.Fprintf(&b, "You are %s\n", *r.Me)
	} else {
		fmt.Fprintf(&b, "You are not identified: %s\n", model.IdentifyHint)
	}
	for _, u := range r.Units {
		where := ""
		if u.BoardedTrain != "" {
			where = " on " + u.BoardedTrain
		}
		fmt.Fprintf(&b, "\n%s (%s%s)\n", u.Name, u.Status, where)
		if len(u.Contacts) == 0 {
			fmt.Fprintf(&b, "  nobody registered (ask its session to run: %s join %s --as <label> --reach \"<how>\")\n", v.Prog, u.Name)
		}
		for _, c := range u.Contacts {
			you := " (you)"
			if r.Me == nil || c.Label != *r.Me {
				reach := c.Reach
				if reach == "" {
					reach = fmt.Sprintf("%s note %s \"<text>\"", v.Prog, u.Name)
				}
				you = "  reach: " + reach
			}
			fmt.Fprintf(&b, "  %s  last `%s` at %s%s\n", c.Label, c.LastCmd, c.At, you)
		}
		for _, n := range u.Notes {
			status := "unread"
			switch {
			case n.Closed != nil:
				status = n.Closed.Reason
			case n.Seen != nil:
				status = "seen by " + n.Seen.By
			}
			fmt.Fprintf(&b, "  note #%d [%s] %s: %s\n", n.ID, status, n.By, n.Text)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
