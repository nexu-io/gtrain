package model

// Reviews and findings. Fold: internal/state/fold_review.go.

const (
	TypeReviewStarted       = "review.started"
	TypeReviewFinished      = "review.finished"
	TypeReviewFailed        = "review.failed"
	TypeFindingRaised       = "finding.raised"
	TypeFindingResolved     = "finding.resolved"
	TypeFindingReclassified = "finding.reclassified"
)

// Review levels.
const (
	ReviewL1 = "L1" // per unit; subject unit
	ReviewL2 = "L2" // cross-unit coupling; subject train
)

// Review verdicts.
const (
	VerdictPass       = "pass"
	VerdictBlock      = "block"
	VerdictIncomplete = "incomplete"
)

// Finding classes.
const (
	FindingBlocker    = "blocker"    // file:line + trigger + repro + category: blocks boarding
	FindingSuggestion = "suggestion" // anything else: goes to the unit's todo
	FindingFollowup   = "followup"   // a blocker demoted after the head budget ran out
)

// Blocker categories (policy review.blocker_tags defaults).
const (
	CategoryDataLoss   = "data-loss"
	CategoryPermission = "permission"
	CategoryCrash      = "crash"
	CategoryPurpose    = "purpose" // deviates from the acceptance spec
)

// ReviewStarted: an L1 review began (background ones are what the legacy writer records
// as review_running). Fold: unit review_running = {sha, pid, at, log}.
type ReviewStarted struct {
	Meta
	Level      string `json:"level"`
	SHA        string `json:"sha"`
	PID        int    `json:"pid"`
	Log        string `json:"log"`
	Background bool   `json:"background,omitempty"`
}

// ReviewFinished: a review produced a verdict (model run, `--record`, or L2
// single-unit auto-pass). Content = tree of SHA.
// Fold L1: entry {round = len(history)+1, sha, reviewed_sha, verdict,
// reviewer, summary, findings, report_path, at} appended to review_history,
// and made the current review unless Overtaken; clears review_running when
// PID matches; a completed verdict (pass/block) adds Content to the unit's
// distinct review heads. Fold L2: train coupling, unless Overtaken; a
// completed verdict that Converges and is not Auto adds Content to the
// train's distinct coupling heads.
type ReviewFinished struct {
	Meta
	Level       string          `json:"level"`
	Round       int             `json:"round"` // round at start (names the report file)
	SHA         string          `json:"sha"`
	ReviewedSHA string          `json:"reviewed_sha,omitempty"`
	Verdict     string          `json:"verdict"`
	Reviewer    string          `json:"reviewer"`
	Summary     string          `json:"summary"`
	Findings    []ReviewFinding `json:"findings"`
	ReportPath  string          `json:"report_path"`
	Models      []string        `json:"models,omitempty"`
	Background  bool            `json:"background,omitempty"`
	PID         int             `json:"pid,omitempty"`
	Overtaken   bool            `json:"overtaken,omitempty"` // a newer review was recorded first: history only
	// Converges marks an L2 review recorded under the review-convergence
	// rule: its findings are derived and the open blockers decide the gate.
	// L2 reviews written before the rule covered L2 lack it, also when they
	// carry Items: their verdict stands as recorded and nothing is derived.
	Converges bool    `json:"converges,omitempty"`
	Recorded  bool    `json:"recorded,omitempty"` // `--record`
	Auto      bool    `json:"auto,omitempty"`     // L2 auto-pass of a single-unit train
	Elapsed   float64 `json:"elapsed,omitempty"`
	// Items are the findings with every field the reviewer gave (Findings
	// keeps the legacy {p, where, title} shape for review_history). The
	// review-convergence rule classifies them into finding.raised events.
	Items []FindingItem `json:"items,omitempty"`
	// Prior are the reviewer's statements about blockers still open from
	// earlier rounds (PRIOR lines), keyed by finding id.
	Prior []PriorMark `json:"prior,omitempty"`
	// PatchFingerprint is the normalized net-diff hash over non-mechanical
	// files (fork..head); a clean rebase keeps it identical and inherits PASS.
	PatchFingerprint string `json:"patch_fingerprint,omitempty"`
	// Tier is the diff triage tier (S, M, L) used for this review.
	Tier string `json:"tier,omitempty"`
}

// FindingItem is one FINDING line as the reviewer wrote it:
//
//	FINDING: P1 | file.go:12 | title | category=crash | trigger=... | repro=... | real-path=yes | introduced=new
//
// File and Line are parsed from Where when it has the form file:line.
type FindingItem struct {
	P          string `json:"p"`
	Where      string `json:"where"`
	Title      string `json:"title"`
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Trigger    string `json:"trigger,omitempty"`
	Repro      string `json:"repro,omitempty"`
	Category   string `json:"category,omitempty"`
	RealPath   bool   `json:"real_path,omitempty"`
	Introduced string `json:"introduced,omitempty"` // "new" | "pre_existing"
}

// Prior blocker statuses a later round states (PRIOR lines).
const (
	PriorFixed   = "fixed"   // the trigger no longer reproduces
	PriorRefuted = "refuted" // the blocker was wrong, shown by code evidence
	PriorOpen    = "open"    // still unresolved
)

// PriorMark is what a later round says about an open blocker.
type PriorMark struct {
	Finding  string `json:"finding"` // finding.raised event id
	Status   string `json:"status"`  // Prior*
	Evidence string `json:"evidence,omitempty"`
}

// ReviewFailed: a review produced no verdict (reviewer error, timeout, guard
// rejection). Costs no review round. Fold: clears review_running when PID
// matches.
type ReviewFailed struct {
	Meta
	Level    string `json:"level"`
	SHA      string `json:"sha"`
	PID      int    `json:"pid,omitempty"`
	Reason   string `json:"reason"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Log      string `json:"log,omitempty"`
}

// FindingRaised records one finding of a review. The finding's id is this
// event's id. Subject unit (L1) or train (L2); Content = reviewed tree.
type FindingRaised struct {
	Meta
	Review   string `json:"review"` // review.finished event id
	Round    int    `json:"round"`
	P        string `json:"p"` // P0..P3
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Where    string `json:"where"` // as written by the reviewer
	Title    string `json:"title"`
	Trigger  string `json:"trigger,omitempty"`
	Repro    string `json:"repro,omitempty"`
	Category string `json:"category,omitempty"`
	RealPath bool   `json:"real_path,omitempty"`
	Class    string `json:"class"` // Finding*
}

// Finding resolutions.
const (
	ResolutionFixed     = "fixed"     // a later round marked it fixed
	ResolutionRefuted   = "refuted"   // a later round showed it was wrong
	ResolutionPassed    = "passed"    // a later passing round left it unmarked
	ResolutionWithdrawn = "withdrawn" // its author took it back
)

// FindingResolved closes a finding. A fixed (or passed) blocker that came
// with a repro carries it in Regression: from then on a check answers
// whether the problem recurs, not the next review.
type FindingResolved struct {
	Meta
	Finding    string `json:"finding"`    // finding.raised event id
	Resolution string `json:"resolution"` // Resolution*
	Review     string `json:"review,omitempty"`
	Regression string `json:"regression,omitempty"` // repro command kept as a regression check
}

// FindingReclassified changes a finding's class (e.g. blocker → followup
// once the review-head budget is spent).
type FindingReclassified struct {
	Meta
	Finding string `json:"finding"`
	Class   string `json:"class"`
	Reason  string `json:"reason"`
}

func (ReviewStarted) EventType() string       { return TypeReviewStarted }
func (ReviewFinished) EventType() string      { return TypeReviewFinished }
func (ReviewFailed) EventType() string        { return TypeReviewFailed }
func (FindingRaised) EventType() string       { return TypeFindingRaised }
func (FindingResolved) EventType() string     { return TypeFindingResolved }
func (FindingReclassified) EventType() string { return TypeFindingReclassified }

func init() {
	register(ReviewStarted{})
	register(ReviewFinished{})
	register(ReviewFailed{})
	register(FindingRaised{})
	register(FindingResolved{})
	register(FindingReclassified{})
}
