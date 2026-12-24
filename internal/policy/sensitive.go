package policy

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// Sensitive and acceptance sections.

// Sensitive paths (login, permissions, credentials, stored data) ride alone
// and need a human confirmation before merge.
type Sensitive struct {
	Paths        []string `yaml:"paths" json:"paths,omitempty"`
	RideAlone    bool     `yaml:"ride_alone" json:"ride_alone,omitempty"`
	RequireHuman bool     `yaml:"require_human" json:"require_human,omitempty"`
}

// Acceptance declares executable acceptance cases and where they are
// required. Nothing is required by default.
type Acceptance struct {
	RequireCases []string `yaml:"require_cases" json:"require_cases,omitempty"` // globs: units touching these need an admitted case
	Cases        []Case   `yaml:"cases" json:"cases,omitempty"`
}

// Case is one acceptance case. It counts as evidence only after `admit`
// proved it can fail.
type Case struct {
	ID      string   `yaml:"id" json:"id"`
	Run     string   `yaml:"run" json:"run"`
	Covers  []string `yaml:"covers" json:"covers,omitempty"`   // globs of the code it exercises
	Harness []string `yaml:"harness" json:"harness,omitempty"` // globs of its test code: a change invalidates admission (required)
	Timeout Duration `yaml:"timeout" json:"timeout,omitempty"`
	Faults  []Fault  `yaml:"faults" json:"faults,omitempty"`
	// FailExitCodes are the exits that mean the case failed (default [1]);
	// any other failing exit is a setup failure and proves nothing.
	FailExitCodes []int `yaml:"fail_exit_codes" json:"fail_exit_codes,omitempty"`
	// FailOutput, when set, is a regular expression the output of a failing
	// run must match to count as the case failing (e.g. "--- FAIL").
	FailOutput string `yaml:"fail_output" json:"fail_output,omitempty"`
}

// Fault is a declared injectable fault: Edits xor Env.
type Fault struct {
	ID          string            `yaml:"id" json:"id"`
	Description string            `yaml:"description" json:"description,omitempty"`
	Edits       []Edit            `yaml:"edits" json:"edits,omitempty"`
	Env         map[string]string `yaml:"env" json:"env,omitempty"`
}

// Edit is a find/replace in one file.
type Edit struct {
	File    string `yaml:"file" json:"file"`
	Find    string `yaml:"find" json:"find"`
	Replace string `yaml:"replace" json:"replace"`
}

func (s *Sensitive) setDefaults() {}

func (s *Sensitive) validate(pr *problems) {
	validGlobs(pr, "sensitive.paths", s.Paths)
}

// Touched returns the files that match a sensitive path, in order.
func (s *Sensitive) Touched(files []string) []string {
	var out []string
	for _, f := range files {
		if MatchAny(s.Paths, f) {
			out = append(out, f)
		}
	}
	return out
}

func (a *Acceptance) setDefaults() {
	for i := range a.Cases {
		if len(a.Cases[i].FailExitCodes) == 0 {
			a.Cases[i].FailExitCodes = []int{1}
		}
	}
}

func (a *Acceptance) validate(pr *problems) {
	validGlobs(pr, "acceptance.require_cases", a.RequireCases)
	seen := map[string]bool{}
	for _, c := range a.Cases {
		if c.ID == "" || c.Run == "" {
			pr.add("acceptance.cases", "each case needs an id and run")
			continue
		}
		if seen[c.ID] {
			pr.add("acceptance.cases", "duplicate case %q", c.ID)
		}
		seen[c.ID] = true
		validGlobs(pr, "acceptance.cases", c.Covers)
		validGlobs(pr, "acceptance.cases", c.Harness)
		if len(c.Harness) == 0 {
			pr.add("acceptance.cases", "case %q: list the files of its test code under harness, so a change to them invalidates its admission", c.ID)
		}
		if c.Timeout < 0 {
			pr.add("acceptance.cases", "case %q: negative timeout", c.ID)
		}
		for _, code := range c.FailExitCodes {
			if code < 1 || code > 255 {
				pr.add("acceptance.cases", "case %q: fail_exit_codes: %d is not a failing exit code (1-255)", c.ID, code)
			}
		}
		if _, err := regexp.Compile(c.FailOutput); err != nil {
			pr.add("acceptance.cases", "case %q: fail_output: %v", c.ID, err)
		}
		faults := map[string]bool{}
		for _, f := range c.Faults {
			if f.ID == "" {
				pr.add("acceptance.cases", "case %q: a fault has no id", c.ID)
			} else if faults[f.ID] {
				pr.add("acceptance.cases", "case %q: duplicate fault %q", c.ID, f.ID)
			}
			faults[f.ID] = true
			if (len(f.Edits) > 0) == (len(f.Env) > 0) {
				pr.add("acceptance.cases", "case %q fault %q: declare edits or env, not both or neither", c.ID, f.ID)
			}
			for _, e := range f.Edits {
				if !RepoRelative(e.File) {
					pr.add("acceptance.cases", "case %q fault %q: edit file %q must be a clean path inside the repository", c.ID, f.ID, e.File)
				}
				if e.Find == "" {
					pr.add("acceptance.cases", "case %q fault %q: the edit of %q has no find text", c.ID, f.ID, e.File)
				}
			}
		}
	}
}

// RepoRelative reports whether p is a clean slash path inside the
// repository: not absolute, no "." or ".." segments, not the root.
func RepoRelative(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	c := path.Clean(p)
	return c == p && c != "." && c != ".." && !strings.HasPrefix(c, "../")
}

// Required returns the changed files that need an admitted acceptance case.
func (a *Acceptance) Required(files []string) []string {
	var out []string
	for _, f := range files {
		if MatchAny(a.RequireCases, f) {
			out = append(out, f)
		}
	}
	return out
}

// Case returns the case with id, or nil.
func (a *Acceptance) Case(id string) *Case {
	for i := range a.Cases {
		if a.Cases[i].ID == id {
			return &a.Cases[i]
		}
	}
	return nil
}

// Covering returns the cases whose covers match any of files, in policy
// order, and the files no case covers.
func (a *Acceptance) Covering(files []string) (cases []Case, uncovered []string) {
	covered := map[string]bool{}
	for _, c := range a.Cases {
		hit := false
		for _, f := range files {
			if MatchAny(c.Covers, f) {
				covered[f], hit = true, true
			}
		}
		if hit {
			cases = append(cases, c)
		}
	}
	for _, f := range files {
		if !covered[f] {
			uncovered = append(uncovered, f)
		}
	}
	return cases, uncovered
}

// Hash is the case's definition hash (canonical JSON of the declaration):
// any change to its command, covers, harness, timeout, faults or failure
// rule (fail_exit_codes, fail_output) makes an earlier admission invalid.
func (c Case) Hash() string { return DefHash(c) }

// Fails reports whether a failing run with this exit code and output counts
// as the case failing (rather than a setup failure).
func (c Case) Fails(code int, output string) bool {
	if !slices.Contains(c.FailExitCodes, code) {
		return false
	}
	if c.FailOutput == "" {
		return true
	}
	re, err := regexp.Compile(c.FailOutput)
	return err == nil && re.MatchString(output)
}

// FaultIDs lists the declared fault ids.
func (c Case) FaultIDs() []string {
	out := make([]string, 0, len(c.Faults))
	for _, f := range c.Faults {
		out = append(out, f.ID)
	}
	return out
}
