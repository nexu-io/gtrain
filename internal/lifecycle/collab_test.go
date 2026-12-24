package lifecycle_test

import (
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
)

const (
	alice = "agent:codex-aaaa1111"
	bob   = "agent:claude-bbbb2222"
)

func TestJoin(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")

	s.expect(1, []string{"join", "u1"}, "to register on a unit, say who you are with `--as agent:<tool>-<first 8 of your session id>`")
	s.expect(0, []string{"join", "u1", "--as", alice, "--reach", "codex resume 1111"}, alice+" registered on unit 'u1' (reach: codex resume 1111)")
	// Joining again without --reach keeps the earlier reach.
	s.expect(0, []string{"join", "u1", "--as", alice}, "(reach: codex resume 1111)")
	s.expect(0, []string{"join", "u1", "--as", bob}, bob+" registered on unit 'u1' (no --reach given; notes are the only way to reach you)")
	// Inside the unit worktree the unit is implied.
	res := s.runIn(s.unitDir("u1"), "join", "--as", "carol")
	if res.Code != 0 || !strings.Contains(res.Stdout, "carol registered on unit 'u1'") {
		t.Fatalf("join in worktree: %+v", res)
	}
	st := s.state()
	c := st.Units["u1"].Contacts
	if c[alice].Reach != "codex resume 1111" || c[alice].LastCmd != "join" || c[bob].Reach != "" || st.Sessions[alice] == nil {
		t.Fatalf("contacts %+v", c)
	}
}

func TestNotes(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.must("join", "u1", "--as", bob)

	s.expect(1, []string{"note", "u1", "hi"}, "a note needs an author: say who you are")
	s.expect(1, []string{"note", "u1", "--as", alice}, `nothing to say: gtrain note u1 "<text>"  (`+"`--clear` withdraws yours; `gtrain who u1` lists notes)")
	s.expect(0, []string{"note", "u1", "please rebase", "--as", alice},
		"Note left on 'u1'; shown on their next gtrain command to: "+bob+".")

	// Bob sees it on his next command and answers by replying.
	res := s.expect(0, []string{"note", "u1", "done", "--as", bob},
		"[note on unit 'u1' from "+alice+"] please rebase", "Note left on 'u1'; shown on their next gtrain command to: "+alice+".",
		"Closed 1 note(s) this replies to.")
	_ = res
	u := s.state().Units["u1"]
	if len(u.Notes) != 2 || u.Notes[0].Closed == nil || u.Notes[0].Closed.Reason != model.NoteReplied || u.Notes[0].Closed.By != bob ||
		!u.Notes[1].Reply || u.Notes[1].By != bob {
		t.Fatalf("notes %+v", u.Notes)
	}

	// Alice's next command shows the reply once and closes it as read.
	s.expect(0, []string{"note", "u1", "thanks", "--as", alice}, "[note on unit 'u1' from "+bob+"] done")
	u = s.state().Units["u1"]
	if u.Notes[1].Closed == nil || u.Notes[1].Closed.Reason != model.NoteRead {
		t.Fatalf("reply not read: %+v", u.Notes[1])
	}

	// --clear withdraws only the caller's own open notes.
	s.expect(0, []string{"note", "u1", "--clear", "--as", bob}, "Withdrew 0 note(s) on 'u1'.")
	s.expect(0, []string{"note", "u1", "--clear", "--as", alice}, "Withdrew 1 note(s) on 'u1'.")
	u = s.state().Units["u1"]
	if last := u.Notes[len(u.Notes)-1]; last.Closed == nil || last.Closed.Reason != model.NoteWithdrawn {
		t.Fatalf("withdrawn %+v", last)
	}
	if n := len(s.events(model.TypeNoteClosed)); n < 2 {
		t.Fatalf("note.closed events %d", n)
	}

	s.expect(1, []string{"note", "nope", "x", "--as", alice}, "unit 'nope' is not registered")
	s.importPython(model.ImportUnit, "py", map[string]any{"name": "py", "status": "open", "branch": "unit/py"})
	s.expect(64, []string{"note", "py", "x", "--as", alice}, "unit py is managed by legacy state")
}

func TestNoteOnLandedUnit(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.must("spawn", "u1", "--spec", "x")
	s.record(model.UnitSubject("u1"), model.UnitLanded{Train: "train/1.0"})
	s.expect(1, []string{"note", "u1", "x", "--as", alice}, "unit 'u1' has landed; notes end with their unit")
	s.expect(0, []string{"note", "u1", "--clear", "--as", alice}, "Withdrew 0 note(s) on 'u1'.")
}
