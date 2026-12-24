package model

// Notes: short messages between sessions that travel with a unit.
// Subject unit:<name>.
// Fold: internal/state/fold_note.go.

const (
	TypeNotePosted = "note.posted"
	TypeNoteSeen   = "note.seen"
	TypeNoteClosed = "note.closed"
)

// Note close reasons.
const (
	NoteHandled    = "handled"    // the unit HEAD moved since the note was seen
	NoteRead       = "read"       // a reply was shown to its addressee
	NoteWithdrawn  = "withdrawn"  // `note --clear` by its author
	NoteReplied    = "replied"    // closed by the author's counterpart posting a note
	NoteSuperseded = "superseded" // a newer review replaced a review note
)

// NotePosted appends note #NoteID. Fold: first closes the Closes notes as
// "replied" by the actor, then appends {id, text, by, at, reply}.
type NotePosted struct {
	Meta
	NoteID int    `json:"note_id"` // len(notes)+1
	Text   string `json:"text"`
	Reply  bool   `json:"reply"`
	// By overrides the author recorded on the note; review notes use
	// "review:<reviewer>". Empty: the event actor.
	By     string `json:"by,omitempty"`
	Closes []int  `json:"closes,omitempty"`
}

// NoteSeen: the note was shown once to someone who is not its author.
// Fold: seen = {by: actor, at, head}.
type NoteSeen struct {
	Meta
	NoteID int    `json:"note_id"`
	Head   string `json:"head,omitempty"` // unit HEAD when seen
}

// NoteClosed closes notes. Fold: closed = {reason, at, head?, by?}.
type NoteClosed struct {
	Meta
	NoteIDs []int  `json:"note_ids"`
	Reason  string `json:"reason"`
	Head    string `json:"head,omitempty"` // handled: the HEAD that handled it
	By      string `json:"by,omitempty"`   // read / replied: who
}

func (NotePosted) EventType() string { return TypeNotePosted }
func (NoteSeen) EventType() string   { return TypeNoteSeen }
func (NoteClosed) EventType() string { return TypeNoteClosed }

func init() {
	register(NotePosted{})
	register(NoteSeen{})
	register(NoteClosed{})
}
