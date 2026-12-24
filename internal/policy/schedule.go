package policy

import (
	"strings"
	"time"
)

// CutoffAction values for Schedule.CutoffAction.
const (
	CutoffDispatch = "dispatch" // seal, run check --train + coupling, dispatch Draft PR
	CutoffSeal     = "seal"     // seal only
)

// EmptyTrain values for Schedule.EmptyTrain.
const (
	EmptyRetire = "retire" // retire expired empty trains automatically
	EmptyKeep   = "keep"   // leave expired empty trains alone
)

// AutoResolve values for Schedule.AutoResolve.
const (
	AutoResolveOff        = "off"        // pause on conflict (default)
	AutoResolveMechanical = "mechanical" // deterministic safe merges only (no LLM)
	AutoResolveAgent      = "agent"      // deterministic merges first, then worker agent with guardrails
)

// Default conflict auto-resolution bounds.
const (
	DefaultAutoResolveMaxFiles = 5
	DefaultAutoResolveMaxSteps = 8
	DefaultAutoResolveTimeout  = 10 * time.Minute
)

// Schedule configures fixed-cadence rolling trains and timed/capacity cutoffs.
// Default: 1h windows aligned to the machine's local timezone (00/01/02/.../23),
// unrestricted stacking (max_stack_depth: 0), auto-seal on full train
// (seal_at_units: 8), full automatic cutoff (seal -> check --train -> coupling
// -> dispatch), empty expired trains retired, and automatic rollover on board.
type Schedule struct {
	Enabled              *bool    `yaml:"enabled" json:"enabled,omitempty"`
	Interval             Duration `yaml:"interval" json:"interval"`
	Timezone             string   `yaml:"timezone" json:"timezone,omitempty"`
	MaxStackDepth        int      `yaml:"max_stack_depth" json:"max_stack_depth,omitempty"`
	SealAtUnits          *int     `yaml:"seal_at_units" json:"seal_at_units,omitempty"`
	CutoffAction         string   `yaml:"cutoff_action" json:"cutoff_action,omitempty"`
	EmptyTrain           string   `yaml:"empty_train" json:"empty_train,omitempty"`
	AutoRollover         *bool    `yaml:"auto_rollover" json:"auto_rollover,omitempty"`
	AutoBoardReady       *bool    `yaml:"auto_board_ready" json:"auto_board_ready,omitempty"`
	AutoOpenForReady     *bool    `yaml:"auto_open_for_ready" json:"auto_open_for_ready,omitempty"`
	AutoRerunFailedCI    *bool    `yaml:"auto_rerun_failed_ci" json:"auto_rerun_failed_ci,omitempty"`
	AutoEvictFailedCI    *bool    `yaml:"auto_evict_failed_ci" json:"auto_evict_failed_ci,omitempty"`
	AutoEvictFailedCheck *bool    `yaml:"auto_evict_failed_check" json:"auto_evict_failed_check,omitempty"`
	RerunGracePeriod     Duration `yaml:"rerun_grace_period" json:"rerun_grace_period,omitempty"`
	AutoResolve          string   `yaml:"auto_resolve" json:"auto_resolve,omitempty"`
	AutoResolveMaxFiles  int      `yaml:"auto_resolve_max_files" json:"auto_resolve_max_files,omitempty"`
	AutoResolveMaxSteps  int      `yaml:"auto_resolve_max_steps" json:"auto_resolve_max_steps,omitempty"`
	AutoResolveTimeout   Duration `yaml:"auto_resolve_timeout" json:"auto_resolve_timeout,omitempty"`
	AutoResolveRunner    string   `yaml:"auto_resolve_runner" json:"auto_resolve_runner,omitempty"`
	AutoResolveModel     string   `yaml:"auto_resolve_model" json:"auto_resolve_model,omitempty"`
	AlertCmd             string   `yaml:"alert_cmd" json:"alert_cmd,omitempty"`
}

// DefaultScheduleInterval is the default fixed cadence (1 hour per train).
const DefaultScheduleInterval = 1 * time.Hour

// DefaultSealAtUnits is the default unit count at which a collecting train
// auto-seals for dispatch without waiting for its time window to expire.
const DefaultSealAtUnits = 8

// DefaultRerunGracePeriod is the minimum time patrol waits after triggering a
// remote CI rerun before treating a still-failing status (without newer check
// timestamps) as a second failure.
const DefaultRerunGracePeriod = 5 * time.Minute

func (s *Schedule) setDefaults() {
	if s.Interval == 0 {
		s.Interval = Duration(DefaultScheduleInterval)
	}
	if s.CutoffAction == "" {
		s.CutoffAction = CutoffDispatch
	}
	if s.EmptyTrain == "" {
		s.EmptyTrain = EmptyRetire
	}
	if s.AutoResolve == "" {
		s.AutoResolve = AutoResolveOff
	}
	if s.AutoResolveMaxFiles == 0 {
		s.AutoResolveMaxFiles = DefaultAutoResolveMaxFiles
	}
	if s.AutoResolveMaxSteps == 0 {
		s.AutoResolveMaxSteps = DefaultAutoResolveMaxSteps
	}
	if s.AutoResolveTimeout == 0 {
		s.AutoResolveTimeout = Duration(DefaultAutoResolveTimeout)
	}
}

// SealAtUnitsLimit returns the configured unit threshold for capacity auto-seal
// (DefaultSealAtUnits when unset; 0 disables early unit-count sealing).
func (s Schedule) SealAtUnitsLimit() int {
	if s.SealAtUnits != nil {
		return *s.SealAtUnits
	}
	return DefaultSealAtUnits
}

// EffectiveSealAtUnits returns the active full-train seal threshold given the
// dynamic budgets.train_capacity limit: the smaller positive bound, or 0 when
// both are disabled.
func (s Schedule) EffectiveSealAtUnits(trainCapLimit int) int {
	n := s.SealAtUnitsLimit()
	switch {
	case n > 0 && trainCapLimit > 0:
		if n < trainCapLimit {
			return n
		}
		return trainCapLimit
	case n > 0:
		return n
	case trainCapLimit > 0:
		return trainCapLimit
	default:
		return 0
	}
}

// IsEnabled reports whether fixed-cadence timed windows are enabled.
func (s Schedule) IsEnabled() bool {
	if s.Enabled != nil {
		return *s.Enabled
	}
	return s.Interval.D() > 0
}

// AutoRolloverEnabled reports whether spawn/board automatically retire expired
// empty trains or seal expired non-empty trains and open the current window.
func (s Schedule) AutoRolloverEnabled() bool {
	if !s.IsEnabled() {
		return false
	}
	if s.AutoRollover != nil {
		return *s.AutoRollover
	}
	return true
}

// AutoBoardReadyEnabled reports whether `patrol --cutoff` boards already-ready
// open units right before sealing a due train (default: true).
func (s Schedule) AutoBoardReadyEnabled() bool {
	if !s.IsEnabled() {
		return false
	}
	if s.AutoBoardReady != nil {
		return *s.AutoBoardReady
	}
	return true
}

// AutoOpenForReadyEnabled reports whether `patrol --cutoff` opens the current
// scheduled collecting train automatically when none exists, stack depth has
// room, and open units are already ready to board (default: false).
func (s Schedule) AutoOpenForReadyEnabled() bool {
	if !s.IsEnabled() {
		return false
	}
	if s.AutoOpenForReady != nil {
		return *s.AutoOpenForReady
	}
	return false
}

// AutoRerunFailedCIEnabled reports whether `patrol` automatically reruns
// failed remote CI jobs once per (train, head SHA) to filter transient flakes
// (default: true).
func (s Schedule) AutoRerunFailedCIEnabled() bool {
	if s.AutoRerunFailedCI != nil {
		return *s.AutoRerunFailedCI
	}
	return true
}

// AutoEvictFailedCIEnabled reports whether `patrol --cutoff` automatically
// evicts uniquely attributed poison-pill units when a dispatched PR still fails
// remote CI after an auto-rerun (default: true).
func (s Schedule) AutoEvictFailedCIEnabled() bool {
	if s.AutoEvictFailedCI != nil {
		return *s.AutoEvictFailedCI
	}
	return true
}

// AutoEvictFailedCheckEnabled reports whether `patrol --cutoff` automatically
// evicts bisect-confirmed strict-subset culprit units when a sealed train's
// local check fails (default: true; opt out via policy
// schedule.auto_evict_failed_check: false).
func (s Schedule) AutoEvictFailedCheckEnabled() bool {
	if s.AutoEvictFailedCheck != nil {
		return *s.AutoEvictFailedCheck
	}
	return true
}

// RerunGraceDuration returns the grace window after triggering a CI rerun
// before treating a failing check snapshot without newer timestamps as a second
// failure (default: 5m).
func (s Schedule) RerunGraceDuration() time.Duration {
	if s.RerunGracePeriod > 0 {
		return s.RerunGracePeriod.D()
	}
	return DefaultRerunGracePeriod
}

// AutoResolveMode returns the configured conflict auto-resolution mode
// ("off", "mechanical", or "agent").
func (s Schedule) AutoResolveMode() string {
	switch strings.TrimSpace(s.AutoResolve) {
	case AutoResolveMechanical:
		return AutoResolveMechanical
	case AutoResolveAgent:
		return AutoResolveAgent
	default:
		return AutoResolveOff
	}
}

// Location returns the timezone used to align train windows.
// Empty or "Local" uses the machine's local timezone (time.Local).
func (s Schedule) Location() (*time.Location, error) {
	tz := strings.TrimSpace(s.Timezone)
	if tz == "" || strings.EqualFold(tz, "local") {
		return time.Local, nil
	}
	return time.LoadLocation(tz)
}

func (s *Schedule) validate(pr *problems) {
	if s.Enabled != nil && !*s.Enabled {
		return
	}
	d := s.Interval.D()
	if d <= 0 {
		pr.add("schedule.interval", "must be positive (set schedule.enabled: false to disable)")
	} else if d < 15*time.Minute || d > 24*time.Hour {
		pr.add("schedule.interval", "must be between 15m and 24h, got %s", d)
	} else if (24*time.Hour)%d != 0 {
		pr.add("schedule.interval", "%s must divide 24h evenly (e.g. 1h, 2h, 4h, 6h, 8h, 12h, 24h)", d)
	}
	if _, err := s.Location(); err != nil {
		pr.add("schedule.timezone", "invalid timezone %q: %v", s.Timezone, err)
	}
	switch s.CutoffAction {
	case "", CutoffDispatch, CutoffSeal:
	default:
		pr.add("schedule.cutoff_action", "must be %q or %q, got %q", CutoffDispatch, CutoffSeal, s.CutoffAction)
	}
	switch s.EmptyTrain {
	case "", EmptyRetire, EmptyKeep:
	default:
		pr.add("schedule.empty_train", "must be %q or %q, got %q", EmptyRetire, EmptyKeep, s.EmptyTrain)
	}
	switch s.AutoResolve {
	case "", AutoResolveOff, AutoResolveMechanical, AutoResolveAgent:
	default:
		pr.add("schedule.auto_resolve", "must be %q, %q, or %q, got %q", AutoResolveOff, AutoResolveMechanical, AutoResolveAgent, s.AutoResolve)
	}
	if s.MaxStackDepth < 0 {
		pr.add("schedule.max_stack_depth", "must be non-negative (0 = unlimited), got %d", s.MaxStackDepth)
	}
	if s.SealAtUnits != nil && *s.SealAtUnits < 0 {
		pr.add("schedule.seal_at_units", "must be non-negative (0 = disabled), got %d", *s.SealAtUnits)
	}
	if s.AutoResolveMaxFiles < 0 {
		pr.add("schedule.auto_resolve_max_files", "must be non-negative, got %d", s.AutoResolveMaxFiles)
	}
	if s.AutoResolveMaxSteps < 0 {
		pr.add("schedule.auto_resolve_max_steps", "must be non-negative, got %d", s.AutoResolveMaxSteps)
	}
	if s.AutoResolveTimeout < 0 {
		pr.add("schedule.auto_resolve_timeout", "negative timeout")
	}
	if s.RerunGracePeriod < 0 {
		pr.add("schedule.rerun_grace_period", "negative duration")
	}
}

// Window computes the aligned cadence window [start, end) containing now and
// its default branch suffix label.
//
// For the default 1h interval in Local time:
//   - 00:00..01:00 -> MMDD-00, end 01:00
//   - 01:00..02:00 -> MMDD-01, end 02:00
//   - ...
//   - 23:00..24:00 -> MMDD-23, end next day 00:00
//
// When disabled, start and end are zero and label falls back to MMDD.
func (s Schedule) Window(now time.Time) (start, end time.Time, label string) {
	loc, err := s.Location()
	if err != nil {
		loc = time.Local
	}
	t := now.In(loc)
	if !s.IsEnabled() {
		return time.Time{}, time.Time{}, t.Format("0102")
	}
	d := s.Interval.D()
	if d <= 0 {
		d = DefaultScheduleInterval
	}
	y, m, day := t.Date()
	if d%time.Hour == 0 {
		stepH := int(d / time.Hour)
		if stepH <= 0 || 24%stepH != 0 {
			stepH = 1
		}
		slotH := (t.Hour() / stepH) * stepH
		start = time.Date(y, m, day, slotH, 0, 0, 0, loc)
		end = time.Date(y, m, day, slotH+stepH, 0, 0, 0, loc)
		if stepH >= 24 {
			return start, end, start.Format("0102")
		}
		return start, end, start.Format("0102-15")
	}
	stepM := int(d / time.Minute)
	if stepM <= 0 || (24*60)%stepM != 0 {
		stepM = 60
	}
	totalM := t.Hour()*60 + t.Minute()
	slotM := (totalM / stepM) * stepM
	start = time.Date(y, m, day, slotM/60, slotM%60, 0, 0, loc)
	endM := slotM + stepM
	end = time.Date(y, m, day, endM/60, endM%60, 0, 0, loc)
	return start, end, start.Format("0102-1504")
}
