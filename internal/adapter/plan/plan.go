// Package plan builds the check plan: steps detected from the repository
// merged with the policy's checks (same name overrides, new names append,
// never replace).
//

package plan

import (
	"errors"
	"time"

	"github.com/nexu-io/gtrain/internal/policy"
)

// Levels.
const (
	LevelQuick = "quick"
	LevelUnit  = "unit"
	LevelTrain = "train"
)

// Origins of a step.
const (
	OriginDetected = "detected"
	OriginPolicy   = "policy"
	OriginLegacy   = "config.json"
)

// Step is one command of a plan.
type Step struct {
	Name      string            `json:"name"`
	Run       string            `json:"run"` // shell command, run with zsh -lc
	Level     string            `json:"level"`
	Lane      string            `json:"lane,omitempty"`
	Exclusive bool              `json:"exclusive,omitempty"`
	Reuse     string            `json:"reuse,omitempty"` // policy.ReuseNone | ReuseGoModuleClosure | ReuseInputFiles
	Inputs    []string          `json:"inputs,omitempty"`
	Paths     []string          `json:"paths,omitempty"` // run only when a changed file matches
	Timeout   time.Duration     `json:"timeout,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Origin    string            `json:"origin"`
	DefHash   string            `json:"def_hash"` // Hash(), filled by Merge
	// Slot caps how many steps of one slot name run at once on this
	// machine, across every check; nil: no cap.
	Slot *policy.Slot `json:"slot,omitempty"`
	// Advisory marks a step whose failure is reported and gates nothing:
	// a regression repro that has never passed on its unit.
	Advisory bool `json:"advisory,omitempty"`

	// When and Packages are conditions Resolve evaluates
	// against the changed files and the checkout, then clears; Modules
	// names the Go modules a go-module-closure step builds.
	When     []policy.Condition `json:"when,omitempty"`
	Packages *policy.Packages   `json:"packages,omitempty"`
	Modules  []string           `json:"modules,omitempty"`
}

// Hash is the step's definition hash: sha256 of the canonical JSON of the
// fields that decide what the step proves (name, command, environment,
// reuse kind and inputs). Scheduling fields (lane, exclusive, slot,
// timeout, paths) do not change the evidence and are left out.
func (s Step) Hash() string {
	return policy.DefHash(struct {
		Name   string            `json:"name"`
		Run    string            `json:"run"`
		Env    map[string]string `json:"env,omitempty"`
		Reuse  string            `json:"reuse,omitempty"`
		Inputs []string          `json:"inputs,omitempty"`
	}{s.Name, s.Run, s.Env, s.Reuse, s.Inputs})
}

// ErrNotImplemented is returned by the stubs.
var ErrNotImplemented = errors.New("check plan not implemented")
