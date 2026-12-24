// Package state is the projection of the event log: trains, units,
// contracts, findings, overrides, sessions, cases and the repository-level
// fields, rebuilt by folding events in order. Train and Unit are a superset
// of legacy state.json records with the same JSON names, so imported records decode into them directly.
//
// state.go and registry.go are stable contract; fold_<domain>.go files
// belong to the owners of their event types.
package state

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
)

// Owners of a train or unit.
const (
	OwnerPython = "python" // latest writer is legacy state import: Go write commands refuse it
	OwnerGo     = "go"
)

// Train statuses.
const (
	TrainAssembling = "assembling"
	TrainDispatched = "dispatched"
	TrainLanded     = "landed"
	TrainRetired    = "retired"
)

// Unit statuses.
const (
	UnitOpen    = "open"
	UnitBoarded = "boarded"
	UnitEvicted = "evicted"
	UnitLanded  = "landed"
	UnitRetired = "retired"
)

// State is the whole projection.
type State struct {
	// legacy state.json top level.
	Version       int                  `json:"version"`
	ActiveTrain   string               `json:"active_train"`
	Trains        map[string]*Train    `json:"trains"` // key: branch, e.g. "train/0.7.16"
	Units         map[string]*Unit     `json:"units"`  // key: unit name
	PendingBoard  *model.PendingBoard  `json:"pending_board,omitempty"`
	PendingReplay *model.PendingReplay `json:"pending_replay,omitempty"`

	// Go additions.
	Seq         int64                      `json:"seq"`                 // last folded seq
	Contracts   map[string]*Contract       `json:"contracts,omitempty"` // key: train branch
	Findings    map[string]*Finding        `json:"findings,omitempty"`  // key: finding.raised event id
	Overrides   []Override                 `json:"overrides,omitempty"`
	Sessions    map[string]*Session        `json:"sessions,omitempty"` // key: actor
	Cases       map[string][]CaseAdmission `json:"cases,omitempty"`    // key: case id, in log order
	TrainChecks []TrainCheck               `json:"train_checks,omitempty"`
	Import      *ImportCursor              `json:"import,omitempty"`
	// Budgets holds every budget.exhausted by event id (the Exhausted maps
	// of trains and units point here), so the judge can name the owner.

	Budgets map[string]*Budget `json:"budgets,omitempty"`
}

// Train is a train record: legacy fields first, Go additions after.
type Train struct {
	Squash       *model.SquashPlan   `json:"squash,omitempty"`
	Branch       string              `json:"branch"`
	Base         string              `json:"base"`
	BaseSHA      string              `json:"base_sha"`
	ParentTrain  string              `json:"parent_train"`
	ContractSHA  string              `json:"contract_sha"`
	Status       string              `json:"status"`
	SealedAt     string              `json:"sealed_at,omitempty"`
	SealedBy     string              `json:"sealed_by,omitempty"`
	Units        []model.TrainUnit   `json:"units"`
	CheckedSHA   string              `json:"checked_sha"`
	LastCheckLog string              `json:"last_check_log,omitempty"`
	CheckSteps   map[string]StepPass `json:"check_steps,omitempty"`
	Coupling     Coupling            `json:"coupling"`
	PR           model.PR            `json:"pr"`
	Sync         *model.SyncRecord   `json:"sync,omitempty"`
	PendingSync  *PendingSync        `json:"pending_sync,omitempty"`
	CreatedAt    string              `json:"created_at"`
	LandedAt     string              `json:"landed_at,omitempty"`
	Shipped      string              `json:"shipped,omitempty"` // base commit it landed as

	Owner            string              `json:"owner,omitempty"`
	StartedBy        string              `json:"started_by,omitempty"` // who started it, when identified
	WindowStart      string              `json:"window_start,omitempty"`
	SealAt           string              `json:"seal_at,omitempty"`
	SealReason       string              `json:"seal_reason,omitempty"`
	StaleReason      string              `json:"stale_reason,omitempty"`
	CheckedContent   string              `json:"checked_content,omitempty"` // tree of checked_sha
	ContractWorktree string              `json:"contract_worktree,omitempty"`
	CI               *CIState            `json:"ci,omitempty"`
	HumanConfirmed   []HumanConfirmation `json:"human_confirmed,omitempty"`
	Overrides        []string            `json:"overrides,omitempty"`         // override.recorded event ids
	Exhausted        map[string]string   `json:"budgets_exhausted,omitempty"` // budget kind → event id
	// CouplingHeads are the distinct contents with a completed L2 review, and
	// CouplingPrev the latest of those reviews: both outlive the content they
	// judged, which Coupling does not.
	CouplingHeads []string  `json:"coupling_heads,omitempty"`
	CouplingPrev  *Coupling `json:"coupling_prev,omitempty"`
	// Raw is the last imported legacy record, verbatim; nil once a Go event
	// changed the record. `status --json` can print it byte-faithfully.
	Raw json.RawMessage `json:"-"`
}

// Sealed reports whether the train takes only fixes and drops.
func (t *Train) Sealed() bool { return t.SealedAt != "" }

// CheckBoundTo reports whether the last passing train check covers content (a
// tree) at head, matching how the judge and Coupling bind evidence: a record
// without a tree (imported history) matches only when its commit is the head
// itself.
func (t *Train) CheckBoundTo(content, head string) bool {
	if t.CheckedContent != "" && content != "" {
		return t.CheckedContent == content
	}
	return t.CheckedSHA != "" && t.CheckedSHA == head
}

// Closed reports whether the train has finished (landed or retired).
func (t *Train) Closed() bool {
	return t != nil && (t.Status == TrainLanded || t.Status == TrainRetired)
}

// Short is the branch without the "train/" prefix.
func (t *Train) Short() string { return strings.TrimPrefix(t.Branch, "train/") }

// WindowStartTime parses WindowStart as a time.Time.
func (t *Train) WindowStartTime() (time.Time, bool) {
	return parseWindowTime(t.WindowStart)
}

// SealTime parses SealAt (scheduled collecting cutoff) as a time.Time.
func (t *Train) SealTime() (time.Time, bool) {
	return parseWindowTime(t.SealAt)
}

func parseWindowTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if tm, err := time.Parse(time.RFC3339, s); err == nil {
		return tm, true
	}
	if tm, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return tm, true
	}
	return time.Time{}, false
}

// WindowExpired reports whether an open, unsealed train has reached or passed
// its scheduled SealAt cutoff.
func (t *Train) WindowExpired(now time.Time) bool {
	if t == nil || t.Closed() || t.Sealed() || now.IsZero() {
		return false
	}
	sealAt, ok := t.SealTime()
	return ok && !now.Before(sealAt)
}

// HasContent reports whether the train carries any units, upstream sync, or
// contract work (i.e. must not be silently retired as an empty window).
func (t *Train) HasContent() bool {
	if t == nil {
		return false
	}
	return len(t.Units) > 0 || t.Sync != nil || t.PendingSync != nil || t.ContractSHA != "" || t.ContractWorktree != ""
}

// Reviewable reports whether the train carries work that needs an L2
// review before it dispatches: boarded units, or an upstream sync layer,
// whose hand-made merge and extra commits had no L1 review.
func (t *Train) Reviewable() bool {
	return t != nil && (len(t.Units) > 0 || t.Sync != nil)
}

// HasUnit reports whether name is boarded on the train.
func (t *Train) HasUnit(name string) bool {
	for _, u := range t.Units {
		if u.Name == name {
			return true
		}
	}
	return false
}

// Unit is a unit record: legacy fields first, Go additions after.
type Unit struct {
	Name         string              `json:"name"`
	Branch       string              `json:"branch"`
	Worktree     string              `json:"worktree"`
	ForkPoint    string              `json:"fork_point"`
	DependsOn    []string            `json:"depends_on"`
	DepsNamed    []string            `json:"deps_named,omitempty"`
	DepsPosition []string            `json:"deps_position"`
	DepHeads     map[string]string   `json:"dep_heads,omitempty"`
	TargetTrain  string              `json:"target_train"`
	Scopes       []string            `json:"scopes"`
	Spec         string              `json:"spec"`
	Status       string              `json:"status"`
	BoardedTrain string              `json:"boarded_train"`
	Check        *UnitCheck          `json:"check"`
	CheckSteps   map[string]StepPass `json:"check_steps,omitempty"`
	// Proved maps a step name to the commands that have passed under it on
	// this unit. Unlike CheckSteps it keeps a pass after a later failure:
	// it answers whether a regression repro has ever told fixed from broken.
	Proved          map[string][]string `json:"proved_steps,omitempty"`
	Review          *ReviewEntry        `json:"review"`
	ReviewHistory   []ReviewEntry       `json:"review_history"`
	ReviewRunning   *ReviewRunning      `json:"review_running,omitempty"`
	Contacts        map[string]Contact  `json:"contacts,omitempty"`
	Notes           []Note              `json:"notes,omitempty"`
	WorktreeRemoved bool                `json:"worktree_removed,omitempty"`
	CreatedAt       string              `json:"created_at"`

	Owner       string            `json:"owner,omitempty"`
	ReviewHeads []string          `json:"review_heads,omitempty"` // distinct contents with a completed L1
	Attempts    int               `json:"attempts,omitempty"`     // started `run`s
	Run         *RunState         `json:"run,omitempty"`          // `run` in flight
	Overrides   []string          `json:"overrides,omitempty"`
	Exhausted   map[string]string `json:"budgets_exhausted,omitempty"`
	Raw         json.RawMessage   `json:"-"`
}

// Closed reports whether the unit is finished (landed or retired).
func (u *Unit) Closed() bool {
	return u != nil && (u.Status == UnitLanded || u.Status == UnitRetired)
}

// OpenNotes returns the notes not closed yet.
func (u *Unit) OpenNotes() []Note {
	var out []Note
	for _, n := range u.Notes {
		if n.Closed == nil {
			out = append(out, n)
		}
	}
	return out
}

// UnitCheck is the last unit check (units[*].check).
type UnitCheck struct {
	SHA      string   `json:"sha"`
	OK       bool     `json:"ok"`
	Commands []string `json:"commands"`
	Reused   []string `json:"reused"`
	LogPath  string   `json:"log_path"`
	At       string   `json:"at"`

	Content  string   `json:"content,omitempty"`
	Receipts []string `json:"receipts,omitempty"`
	Dirty    bool     `json:"dirty,omitempty"`
}

// StepPass is the latest pass of one step.
type StepPass struct {
	Cmd     string  `json:"cmd"`
	SHA     string  `json:"sha"`
	Elapsed float64 `json:"elapsed"`
	At      string  `json:"at"`

	Content string `json:"content,omitempty"`
	DefHash string `json:"def_hash,omitempty"`
	Receipt string `json:"receipt,omitempty"`
}

// ReviewEntry is one L1 review (legacy review / review_history element).
type ReviewEntry struct {
	Round       int                   `json:"round"`
	SHA         string                `json:"sha"`
	ReviewedSHA string                `json:"reviewed_sha,omitempty"`
	Verdict     string                `json:"verdict"`
	Reviewer    string                `json:"reviewer"`
	Summary     string                `json:"summary"`
	Findings    []model.ReviewFinding `json:"findings"`
	ReportPath  string                `json:"report_path"`
	At          string                `json:"at"`

	Content          string `json:"content,omitempty"`
	Event            string `json:"event,omitempty"` // review.finished event id
	PatchFingerprint string `json:"patch_fingerprint,omitempty"`
}

// ReviewRunning is a review in flight (legacy review_running).
type ReviewRunning struct {
	SHA string `json:"sha"`
	PID int    `json:"pid"`
	At  string `json:"at"`
	Log string `json:"log"`
}

// Contact is a session registered on a unit.
type Contact struct {
	LastCmd string `json:"last_cmd"`
	At      string `json:"at"`
	Reach   string `json:"reach,omitempty"`
}

// Note is a message on a unit.
type Note struct {
	ID     int         `json:"id"`
	Text   string      `json:"text"`
	By     string      `json:"by"`
	At     string      `json:"at"`
	Reply  bool        `json:"reply"`
	Seen   *NoteSeen   `json:"seen"`
	Closed *NoteClosed `json:"closed"`
}

// NoteSeen: shown once to someone who is not the author.
type NoteSeen struct {
	By   string `json:"by"`
	At   string `json:"at"`
	Head string `json:"head"`
}

// NoteClosed: why and when the note closed.
type NoteClosed struct {
	Reason string `json:"reason"`
	At     string `json:"at"`
	Head   string `json:"head,omitempty"`
	By     string `json:"by,omitempty"`
}

// Coupling is the L2 verdict of a train (trains[b].coupling).
type Coupling struct {
	SHA        string `json:"sha"`
	Verdict    string `json:"verdict"`
	Summary    string `json:"summary"`
	ReportPath string `json:"report_path"`
	At         string `json:"at,omitempty"`

	Content  string `json:"content,omitempty"`
	Event    string `json:"event,omitempty"`    // review.finished id
	Reviewer string `json:"reviewer,omitempty"` // who gave the verdict
	Round    int    `json:"round,omitempty"`    // 1-based among the train's completed L2 reviews
	// Accounted: the review ran under the convergence rule and gave FINDING
	// or PRIOR lines, so the open blockers decide instead of its verdict.
	Accounted bool `json:"accounted,omitempty"`
	// Result is the L2 evidence of the train's head under the review rules
	// (State.L2Status when the review is bound to the head's tree). The
	// status view fills it for `status --json`; no fold does, since it
	// depends on where the branch points.
	Result model.Result `json:"result,omitempty"`
}

// BoundTo reports whether the review is about content (a tree) at head, as
// the judge binds evidence: a record without a tree (imported history)
// matches only when its commit is the head itself.
func (c Coupling) BoundTo(content, head string) bool {
	if c.Content != "" {
		return c.Content == content
	}
	return c.SHA != "" && c.SHA == head
}

// PendingSync is an open upstream sync (trains[b].pending_sync).
type PendingSync struct {
	PreSHA    string   `json:"pre_sha"`
	Worktree  string   `json:"worktree"`
	At        string   `json:"at"`
	Log       string   `json:"log,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
}

// RunState is a `run` worker in flight.
type RunState struct {
	Runner  string  `json:"runner"`
	Model   string  `json:"model"`
	PID     int     `json:"pid"`
	Log     string  `json:"log"`
	At      string  `json:"at"`
	Timeout float64 `json:"timeout"`
	Attempt int     `json:"attempt"`
	Event   string  `json:"event"`
}

// Contract is the frozen floor of a train.
type Contract struct {
	Train    string `json:"train"`
	SHA      string `json:"sha,omitempty"`
	Content  string `json:"content,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	OpenedAt string `json:"opened_at,omitempty"`
	SealedAt string `json:"sealed_at,omitempty"`
	SealedBy string `json:"sealed_by,omitempty"`
	Seq      int64  `json:"seq,omitempty"` // seq of the latest contract.sealed
}

// Finding is one review finding.
type Finding struct {
	ID         string `json:"id"` // finding.raised event id
	Unit       string `json:"unit"`
	Train      string `json:"train,omitempty"` // branch, for a finding of an L2 review (Unit is empty)
	Review     string `json:"review"`
	Content    string `json:"content,omitempty"`
	Round      int    `json:"round"`
	P          string `json:"p"`
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Where      string `json:"where"`
	Title      string `json:"title"`
	Trigger    string `json:"trigger,omitempty"`
	Repro      string `json:"repro,omitempty"`
	Category   string `json:"category,omitempty"`
	RealPath   bool   `json:"real_path,omitempty"`
	Class      string `json:"class"`
	Status     string `json:"status"` // "open" | "resolved"
	Resolution string `json:"resolution,omitempty"`
	RaisedAt   string `json:"raised_at"`
	ResolvedAt string `json:"resolved_at,omitempty"`
}

// Override is one override.recorded.
type Override struct {
	ID      string          `json:"id"`
	Seq     int64           `json:"seq"`
	At      string          `json:"at"`
	Actor   string          `json:"actor"`
	Subject model.Subject   `json:"subject"`
	Content string          `json:"content,omitempty"`
	Gate    string          `json:"gate"`
	Result  model.Result    `json:"result"`
	Reason  string          `json:"reason"`
	Verdict json.RawMessage `json:"verdict"`
}

// Session is what the log knows about one actor.
type Session struct {
	Actor   string   `json:"actor"`
	Units   []string `json:"units"`
	LastCmd string   `json:"last_cmd"`
	At      string   `json:"at"`
	Reach   string   `json:"reach,omitempty"`
}

// CaseAdmission is one case.admitted.
type CaseAdmission struct {
	Event string `json:"event"`
	Seq   int64  `json:"seq"`
	At    string `json:"at"`
	Actor string `json:"actor"`
	model.CaseAdmitted
}

// Budget is one budget.exhausted.
type Budget struct {
	Event   string        `json:"event"`
	Seq     int64         `json:"seq"`
	At      string        `json:"at"`
	Subject model.Subject `json:"subject"`
	model.BudgetExhausted
}

// TrainCheck is one train-level check outcome (capacity halving input).
type TrainCheck struct {
	Train   string `json:"train"`
	SHA     string `json:"sha"`
	Content string `json:"content,omitempty"`
	OK      bool   `json:"ok"`
	At      string `json:"at"`
	Seq     int64  `json:"seq"`
	// Custom marks a --cmd check: its steps are not the plan's.
	Custom bool `json:"custom,omitempty"`
	// Failed are the steps that ran and failed (not the timed-out ones).
	Failed []FailedStep `json:"failed,omitempty"`
}

// FailedStep names a failed step of a train check with its definition and
// the receipt of the run.
type FailedStep struct {
	Name    string `json:"name"`
	DefHash string `json:"def_hash,omitempty"`
	Receipt string `json:"receipt,omitempty"`
}

// FailedInCheck returns the step name with definition defHash as the
// latest plan check (not --cmd) of train at exactly the commit sha failed
// on it, or nil. A check of another commit, even one with the same tree,
// is not a check of sha. The step's receipt says whether it ran and
// failed or could not start.
func (s *State) FailedInCheck(train, sha, name, defHash string) *FailedStep {
	c := s.PlanCheckAt(train, sha)
	if c == nil {
		return nil
	}
	for _, f := range c.Failed {
		if f.Name == name && f.DefHash == defHash {
			return &f
		}
	}
	return nil
}

// PlanCheckAt is the latest plan check of train at the commit sha, or nil.
func (s *State) PlanCheckAt(train, sha string) *TrainCheck {
	for i := len(s.TrainChecks) - 1; i >= 0; i-- {
		if c := &s.TrainChecks[i]; c.Train == train && c.SHA == sha && !c.Custom {
			return c
		}
	}
	return nil
}

// CIState is the latest CI observation of a train.
type CIState struct {
	Event string `json:"event"`
	Seq   int64  `json:"seq"`
	At    string `json:"at"`
	model.CIObserved
}

// HumanConfirmation is one human.confirmed.
type HumanConfirmation struct {
	Event string `json:"event"`
	Seq   int64  `json:"seq"`
	At    string `json:"at"`
	Actor string `json:"actor"`
	model.HumanConfirmed
}

// ImportCursor is the latest import.synced.
type ImportCursor struct {
	Event string `json:"event"`
	Seq   int64  `json:"seq"`
	At    string `json:"at"`
	model.ImportSynced
}

// New returns an empty projection.
func New() *State {
	return &State{
		Version:   1,
		Trains:    map[string]*Train{},
		Units:     map[string]*Unit{},
		Contracts: map[string]*Contract{},
		Findings:  map[string]*Finding{},
		Sessions:  map[string]*Session{},
		Cases:     map[string][]CaseAdmission{},
	}
}

// Train finds a train by branch, accepting the short name ("0.7.16").
func (s *State) Train(name string) *Train {
	if t, ok := s.Trains[name]; ok {
		return t
	}
	return s.Trains["train/"+name]
}

// TrainNames returns the train branches sorted.
func (s *State) TrainNames() []string {
	out := make([]string, 0, len(s.Trains))
	for k := range s.Trains {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// UnitNames returns the unit names sorted.
func (s *State) UnitNames() []string {
	out := make([]string, 0, len(s.Units))
	for k := range s.Units {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// OwnerOf returns the owner of a train or unit subject ("" when unknown).
// A contract belongs to its train.
func (s *State) OwnerOf(subj model.Subject) string {
	switch subj.Kind {
	case model.KindTrain, model.KindContract:
		if t := s.Train(subj.Name); t != nil {
			return t.Owner
		}
	case model.KindUnit:
		if u := s.Units[subj.Name]; u != nil {
			return u.Owner
		}
	}
	return ""
}
