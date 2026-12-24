package state

import (
	"fmt"

	"github.com/nexu-io/gtrain/internal/model"
)

// Folds of unit lifecycle and execution events.

func init() {
	Register(model.TypeUnitCreated, foldUnitCreated)
	Register(model.TypeUnitAdopted, foldUnitAdopted)
	Register(model.TypeUnitUpdated, foldUnitUpdated)
	Register(model.TypeUnitJoined, foldUnitJoined)
	Register(model.TypeUnitRunStarted, foldUnitRunStarted)
	Register(model.TypeUnitRunFinished, foldUnitRunFinished)
	Register(model.TypeUnitRetired, foldUnitRetired)
}

func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func foldUnitCreated(s *State, ev model.Event) error {
	p, err := model.Decode[model.UnitCreated](ev)
	if err != nil {
		return err
	}
	if ev.Subject.Kind != model.KindUnit {
		return fmt.Errorf("subject %s is not a unit", ev.Subject)
	}
	u := &Unit{
		Name:          ev.Subject.Name,
		Branch:        p.Branch,
		Worktree:      p.Worktree,
		ForkPoint:     p.ForkPoint,
		DependsOn:     orEmpty(p.DependsOn),
		DepsNamed:     orEmpty(p.DepsNamed),
		DepsPosition:  orEmpty(p.DepsPosition),
		DepHeads:      p.DepHeads,
		TargetTrain:   p.TargetTrain,
		Scopes:        orEmpty(p.Scopes),
		Spec:          p.Spec,
		Status:        UnitOpen,
		ReviewHistory: []ReviewEntry{},
		CreatedAt:     pyAt(ev),
		Owner:         OwnerGo,
	}
	if old := s.Units[u.Name]; old != nil {
		// A re-spawned name keeps the old unit's history.
		// Its gates, budgets and caches start afresh.
		u.ReviewHistory = append(u.ReviewHistory, old.ReviewHistory...)
		u.Contacts, u.Notes = old.Contacts, old.Notes
	}
	s.Units[u.Name] = u
	s.touch(u, ev.Actor, "spawn", pyAt(ev), "")
	return nil
}

func foldUnitAdopted(s *State, ev model.Event) error {
	p, err := model.Decode[model.UnitAdopted](ev)
	if err != nil {
		return err
	}
	if ev.Subject.Kind != model.KindUnit {
		return fmt.Errorf("subject %s is not a unit", ev.Subject)
	}
	old := s.Units[ev.Subject.Name]
	u := &Unit{
		Name:          ev.Subject.Name,
		Branch:        p.Branch,
		Worktree:      p.Worktree,
		ForkPoint:     p.ForkPoint,
		DependsOn:     orEmpty(p.DependsOn),
		DepsNamed:     orEmpty(p.DepsNamed),
		DepsPosition:  orEmpty(p.DepsPosition),
		DepHeads:      p.DepHeads,
		TargetTrain:   p.TargetTrain,
		Scopes:        orEmpty(p.Scopes),
		Status:        UnitOpen,
		ReviewHistory: []ReviewEntry{},
		CreatedAt:     pyAt(ev),
		Owner:         OwnerGo,
	}
	if old != nil {
		u.Check, u.CheckSteps, u.Proved = old.Check, old.CheckSteps, old.Proved
		u.Review, u.ReviewHistory = old.Review, old.ReviewHistory
		u.Contacts, u.Notes, u.CreatedAt = old.Contacts, old.Notes, old.CreatedAt
		u.Spec, u.ReviewHeads, u.Attempts = old.Spec, old.ReviewHeads, old.Attempts
		u.Overrides, u.Exhausted = old.Overrides, old.Exhausted
	}
	if p.Spec != nil {
		u.Spec = *p.Spec
	}
	s.Units[u.Name] = u
	s.touch(u, ev.Actor, "adopt", pyAt(ev), "")
	return nil
}

func foldUnitUpdated(s *State, ev model.Event) error {
	p, err := model.Decode[model.UnitUpdated](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	goUnit(u)
	if p.Spec != nil {
		u.Spec = *p.Spec
	}
	if p.ForkPoint != nil {
		u.ForkPoint = *p.ForkPoint
	}
	if p.TargetTrain != nil {
		u.TargetTrain = *p.TargetTrain
	}
	if len(p.AddScopes) > 0 {
		u.Scopes = sortedUnion(u.Scopes, p.AddScopes)
	}
	if p.DependsOn != nil {
		u.DependsOn = orEmpty(*p.DependsOn)
	}
	if p.DepsNamed != nil {
		u.DepsNamed = orEmpty(*p.DepsNamed)
	}
	if p.DepsPosition != nil {
		u.DepsPosition = orEmpty(*p.DepsPosition)
	}
	if p.DepHeads != nil {
		u.DepHeads = *p.DepHeads
	}
	return nil
}

func foldUnitJoined(s *State, ev model.Event) error {
	p, err := model.Decode[model.UnitJoined](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	if person(ev.Actor) == "" {
		return fmt.Errorf("join needs an identity")
	}
	goUnit(u)
	s.touch(u, ev.Actor, "join", pyAt(ev), p.Reach)
	return nil
}

func foldUnitRunStarted(s *State, ev model.Event) error {
	p, err := model.Decode[model.UnitRunStarted](ev)
	if err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	goUnit(u)
	u.Run = &RunState{Runner: p.Runner, Model: p.Model, PID: p.PID, Log: p.Log, At: pyAt(ev), Timeout: p.Timeout, Attempt: p.Attempt, Event: ev.ID}
	// An attempt counts when it starts, so one whose end is never recorded
	// still uses the budget.
	u.Attempts++
	return nil
}

func foldUnitRunFinished(s *State, ev model.Event) error {
	if _, err := model.Decode[model.UnitRunFinished](ev); err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	goUnit(u)
	u.Run = nil
	return nil
}

func foldUnitRetired(s *State, ev model.Event) error {
	if _, err := model.Decode[model.UnitRetired](ev); err != nil {
		return err
	}
	u, err := s.unitOf(ev)
	if err != nil {
		return err
	}
	goUnit(u)
	u.Status = UnitRetired
	u.Notes = nil
	u.Run = nil
	return nil
}
