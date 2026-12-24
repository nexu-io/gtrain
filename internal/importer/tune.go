package importer

import (
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
)

// ReviewerTune summarizes one reviewer's latency, failure rate, and validity.
type ReviewerTune struct {
	Reviewer     string        `json:"reviewer"`
	Runs         int           `json:"runs"`
	Failures     int           `json:"failures"`
	MedianSec    float64       `json:"median_sec"`
	BlockerValid *ValidityStat `json:"blocker_valid,omitempty"`
}

// TuneReport is the output of `gtrain stats --tune`.
type TuneReport struct {
	Reviewers       []ReviewerTune `json:"reviewers"`
	Recommendations []string       `json:"recommendations"`
	AuditSample     []string       `json:"audit_sample"`
}

// ComputeTune analyzes the event log to surface top tuning recommendations
// (max 3) and a deterministic sample of recently PASSed units for spot-checking.
func ComputeTune(events []model.Event, now time.Time) TuneReport {
	base := ComputeStats(events, now)
	durs := map[string][]float64{}
	fails := map[string]int{}
	var passedUnits []string
	seenPass := map[string]bool{}

	for _, ev := range events {
		switch ev.Type {
		case model.TypeReviewFinished:
			p, err := model.Decode[model.ReviewFinished](ev)
			if err != nil || p.Overtaken || p.Recorded || p.Auto {
				continue
			}
			if p.Reviewer != "" && p.Elapsed > 0 {
				durs[p.Reviewer] = append(durs[p.Reviewer], p.Elapsed)
			}
			if p.Level == model.ReviewL1 && p.Verdict == model.VerdictPass && ev.Subject.Kind == model.KindUnit {
				if !seenPass[ev.Subject.Name] {
					seenPass[ev.Subject.Name] = true
					passedUnits = append(passedUnits, ev.Subject.Name)
				}
			}
		case model.TypeReviewFailed:
			p, err := model.Decode[model.ReviewFailed](ev)
			if err != nil {
				continue
			}
			key := "unknown"
			if p.TimedOut {
				key = "timeout"
			}
			fails[key]++
		}
	}

	byRev := map[string]ValidityStat{}
	if base.Metrics.BlockerValidity != nil {
		byRev = base.Metrics.BlockerValidity.Reviewers
	}
	names := map[string]bool{}
	for k := range durs {
		names[k] = true
	}
	for k := range byRev {
		names[k] = true
	}
	var sortedNames []string
	for k := range names {
		sortedNames = append(sortedNames, k)
	}
	sort.Strings(sortedNames)

	var report TuneReport
	for _, name := range sortedNames {
		ds := durs[name]
		sort.Float64s(ds)
		med := 0.0
		if len(ds) > 0 {
			med = ds[len(ds)/2]
		}
		rt := ReviewerTune{Reviewer: name, Runs: len(ds), MedianSec: med}
		if r, ok := byRev[name]; ok {
			cp := r
			rt.BlockerValid = &cp
		}
		report.Reviewers = append(report.Reviewers, rt)
	}

	// Up to 3 concrete tuning recommendations.
	addRec := func(s string) {
		if len(report.Recommendations) < 3 {
			report.Recommendations = append(report.Recommendations, s)
		}
	}
	for _, rt := range report.Reviewers {
		if rt.BlockerValid != nil && rt.BlockerValid.Raised >= 10 {
			pct := 100 * rt.BlockerValid.Fixed / rt.BlockerValid.Raised
			if pct < 65 {
				addRec(fmt.Sprintf("Low blocker validity on %s (%d%%, %d/%d): lower reasoning tier, enable --verify, or switch default reviewer.",
					rt.Reviewer, pct, rt.BlockerValid.Fixed, rt.BlockerValid.Raised))
			}
		}
		if rt.Runs >= 5 && rt.MedianSec > 360 {
			addRec(fmt.Sprintf("Slow reviewer %s (median %.0fs over %d runs): use S-tier medium/low default or strip heavy MCP/plugins.",
				rt.Reviewer, rt.MedianSec, rt.Runs))
		}
	}
	if totalFail := fails["timeout"] + fails["unknown"]; totalFail >= 5 {
		addRec(fmt.Sprintf("High review failure count (%d total, %d timeouts): check reviewer CLI auth/network and keep fallback enabled.",
			totalFail, fails["timeout"]))
	}

	// Deterministic PASS audit sample: take up to 3 evenly spaced from the last 15 passed units.
	recent := passedUnits
	if len(recent) > 15 {
		recent = recent[len(recent)-15:]
	}
	if len(recent) <= 3 {
		report.AuditSample = recent
	} else {
		step := len(recent) / 3
		for i := 0; i < 3; i++ {
			report.AuditSample = append(report.AuditSample, recent[len(recent)-1-i*step])
		}
	}
	return report
}

// Text prints the tuning report.
func (r TuneReport) Text(w io.Writer) error {
	fmt.Fprintln(w, "Reviewer Tuning Summary:")
	for _, rt := range r.Reviewers {
		val := "-"
		if rt.BlockerValid != nil && rt.BlockerValid.Raised > 0 {
			val = fmt.Sprintf("%d%% (%d/%d)", 100*rt.BlockerValid.Fixed/rt.BlockerValid.Raised, rt.BlockerValid.Fixed, rt.BlockerValid.Raised)
		}
		fmt.Fprintf(w, "  %-36s runs=%3d  med=%4.0fs  validity=%s\n", rt.Reviewer, rt.Runs, rt.MedianSec, val)
	}
	fmt.Fprintln(w, "\nRecommendations (max 3):")
	if len(r.Recommendations) == 0 {
		fmt.Fprintln(w, "  (none — reviewer metrics are within healthy bounds)")
	} else {
		for i, rec := range r.Recommendations {
			fmt.Fprintf(w, "  %d. %s\n", i+1, rec)
		}
	}
	fmt.Fprintln(w, "\nPASS Audit Sample (spot-check for missed bugs):")
	if len(r.AuditSample) == 0 {
		fmt.Fprintln(w, "  (no recent PASS units)")
	} else {
		for _, u := range r.AuditSample {
			fmt.Fprintf(w, "  - %s\n", u)
		}
	}
	return nil
}
