package model

// Unit lifecycle and execution events. Subject unit:<name>.
// Fold: internal/state/fold_unit.go.

const (
	TypeUnitCreated     = "unit.created"
	TypeUnitAdopted     = "unit.adopted"
	TypeUnitUpdated     = "unit.updated"
	TypeUnitJoined      = "unit.joined"
	TypeUnitRunStarted  = "unit.run_started"
	TypeUnitRunFinished = "unit.run_finished"
	TypeUnitRetired     = "unit.retired"
)

// UnitCreated: `spawn` created the unit worktree. Fold: a fresh unit record,
// status open, owner go, contact "spawn". A re-spawned landed or evicted
// name keeps review_history, contacts and notes of the old record; `spawn` refuses open and boarded names.
type UnitCreated struct {
	Meta
	Branch       string            `json:"branch"`
	Worktree     string            `json:"worktree"`
	ForkPoint    string            `json:"fork_point"`
	DependsOn    []string          `json:"depends_on"`
	DepsNamed    []string          `json:"deps_named"`
	DepsPosition []string          `json:"deps_position"`
	DepHeads     map[string]string `json:"dep_heads,omitempty"`
	TargetTrain  string            `json:"target_train"`
	Scopes       []string          `json:"scopes"`
	Spec         string            `json:"spec,omitempty"`
}

// UnitAdopted: `adopt` registered an existing worktree. Fold: rebuilds the
// record keeping check, check_steps, review, review_history, contacts, notes
// and created_at; status open; spec replaced only when Spec is set.
type UnitAdopted struct {
	Meta
	Branch       string            `json:"branch"`
	Worktree     string            `json:"worktree"`
	ForkPoint    string            `json:"fork_point"`
	DependsOn    []string          `json:"depends_on"`
	DepsNamed    []string          `json:"deps_named"`
	DepsPosition []string          `json:"deps_position"`
	DepHeads     map[string]string `json:"dep_heads,omitempty"`
	TargetTrain  string            `json:"target_train"`
	Scopes       []string          `json:"scopes"`
	Spec         *string           `json:"spec,omitempty"`
}

// UnitUpdated patches a unit: set fields are applied, nil fields are left
// alone (encode an empty list as [] to clear one). Used for `review --spec`,
// `run` attaching a spec, dependency narrowing and backfill.
type UnitUpdated struct {
	Meta
	Reason       string             `json:"reason"` // "spec" | "narrowed" | "rebased" | "backfilled" | ...
	Spec         *string            `json:"spec,omitempty"`
	ForkPoint    *string            `json:"fork_point,omitempty"`
	TargetTrain  *string            `json:"target_train,omitempty"`
	AddScopes    []string           `json:"add_scopes,omitempty"`
	DependsOn    *[]string          `json:"depends_on,omitempty"`
	DepsNamed    *[]string          `json:"deps_named,omitempty"`
	DepsPosition *[]string          `json:"deps_position,omitempty"`
	DepHeads     *map[string]string `json:"dep_heads,omitempty"`
}

// UnitJoined: `join` registered the actor on the unit. Fold: contacts[actor]
// with last_cmd "join"; Reach falls back to the previous reach.
type UnitJoined struct {
	Meta
	Reach string `json:"reach,omitempty"`
}

// UnitRunStarted: `run` launched a worker in the unit worktree. While a run
// is recorded without its finish, the unit has an execution in flight; when
// PID is gone the outcome is unknown and `run` stays frozen (stop when
// unsure: no automatic re-run).
type UnitRunStarted struct {
	Meta
	Runner string `json:"runner"`
	Model  string `json:"model"`
	// PID is the train process supervising the worker (the runner reports
	// the worker's own pid only when it exits).
	PID     int     `json:"pid"`
	Log     string  `json:"log"`
	Output  string  `json:"output,omitempty"`
	Timeout float64 `json:"timeout"` // seconds
	Attempt int     `json:"attempt"` // 1-based
}

// UnitRunFinished: the worker exited (or was killed). Fold: clears the run
// (the attempt was counted when it started). Content = tree of Head when the worker committed.
type UnitRunFinished struct {
	Meta
	ExitCode int     `json:"exit_code"`
	Elapsed  float64 `json:"elapsed"` // seconds
	TimedOut bool    `json:"timed_out,omitempty"`
	Head     string  `json:"head,omitempty"`
	Commits  int     `json:"commits"` // new commits since the run started
	Dirty    bool    `json:"dirty,omitempty"`
	Log      string  `json:"log"`
	// Rounds is how many worker rounds the run took (a checked run retries
	// a timed-out round, a failed check and a blocking L1 review).
	Rounds int `json:"rounds,omitempty"`
	// Reaped: `run --reap` recorded the end of a run whose supervisor died
	// without recording it; the outcome is unknown (ExitCode -1).
	Reaped bool `json:"reaped,omitempty"`
}

// UnitRetired: `retire` closed an unboarded unit (superseded or abandoned).
// Fold: status retired, open notes cleared.
type UnitRetired struct {
	Meta
	Reason string `json:"reason,omitempty"`
}

func (UnitCreated) EventType() string     { return TypeUnitCreated }
func (UnitAdopted) EventType() string     { return TypeUnitAdopted }
func (UnitUpdated) EventType() string     { return TypeUnitUpdated }
func (UnitJoined) EventType() string      { return TypeUnitJoined }
func (UnitRunStarted) EventType() string  { return TypeUnitRunStarted }
func (UnitRunFinished) EventType() string { return TypeUnitRunFinished }
func (UnitRetired) EventType() string     { return TypeUnitRetired }

func init() {
	register(UnitCreated{})
	register(UnitAdopted{})
	register(UnitUpdated{})
	register(UnitJoined{})
	register(UnitRunStarted{})
	register(UnitRunFinished{})
	register(UnitRetired{})
}
