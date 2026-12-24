package state

import (
	"fmt"
	"math"
	"slices"

	"github.com/nexu-io/gtrain/internal/model"
)

// Fold of check.finished.

func init() {
	Register(model.TypeCheckFinished, foldCheckFinished)
}

// updateSteps updates reusable check records: an ok step records its pass at
// sha, a failed (or timed out) step loses its pass, reused/skipped/cancelled
// steps keep theirs.
func updateSteps(steps map[string]StepPass, p model.CheckFinished, ev model.Event) map[string]StepPass {
	if steps == nil {
		steps = map[string]StepPass{}
	}
	for _, st := range p.Steps {
		switch st.Status {
		case model.StepOK:
			steps[st.Name] = StepPass{
				Cmd: st.Cmd, SHA: p.SHA, Elapsed: math.Round(st.Elapsed*10) / 10, At: pyAt(ev),
				Content: ev.Content, DefHash: st.DefHash, Receipt: st.Receipt,
			}
		case model.StepFail, model.StepTimeout:
			delete(steps, st.Name)
		}
	}
	if len(steps) == 0 {
		return nil
	}
	return steps
}

func foldCheckFinished(s *State, ev model.Event) error {
	p, err := model.Decode[model.CheckFinished](ev)
	if err != nil {
		return err
	}
	switch p.Level {
	case model.LevelUnit:
		u, err := s.unitOf(ev)
		if err != nil {
			return err
		}
		goUnit(u)
		check := &UnitCheck{SHA: p.SHA, OK: p.OK, Commands: []string{}, Reused: []string{}, LogPath: p.LogPath, At: pyAt(ev), Content: ev.Content, Dirty: p.Dirty}
		for _, st := range p.Steps {
			switch st.Status {
			case model.StepOK, model.StepFail, model.StepTimeout:
				check.Commands = append(check.Commands, st.Cmd)
			case model.StepReused:
				check.Reused = append(check.Reused, st.Name)
			}
			if st.Receipt != "" {
				check.Receipts = append(check.Receipts, st.Receipt)
			}
		}
		u.Check = check
		if !p.Dirty {
			u.CheckSteps = updateSteps(u.CheckSteps, p, ev)
			for _, st := range p.Steps {
				if st.Status == model.StepOK {
					if u.Proved == nil {
						u.Proved = map[string][]string{}
					}
					if !slices.Contains(u.Proved[st.Name], st.Cmd) {
						u.Proved[st.Name] = append(u.Proved[st.Name], st.Cmd)
					}
				}
			}
		}
		if len(p.AddScopes) > 0 {
			u.Scopes = sortedUnion(u.Scopes, p.AddScopes)
		}
		s.touch(u, ev.Actor, "check", pyAt(ev), "")
	case model.LevelTrain:
		t, err := s.trainOf(ev)
		if err != nil {
			return err
		}
		goTrain(t)
		if p.OK {
			t.CheckedSHA, t.CheckedContent = p.SHA, ev.Content
		} else {
			t.CheckedSHA, t.CheckedContent = "", ""
		}
		t.LastCheckLog = p.LogPath
		if !p.Custom {
			t.CheckSteps = updateSteps(t.CheckSteps, p, ev)
		}
		tc := TrainCheck{Train: t.Branch, SHA: p.SHA, Content: ev.Content, OK: p.OK, At: pyAt(ev), Seq: ev.Seq, Custom: p.Custom}
		for _, st := range p.Steps {
			if st.Status == model.StepFail {
				tc.Failed = append(tc.Failed, FailedStep{Name: st.Name, DefHash: st.DefHash, Receipt: st.Receipt})
			}
		}
		s.TrainChecks = append(s.TrainChecks, tc)
	default:
		return fmt.Errorf("unknown check level %q", p.Level)
	}
	return nil
}
