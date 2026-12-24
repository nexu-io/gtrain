package cli

import (
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// deliverNotes: before a
// command, show open notes on the units the caller is working on. Write
// commands also record what the banner did (note.seen, note.closed);
// read-only commands and legacy-managed units only display. Failures are
// warnings: the banner never stops a command.
func (c *Ctx) deliverNotes() {
	st, err := c.State()
	if err != nil {
		return
	}
	any := false
	for _, u := range st.Units {
		any = any || len(u.Notes) > 0
	}
	if !any {
		return
	}
	named := map[string]bool{}
	for _, key := range []string{"unit", "units"} {
		for _, n := range c.Args.Strings(key) {
			named[n] = true
		}
	}
	for _, name := range st.UnitNames() {
		u := st.Units[name]
		if len(u.Notes) == 0 {
			continue
		}
		c.notesFor(u, named[name])
	}
}

func (c *Ctx) notesFor(u *state.Unit, named bool) {
	write := !c.Cmd.ReadOnly && u.Owner != state.OwnerPython
	subj := model.UnitSubject(u.Name)
	head := ""
	if u.Worktree != "" && !u.WorktreeRemoved {
		head, _ = c.GitAt(u.Worktree).RevParse("HEAD")
	}
	record := func(p model.Payload) {
		if !write {
			return
		}
		ev, err := model.New(subj, p)
		if err == nil {
			_, err = c.Commit(ev)
		}
		if err != nil {
			c.Eprintf("  warning: notes: %v\n", err)
		}
	}

	// Settle: a seen note is handled once the unit HEAD moved.
	handled := map[int]bool{}
	var ids []int
	for _, n := range u.OpenNotes() {
		if n.Seen != nil && n.Seen.Head != "" && head != "" && head != n.Seen.Head {
			handled[n.ID] = true
			ids = append(ids, n.ID)
		}
	}
	if len(ids) > 0 {
		record(model.NoteClosed{NoteIDs: ids, Reason: model.NoteHandled, Head: head})
	}

	_, contact := u.Contacts[c.Identity.Label]
	if !named && !samePath(u.Worktree, c.Repo.Top) && !(c.Identity.Known() && contact) {
		return
	}
	var read []int
	for _, n := range u.OpenNotes() {
		if handled[n.ID] || (c.Identity.Known() && n.By == c.Identity.Label) {
			continue
		}
		c.Eprintf("[note on unit '%s' from %s] %s\n", u.Name, n.By, n.Text)
		if n.Reply {
			read = append(read, n.ID)
			continue
		}
		c.Eprintf("  answer by doing the work, or: %s note %s \"<reply>\" --as <you>\n", c.Prog, u.Name)
		if n.Seen == nil {
			record(model.NoteSeen{NoteID: n.ID, Head: head})
		}
	}
	if len(read) > 0 {
		record(model.NoteClosed{NoteIDs: read, Reason: model.NoteRead, By: c.Identity.Actor()})
	}
}
