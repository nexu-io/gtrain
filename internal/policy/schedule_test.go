package policy

import (
	"testing"
	"time"
)

func TestScheduleDefaultsAndWindow(t *testing.T) {
	p := Default()
	if !p.Schedule.IsEnabled() || p.Schedule.Interval.D() != 1*time.Hour {
		t.Fatalf("default schedule: %+v", p.Schedule)
	}
	if p.Schedule.MaxStackDepth != 0 || p.Schedule.SealAtUnitsLimit() != DefaultSealAtUnits {
		t.Fatalf("default stacking/capacity: %+v", p.Schedule)
	}
	if p.Schedule.CutoffAction != CutoffDispatch || p.Schedule.EmptyTrain != EmptyRetire || !p.Schedule.AutoRolloverEnabled() || !p.Schedule.AutoEvictFailedCheckEnabled() {
		t.Fatalf("default schedule actions: %+v", p.Schedule)
	}
	if p.Schedule.AutoResolveMode() != AutoResolveOff || p.Schedule.AutoResolveMaxFiles != DefaultAutoResolveMaxFiles ||
		p.Schedule.AutoResolveMaxSteps != DefaultAutoResolveMaxSteps || p.Schedule.AutoResolveTimeout.D() != DefaultAutoResolveTimeout ||
		p.Schedule.AutoOpenForReadyEnabled() {
		t.Fatalf("default auto-resolve schedule: %+v", p.Schedule)
	}
	loc, err := p.Schedule.Location()
	if err != nil || loc != time.Local {
		t.Fatalf("default location = %v, %v; want Local", loc, err)
	}

	tz := time.FixedZone("CST", 8*3600)
	s := Schedule{Interval: Duration(1 * time.Hour), Timezone: "Asia/Shanghai"}
	cases := []struct {
		at        time.Time
		wantLabel string
		wantEnd   time.Time
	}{
		{time.Date(2026, 11, 19, 0, 0, 0, 0, tz), "1119-00", time.Date(2026, 11, 19, 1, 0, 0, 0, tz)},
		{time.Date(2026, 11, 19, 0, 59, 59, 0, tz), "1119-00", time.Date(2026, 11, 19, 1, 0, 0, 0, tz)},
		{time.Date(2026, 11, 19, 8, 15, 0, 0, tz), "1119-08", time.Date(2026, 11, 19, 9, 0, 0, 0, tz)},
		{time.Date(2026, 11, 19, 15, 30, 0, 0, tz), "1119-15", time.Date(2026, 11, 19, 16, 0, 0, 0, tz)},
		{time.Date(2026, 11, 19, 23, 0, 0, 0, tz), "1119-23", time.Date(2026, 11, 20, 0, 0, 0, 0, tz)},
		{time.Date(2026, 11, 19, 23, 59, 0, 0, tz), "1119-23", time.Date(2026, 11, 20, 0, 0, 0, 0, tz)},
	}
	for _, tc := range cases {
		start, end, label := s.Window(tc.at)
		if label != tc.wantLabel || !end.Equal(tc.wantEnd) || !end.After(start) {
			t.Errorf("Window(%s) = (%s, %s, %q), want end %s label %q",
				tc.at.Format(time.RFC3339), start.Format(time.RFC3339), end.Format(time.RFC3339), label, tc.wantEnd.Format(time.RFC3339), tc.wantLabel)
		}
	}

	off := false
	disabled := Schedule{Enabled: &off, Interval: Duration(4 * time.Hour), Timezone: "UTC"}
	st, en, lbl := disabled.Window(time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC))
	if !st.IsZero() || !en.IsZero() || lbl != "1119" {
		t.Fatalf("disabled window = (%v, %v, %q)", st, en, lbl)
	}
}

func TestScheduleValidation(t *testing.T) {
	for name, doc := range map[string]string{
		"non-divisor":     "version: 1\nschedule:\n  interval: 5h\n",
		"too-short":       "version: 1\nschedule:\n  interval: 5m\n",
		"bad-tz":          "version: 1\nschedule:\n  timezone: Mars/Olympus\n",
		"bad-cutoff":      "version: 1\nschedule:\n  cutoff_action: explode\n",
		"bad-empty":       "version: 1\nschedule:\n  empty_train: delete\n",
		"bad-autoresolve": "version: 1\nschedule:\n  auto_resolve: magic\n",
		"neg-max-files":   "version: 1\nschedule:\n  auto_resolve_max_files: -1\n",
		"neg-max-steps":   "version: 1\nschedule:\n  auto_resolve_max_steps: -1\n",
		"neg-timeout":     "version: 1\nschedule:\n  auto_resolve_timeout: -5s\n",
		"neg-stack-depth": "version: 1\nschedule:\n  max_stack_depth: -1\n",
		"neg-seal-units":  "version: 1\nschedule:\n  seal_at_units: -1\n",
	} {
		if _, err := Parse([]byte(doc), name, true); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}
	okDoc := "version: 1\nschedule:\n  interval: 2h\n  timezone: Local\n  max_stack_depth: 0\n  seal_at_units: 6\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_rollover: true\n  auto_open_for_ready: true\n  auto_evict_failed_check: false\n  auto_resolve: agent\n  auto_resolve_max_files: 6\n  auto_resolve_max_steps: 4\n  auto_resolve_timeout: 5m\n"
	parsed, err := Parse([]byte(okDoc), "ok", true)
	if err != nil {
		t.Fatalf("valid schedule rejected: %v", err)
	}
	if parsed.Schedule.AutoResolveMode() != AutoResolveAgent || !parsed.Schedule.AutoOpenForReadyEnabled() ||
		parsed.Schedule.AutoEvictFailedCheckEnabled() ||
		parsed.Schedule.SealAtUnitsLimit() != 6 || parsed.Schedule.EffectiveSealAtUnits(4) != 4 || parsed.Schedule.EffectiveSealAtUnits(12) != 6 {
		t.Fatalf("parsed schedule = %+v", parsed.Schedule)
	}
}
