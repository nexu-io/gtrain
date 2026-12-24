package state

import (
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
)

func TestFindingQueries(t *testing.T) {
	s := New()
	s.Units["u"] = &Unit{Name: "u", ReviewHistory: []ReviewEntry{
		{Content: "aaaaaaa", Verdict: model.VerdictBlock, Reviewer: "codex:gpt-6.1-terra"},
		{Content: "bbbbbbb", Verdict: model.VerdictPass, Reviewer: "claude:haiku"},
	}}
	cause := "0190f000-0000-7000-8000-000000000001/review-convergence/"
	for _, f := range []*Finding{
		{ID: cause + "10", Unit: "u", Class: model.FindingBlocker, Status: "open", Where: "j.go:10"},
		{ID: cause + "2", Unit: "u", Class: model.FindingBlocker, Status: "open", Where: "b.go:2"},
		{ID: cause + "3", Unit: "u", Class: model.FindingBlocker, Status: "resolved", Resolution: model.ResolutionFixed, Where: "c.go:3", Repro: "go test ./c"},
		{ID: cause + "4", Unit: "u", Class: model.FindingBlocker, Status: "resolved", Resolution: model.ResolutionRefuted, Where: "d.go:4", Repro: "go test ./d"},
		{ID: cause + "5", Unit: "other", Class: model.FindingBlocker, Status: "open"},
	} {
		s.Findings[f.ID] = f
	}
	open := s.OpenBlockers("u")
	if len(open) != 2 || open[0].Where != "b.go:2" || open[1].Where != "j.go:10" {
		t.Fatalf("raise order: %+v", open)
	}
	if rc := s.RegressionChecks("u"); len(rc) != 1 || rc[0].Run != "go test ./c" || rc[0].Name != "regression: c.go:3" {
		t.Fatalf("regressions: %+v", rc)
	}
	// Duplicate (where, run) is deduplicated; distinct repros at the same line
	// get disambiguated step names so their receipts never overwrite each other.
	s.Findings[cause+"6"] = &Finding{ID: cause + "6", Unit: "u", Class: model.FindingBlocker, Status: "resolved", Resolution: model.ResolutionFixed, Where: "c.go:3", Repro: "go test ./c"}
	s.Findings[cause+"7"] = &Finding{ID: cause + "7", Unit: "u", Class: model.FindingBlocker, Status: "resolved", Resolution: model.ResolutionFixed, Where: "c.go:3", Repro: "go test ./c -run TestTwo"}
	s.Findings[cause+"8"] = &Finding{ID: cause + "8", Unit: "u", Class: model.FindingBlocker, Status: "resolved", Resolution: model.ResolutionPassed, Where: "c.go:3", Repro: "go test ./c -run TestThree"}
	rc := s.RegressionChecks("u")
	if len(rc) != 3 ||
		rc[0].Name != "regression: c.go:3" || rc[0].Run != "go test ./c" ||
		rc[1].Name != "regression: c.go:3 #2" || rc[1].Run != "go test ./c -run TestTwo" ||
		rc[2].Name != "regression: c.go:3 #3" || rc[2].Run != "go test ./c -run TestThree" {
		t.Fatalf("disambiguated regressions: %+v", rc)
	}
	// The scouting tier comes from the model configuration; the state takes
	// it as a predicate.
	haiku := func(r string) bool { return strings.Contains(strings.ToLower(r), "haiku") }
	if s.L1Status("u", "aaaaaaa", haiku) != model.FAIL || s.L1Status("u", "bbbbbbb", haiku) != model.UNKNOWN || s.L1Status("u", "ccccccc", haiku) != model.UNKNOWN {
		t.Fatal("L1 status: a haiku pass signs nothing off, other content is unknown")
	}
	if s.L1Status("u", "bbbbbbb", nil) == model.UNKNOWN {
		t.Fatal("L1 status: without a scouting predicate the haiku pass counts")
	}
}

// Findings of an L2 review belong to the train, and they, not the
// reviewer's verdict, decide its L2 evidence.
func TestTrainFindingsAndL2Status(t *testing.T) {
	s := New()
	tr := &Train{Branch: "train/1"}
	s.Trains["train/1"] = tr
	cause := "0190f000-0000-7000-8000-000000000001/review-convergence/"
	blocker := &Finding{ID: cause + "1", Train: "train/1", Class: model.FindingBlocker, Status: "open", Where: "a.go:1"}
	s.Findings[blocker.ID] = blocker
	s.Findings[cause+"2"] = &Finding{ID: cause + "2", Train: "train/1", Class: model.FindingSuggestion, Status: "open"}
	s.Findings[cause+"3"] = &Finding{ID: cause + "3", Train: "train/2", Class: model.FindingBlocker, Status: "open"}
	s.Findings[cause+"4"] = &Finding{ID: cause + "4", Unit: "u", Class: model.FindingBlocker, Status: "open"}
	if open := s.OpenTrainBlockers("train/1"); len(open) != 1 || open[0] != blocker || len(s.OpenTrainBlockers("")) != 0 || len(s.OpenBlockers("")) != 0 {
		t.Fatalf("train blockers: %+v", open)
	}
	if s.L2Status(tr) != model.UNKNOWN {
		t.Fatal("no review: unknown")
	}
	for _, c := range []struct {
		name      string
		verdict   string
		accounted bool
		open      bool
		want      model.Result
	}{
		{"block with an open blocker", model.VerdictBlock, true, true, model.FAIL},
		{"pass that left a blocker open", model.VerdictPass, true, true, model.FAIL},
		{"block whose findings do not block", model.VerdictBlock, true, false, model.PASS},
		{"block in prose only stands", model.VerdictBlock, false, false, model.FAIL},
		{"pass", model.VerdictPass, false, false, model.PASS},
		{"incomplete", model.VerdictIncomplete, false, false, model.UNKNOWN},
	} {
		tr.Coupling = Coupling{Verdict: c.verdict, Accounted: c.accounted}
		blocker.Status = "resolved"
		if c.open {
			blocker.Status = "open"
		}
		if got := s.L2Status(tr); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
