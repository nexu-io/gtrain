package model

import (
	"errors"
	"fmt"
	"strings"
)

// SubjectKind is the kind of object an event is about.
type SubjectKind string

const (
	KindUnit     SubjectKind = "unit"     // name: unit name
	KindTrain    SubjectKind = "train"    // name: train branch, e.g. "train/0.7.16"
	KindContract SubjectKind = "contract" // name: the train branch the contract floor belongs to
	KindCase     SubjectKind = "case"     // name: acceptance case id
	KindRepo     SubjectKind = "repo"     // repository-wide (imports, pending replay/board); no name
)

// Subject is the object of an event. It encodes in JSON as "<kind>:<name>"
// ("repo" for the repository itself), e.g. "unit:billing-retry",
// "train:train/0.7.16".
type Subject struct {
	Kind SubjectKind
	Name string
}

func UnitSubject(name string) Subject      { return Subject{Kind: KindUnit, Name: name} }
func TrainSubject(branch string) Subject   { return Subject{Kind: KindTrain, Name: branch} }
func ContractSubject(train string) Subject { return Subject{Kind: KindContract, Name: train} }
func CaseSubject(id string) Subject        { return Subject{Kind: KindCase, Name: id} }
func RepoSubject() Subject                 { return Subject{Kind: KindRepo} }

func (s Subject) String() string {
	if s.Kind == KindRepo || s.Name == "" {
		return string(s.Kind)
	}
	return string(s.Kind) + ":" + s.Name
}

// IsZero reports whether the subject is unset.
func (s Subject) IsZero() bool { return s.Kind == "" && s.Name == "" }

// Validate checks the kind and that every kind but repo has a name.
func (s Subject) Validate() error {
	switch s.Kind {
	case KindUnit, KindTrain, KindContract, KindCase:
		if s.Name == "" {
			return fmt.Errorf("subject %s has no name", s.Kind)
		}
	case KindRepo:
		if s.Name != "" {
			return errors.New("subject repo takes no name")
		}
	case "":
		return errors.New("missing subject")
	default:
		return fmt.Errorf("unknown subject kind %q", s.Kind)
	}
	return nil
}

// ParseSubject parses "<kind>:<name>" or "repo".
func ParseSubject(text string) (Subject, error) {
	kind, name, _ := strings.Cut(text, ":")
	s := Subject{Kind: SubjectKind(kind), Name: name}
	if err := s.Validate(); err != nil {
		return Subject{}, fmt.Errorf("subject %q: %w", text, err)
	}
	return s, nil
}

func (s Subject) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

func (s *Subject) UnmarshalText(b []byte) error {
	v, err := ParseSubject(string(b))
	if err != nil {
		return err
	}
	*s = v
	return nil
}
