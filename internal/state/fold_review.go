package state

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
)

// Folds of review and finding events.

func init() {
	Register(model.TypeReviewStarted, foldReviewStarted)
	Register(model.TypeReviewFinished, foldReviewFinished)
	Register(model.TypeReviewFailed, foldReviewFailed)
	Register(model.TypeFindingRaised, foldFindingRaised)
	Register(model.TypeFindingResolved, foldFindingResolved)
	Register(model.TypeFindingReclassified, foldFindingReclassified)
}

func foldReviewStarted(s *State, ev model.Event) error {
	p, err := model.Decode[model.ReviewStarted](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	goUnit(u)
	u.ReviewRunning = &ReviewRunning{SHA: p.SHA, PID: p.PID, At: pyAt(ev), Log: p.Log}
	return nil
}

func foldReviewFinished(s *State, ev model.Event) error {
	p, err := model.Decode[model.ReviewFinished](ev)
	if err != nil {
		return err
	}
	switch p.Level {
	case model.ReviewL1:
		u, err := s.unitOf(ev)
		if err != nil {
			return err
		}
		goUnit(u)
		findings := p.Findings
		if findings == nil {
			findings = []model.ReviewFinding{}
		}
		// The ledger recomputes the round at record time.
		entry := ReviewEntry{
			Round: len(u.ReviewHistory) + 1, SHA: p.SHA, ReviewedSHA: p.ReviewedSHA, Verdict: p.Verdict,
			Reviewer: p.Reviewer, Summary: p.Summary, Findings: findings, ReportPath: p.ReportPath,
			At: pyAt(ev), Content: ev.Content, Event: ev.ID, PatchFingerprint: p.PatchFingerprint,
		}
		if p.Overtaken {
			// History only: its findings were not derived, so it neither
			// decides its tree nor spends a review head.
			entry.Content = ""
		}
		u.ReviewHistory = append(u.ReviewHistory, entry)
		if !p.Overtaken {
			e := entry
			u.Review = &e
		}
		if u.ReviewRunning != nil && p.PID != 0 && u.ReviewRunning.PID == p.PID {
			u.ReviewRunning = nil
		}
		if (p.Verdict == model.VerdictPass || p.Verdict == model.VerdictBlock) && entry.Content != "" {
			u.ReviewHeads = addUnique(u.ReviewHeads, ev.Content)
		}
		if !p.Background {
			s.touch(u, ev.Actor, "review", pyAt(ev), "")
		}
	case model.ReviewL2:
		t, err := s.trainOf(ev)
		if err != nil {
			return err
		}
		if p.Overtaken {
			return nil // a newer review was recorded first: history only
		}
		goTrain(t)
		// A BLOCK is accounted for by its FINDING lines: the rule turned
		// them into findings, and the open blockers decide. One that names
		// no finding stands as a block, whatever its PRIOR lines closed.
		c := Coupling{SHA: p.SHA, Verdict: p.Verdict, Summary: p.Summary, ReportPath: p.ReportPath, At: pyAt(ev), Content: ev.Content, Event: ev.ID, Reviewer: p.Reviewer,
			Accounted: p.Converges && len(p.Items) > 0}
		// A decided review is the one the next round continues from, also
		// one recorded before the convergence rule (its report and commit
		// are context all the same). Only a review under the rule is a
		// round and spends a head; the automatic pass of a single-unit
		// train reviews nothing.
		if (p.Verdict == model.VerdictPass || p.Verdict == model.VerdictBlock) && !p.Auto {
			if p.Converges {
				c.Round = 1
				if prev := t.CouplingPrev; prev != nil {
					c.Round = prev.Round + 1
				}
				if ev.Content != "" {
					t.CouplingHeads = addUnique(t.CouplingHeads, ev.Content)
				}
			}
			prev := c
			t.CouplingPrev = &prev
		}
		t.Coupling = c
	default:
		return fmt.Errorf("unknown review level %q", p.Level)
	}
	return nil
}

func foldReviewFailed(s *State, ev model.Event) error {
	p, err := model.Decode[model.ReviewFailed](ev)
	if err != nil {
		return err
	}
	if p.Level != model.ReviewL1 {
		return nil
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	if u.ReviewRunning != nil && p.PID != 0 && u.ReviewRunning.PID == p.PID {
		goUnit(u)
		u.ReviewRunning = nil
	}
	return nil
}

func foldFindingRaised(s *State, ev model.Event) error {
	p, err := model.Decode[model.FindingRaised](ev)
	if err != nil {
		return err
	}
	// A finding of an L2 review belongs to the train, not to one unit.
	unit, train := ev.Subject.Name, ""
	if ev.Subject.Kind == model.KindTrain {
		if _, err := s.trainOf(ev); err != nil {
			return err
		}
		unit, train = "", ev.Subject.Name
	} else if _, err := s.unitOf(ev); err != nil {
		return err
	}
	s.Findings[ev.ID] = &Finding{
		ID: ev.ID, Unit: unit, Train: train, Review: p.Review, Content: ev.Content, Round: p.Round,
		P: p.P, File: p.File, Line: p.Line, Where: p.Where, Title: p.Title, Trigger: p.Trigger,
		Repro: p.Repro, Category: p.Category, RealPath: p.RealPath, Class: p.Class,
		Status: "open", RaisedAt: pyAt(ev),
	}
	return nil
}

func foldFindingResolved(s *State, ev model.Event) error {
	p, err := model.Decode[model.FindingResolved](ev)
	if err != nil {
		return err
	}
	f := s.Findings[p.Finding]
	if f == nil {
		return fmt.Errorf("no finding %q", p.Finding)
	}
	f.Status, f.Resolution, f.ResolvedAt = "resolved", p.Resolution, pyAt(ev)
	return nil
}

func foldFindingReclassified(s *State, ev model.Event) error {
	p, err := model.Decode[model.FindingReclassified](ev)
	if err != nil {
		return err
	}
	f := s.Findings[p.Finding]
	if f == nil {
		return fmt.Errorf("no finding %q", p.Finding)
	}
	f.Class = p.Class
	return nil
}

// --- queries over reviews and findings -----------------------------

// lessFindingID orders finding ids by raise order: derived ids
// "<cause>/<rule>/<n>" by cause (UUIDv7, time-ordered) then n.
func lessFindingID(a, b string) bool {
	pa, na := splitDerivedID(a)
	pb, nb := splitDerivedID(b)
	if pa != pb {
		return pa < pb
	}
	return na < nb
}

func splitDerivedID(id string) (string, int) {
	i := strings.LastIndexByte(id, '/')
	if i < 0 {
		return id, 0
	}
	n, err := strconv.Atoi(id[i+1:])
	if err != nil {
		return id, 0
	}
	return id[:i], n
}

// FindingsOf returns the findings of unit in raise order, filtered by
// class and status when those are not empty.
func (s *State) FindingsOf(unit, class, status string) []*Finding {
	var out []*Finding
	for _, f := range s.Findings {
		if f.Unit == unit && f.Train == "" && (class == "" || f.Class == class) && (status == "" || f.Status == status) {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return lessFindingID(out[i].ID, out[j].ID) })
	return out
}

// OpenBlockers are the unit's findings that still block boarding.
func (s *State) OpenBlockers(unit string) []*Finding {
	return s.FindingsOf(unit, model.FindingBlocker, "open")
}

// TrainFindings returns the findings the L2 reviews of train raised, in
// raise order, filtered by class and status when those are not empty.
func (s *State) TrainFindings(train, class, status string) []*Finding {
	var out []*Finding
	for _, f := range s.Findings {
		if f.Train == train && train != "" && (class == "" || f.Class == class) && (status == "" || f.Status == status) {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return lessFindingID(out[i].ID, out[j].ID) })
	return out
}

// OpenTrainBlockers are the L2 findings that still block the train.
func (s *State) OpenTrainBlockers(train string) []*Finding {
	return s.TrainFindings(train, model.FindingBlocker, "open")
}

// L2Status is the L2 evidence of t's current content under the review
// rules, as L1Status is for a unit: UNKNOWN without a decided review of
// that content (the caller checks that Coupling is bound to it), FAIL while
// blockers are open, PASS otherwise. A BLOCK whose findings are all
// suggestions or follow-ups does not block; a BLOCK that gave no FINDING
// line (--record, imported, prose only, or PRIOR lines alone) stands, and
// so does one recorded before the convergence rule covered L2.
func (s *State) L2Status(t *Train) model.Result {
	c := t.Coupling
	if c.Verdict != model.VerdictPass && c.Verdict != model.VerdictBlock {
		return model.UNKNOWN
	}
	if len(s.OpenTrainBlockers(t.Branch)) > 0 {
		return model.FAIL
	}
	if c.Verdict == model.VerdictBlock && !c.Accounted {
		return model.FAIL
	}
	return model.PASS
}

// RegressionCheck is a repro that a fixed blocker left behind: a check
// answers from now on whether the problem recurs.
type RegressionCheck struct {
	Finding string `json:"finding"` // finding.raised id
	Name    string `json:"name"`    // "regression: <where>"
	Run     string `json:"run"`     // the repro command
}

// RegressionChecks returns the unit's regression checks in raise order.
// Identical (where, run) pairs are deduplicated; distinct repros at the
// same location receive a deterministic " #2", " #3", ... suffix so their
// step names never collide in the receipt store.
func (s *State) RegressionChecks(unit string) []RegressionCheck {
	var out []RegressionCheck
	seenPair := map[[2]string]bool{}
	whereCount := map[string]int{}
	for _, f := range s.FindingsOf(unit, "", "resolved") {
		if f.Repro == "" || (f.Resolution != model.ResolutionFixed && f.Resolution != model.ResolutionPassed) {
			continue
		}
		pair := [2]string{f.Where, f.Repro}
		if seenPair[pair] {
			continue
		}
		seenPair[pair] = true
		whereCount[f.Where]++
		name := "regression: " + f.Where
		if whereCount[f.Where] > 1 {
			name = fmt.Sprintf("regression: %s #%d", f.Where, whereCount[f.Where])
		}
		out = append(out, RegressionCheck{Finding: f.ID, Name: name, Run: f.Repro})
	}
	return out
}

// Overtaken reports whether the entry is a background review that
// finished after a newer review was recorded. The fold keeps such an entry
// without content (Go entries always carry one; imported legacy entries
// carry no event id), so it decides nothing.
func (e *ReviewEntry) Overtaken() bool { return e.Event != "" && e.Content == "" }

// DecidedReview returns the latest L1 review of unit at content with a
// pass or block verdict by a reviewer that may sign off, or nil. scouting
// names the reviewers that may not (the model configuration's scouting
// tier); nil bars none.
func (s *State) DecidedReview(unit, content string, scouting func(string) bool) *ReviewEntry {
	u := s.Units[unit]
	if u == nil || content == "" {
		return nil
	}
	// Overtaken reviews carry no content, so they never decide.
	for i := len(u.ReviewHistory) - 1; i >= 0; i-- {
		e := &u.ReviewHistory[i]
		if e.Content == content && (e.Verdict == model.VerdictPass || e.Verdict == model.VerdictBlock) && (scouting == nil || !scouting(e.Reviewer)) {
			return e
		}
	}
	return nil
}

// L1Status is the L1 evidence of unit at content under the review rules:
// UNKNOWN without a decided review of that content, FAIL while blockers are
// open, PASS otherwise. A BLOCK verdict whose findings are all suggestions
// does not block.
func (s *State) L1Status(unit, content string, scouting func(string) bool) model.Result {
	if s.DecidedReview(unit, content, scouting) == nil {
		return model.UNKNOWN
	}
	if len(s.OpenBlockers(unit)) > 0 {
		return model.FAIL
	}
	return model.PASS
}
