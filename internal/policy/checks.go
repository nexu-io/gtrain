package policy

import (
	"path"
	"regexp"
	"strings"
	"time"
)

// Checks section.
//
// Policy steps are merged with the detected plan (adapter/plan.Merge): same
// name overrides, a new name is appended, `disable: true` removes a detected
// step; a policy file never replaces the detected plan. Replace is the
// Legacy config.json behaviour (its steps replace the detected plan) and
// is set only by the legacy translation: it has no policy key.
//
// A step applies only when its conditions hold for the files the subject
// changes and the checkout they are in: `paths` (a changed file matches one
// of the globs) and every entry of `when`. `packages` turns a step into one
// over the changed Go packages of a module.
type Checks struct {
	Quick   []Check           `yaml:"quick" json:"quick,omitempty"`
	Unit    []Check           `yaml:"unit" json:"unit,omitempty"`
	Train   []Check           `yaml:"train" json:"train,omitempty"`
	Env     map[string]string `yaml:"env" json:"env,omitempty"` // added to every step's environment
	Timeout Duration          `yaml:"timeout" json:"timeout"`   // default per-step timeout
	Replace bool              `yaml:"-" json:"replace,omitempty"`
	// Prepare runs in the throwaway checkout of a train-level check before
	// its plan. Its output is
	// discarded's; a failure is a warning.
	Prepare []string `yaml:"prepare" json:"prepare,omitempty"`
}

// Check is one declared step.
type Check struct {
	Name string `yaml:"name" json:"name"`
	Run  string `yaml:"run" json:"run,omitempty"` // shell command, run with zsh -lc in the checkout
	// Reuse: "go-module-closure" (reuse while the Go module closure is
	// unchanged), "input-files" (reuse while Inputs are unchanged), "none".
	// Empty: the plan decides (go-module-closure for `cd <dir> && …`, the
	// only steps eligible for reuse; none otherwise).
	Reuse     string            `yaml:"reuse" json:"reuse,omitempty"`
	Inputs    []string          `yaml:"inputs" json:"inputs,omitempty"` // globs, for input-files
	Paths     []string          `yaml:"paths" json:"paths,omitempty"`   // run only when a changed file matches
	Lane      string            `yaml:"lane" json:"lane,omitempty"`     // steps in different lanes run in parallel
	Exclusive bool              `yaml:"exclusive" json:"exclusive,omitempty"`
	Slot      *Slot             `yaml:"slot" json:"slot,omitempty"` // machine-wide cap shared by the steps that name it
	Timeout   Duration          `yaml:"timeout" json:"timeout,omitempty"`
	Env       map[string]string `yaml:"env" json:"env,omitempty"`
	Disable   bool              `yaml:"disable" json:"disable,omitempty"`
	// When lists further conditions; all must hold.
	When []Condition `yaml:"when" json:"when,omitempty"`
	// Packages makes the step run over the changed Go packages of a module.
	Packages *Packages `yaml:"packages" json:"packages,omitempty"`
	// Modules are the Go module directories a go-module-closure step
	// builds (default: the `cd <dir> && ` of Run, else the root module).
	// List a module whose tests build another module from source.
	Modules []string `yaml:"modules" json:"modules,omitempty"`
}

// Slot caps how many steps naming it run at once on this machine, across
// every gtrain process and worktree: a step waits for a free slot before it
// starts. For steps that are sensitive to load (race tests with timing
// assertions), not for throughput: steps without a slot run unbounded.
type Slot struct {
	Name string `yaml:"name" json:"name"`
	Max  int    `yaml:"max" json:"max"`
}

var slotNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Condition is one entry of `when`. Exactly one of Changed, Exists, Ref,
// File (with Contains) or Not is set.
type Condition struct {
	Changed  []string   `yaml:"changed" json:"changed,omitempty"`   // a changed file matches one of these globs
	Exists   string     `yaml:"exists" json:"exists,omitempty"`     // the path exists in the checkout (file or directory)
	Ref      string     `yaml:"ref" json:"ref,omitempty"`           // the git ref resolves in the checkout
	File     string     `yaml:"file" json:"file,omitempty"`         // the file in the checkout ...
	Contains []string   `yaml:"contains" json:"contains,omitempty"` // ... contains every one of these strings
	Not      *Condition `yaml:"not" json:"not,omitempty"`           // the inner condition does not hold
}

// Packages expands a step over the Go packages a subject changes: every
// changed file below Dir whose name matches Match gives the package
// "./<dir relative to Dir>" ("." at Dir itself). In Name and Run,
// {packages} becomes the sorted packages joined by spaces and {n} their
// count. A step with no such file does not apply.
type Packages struct {
	Dir   string `yaml:"dir" json:"dir"`
	Match string `yaml:"match" json:"match"`
}

// Placeholders of a Packages step.
const (
	PlaceholderPackages = "{packages}"
	PlaceholderCount    = "{n}"
)

// Reuse kinds.
const (
	ReuseNone            = "none"
	ReuseGoModuleClosure = "go-module-closure"
	ReuseInputFiles      = "input-files"
)

// DefaultCheckTimeout bounds one step when neither the step nor the section
// sets a timeout.
const DefaultCheckTimeout = 60 * time.Minute

// Level returns the declared steps of a level ("quick", "unit" or "train").
func (c *Checks) Level(level string) []Check {
	if level == "quick" {
		return c.Quick
	}
	if level == "train" {
		return c.Train
	}
	return c.Unit
}

func (c *Checks) setDefaults() {
	if c.Timeout == 0 {
		c.Timeout = Duration(DefaultCheckTimeout)
	}
}

func (c *Checks) validate(pr *problems) {
	for _, lvl := range []struct {
		name  string
		steps []Check
	}{{"checks.quick", c.Quick}, {"checks.unit", c.Unit}, {"checks.train", c.Train}} {
		seen := map[string]bool{}
		for _, s := range lvl.steps {
			if s.Name == "" {
				pr.add(lvl.name, "a step has no name")
				continue
			}
			if seen[s.Name] {
				pr.add(lvl.name, "duplicate step %q", s.Name)
			}
			seen[s.Name] = true
			if s.Run == "" && !s.Disable {
				pr.add(lvl.name, "step %q has no run command", s.Name)
			}
			switch s.Reuse {
			case "", ReuseNone, ReuseGoModuleClosure:
			case ReuseInputFiles:
				if len(s.Inputs) == 0 {
					pr.add(lvl.name, "step %q: reuse input-files needs inputs", s.Name)
				}
			default:
				pr.add(lvl.name, "step %q: unknown reuse %q", s.Name, s.Reuse)
			}
			if s.Timeout < 0 {
				pr.add(lvl.name, "step %q: negative timeout", s.Name)
			}
			if s.Slot != nil && (!slotNameRe.MatchString(s.Slot.Name) || s.Slot.Max < 1) {
				pr.add(lvl.name, "step %q: slot needs a name of letters, digits, '.', '_' or '-' and max >= 1", s.Name)
			}
			validGlobs(pr, lvl.name, s.Inputs)
			validGlobs(pr, lvl.name, s.Paths)
			for _, cond := range s.When {
				cond.validate(pr, lvl.name, s.Name)
			}
			s.validatePackages(pr, lvl.name)
			if len(s.Modules) > 0 && s.Reuse != "" && s.Reuse != ReuseGoModuleClosure {
				pr.add(lvl.name, "step %q: modules apply to reuse go-module-closure only", s.Name)
			}
			for _, m := range s.Modules {
				if !insideRepo(m) {
					pr.add(lvl.name, "step %q: module %q must be a directory inside the repository", s.Name, m)
				}
			}
		}
	}
	if c.Timeout < 0 {
		pr.add("checks.timeout", "negative timeout")
	}
	for _, cmd := range c.Prepare {
		if strings.TrimSpace(cmd) == "" {
			pr.add("checks.prepare", "empty command")
		}
	}
}

func (s *Check) validatePackages(pr *problems, section string) {
	if s.Packages == nil {
		return
	}
	if !insideRepo(s.Packages.Dir) {
		pr.add(section, "step %q: packages.dir %q must be a directory inside the repository", s.Name, s.Packages.Dir)
	}
	if s.Packages.Match == "" {
		pr.add(section, "step %q: packages.match is required", s.Name)
	} else if err := ValidGlob(s.Packages.Match); err != nil {
		pr.add(section, "step %q: packages.match: %v", s.Name, err)
	}
	if !s.Disable && !strings.Contains(s.Run, PlaceholderPackages) {
		pr.add(section, "step %q: a packages step needs %s in run", s.Name, PlaceholderPackages)
	}
}

func (c *Condition) validate(pr *problems, section, step string) {
	kinds := 0
	for _, set := range []bool{len(c.Changed) > 0, c.Exists != "", c.Ref != "", c.File != "" || len(c.Contains) > 0, c.Not != nil} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		pr.add(section, "step %q: a when entry needs exactly one of changed, exists, ref, file/contains, not", step)
		return
	}
	switch {
	case len(c.Changed) > 0:
		validGlobs(pr, section, c.Changed)
	case c.Exists != "":
		if !insideRepo(c.Exists) {
			pr.add(section, "step %q: exists %q must be a path inside the repository", step, c.Exists)
		}
	case c.File != "" || len(c.Contains) > 0:
		if c.File == "" || len(c.Contains) == 0 {
			pr.add(section, "step %q: file and contains go together", step)
		} else if !insideRepo(c.File) {
			pr.add(section, "step %q: file %q must be a path inside the repository", step, c.File)
		}
	case c.Not != nil:
		c.Not.validate(pr, section, step)
	}
}

// insideRepo reports a relative path that stays inside the repository.
func insideRepo(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") {
		return false
	}
	c := path.Clean(p)
	return c != ".." && !strings.HasPrefix(c, "../")
}
