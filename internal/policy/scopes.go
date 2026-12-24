package policy

import (
	"sort"
	"strings"
)

// Scopes section: how changed paths map to code domains. Used by the spawn
// overlap guard, check, adopt, the dispatch title and CI attribution.
// stable contract: the mechanism is complete; repositories add rules.
type Scopes struct {
	// Rules are tried in order; the first rule whose pattern matches a file
	// gives that file's scopes. A file no rule matches gets its top-level
	// directory (or its own name at the root), as in the legacy writer.
	Rules []ScopeRule `yaml:"rules" json:"rules"`
	// Generic scopes say nothing about which unit broke a CI job.
	Generic []string `yaml:"generic" json:"generic"`
}

// ScopeRule maps a glob to scopes.
type ScopeRule struct {
	Match  string   `yaml:"match" json:"match"`
	Scopes []string `yaml:"scopes" json:"scopes"`
}

func (s *Scopes) setDefaults() {
	if s.Rules == nil {
		s.Rules = []ScopeRule{
			{Match: "docs/", Scopes: []string{"docs"}},
			{Match: "*.md", Scopes: []string{"docs"}},
		}
	}
	if s.Generic == nil {
		s.Generic = []string{"ci", "docs", "tools"}
	}
}

func (s *Scopes) validate(pr *problems) {
	for _, r := range s.Rules {
		if err := ValidGlob(r.Match); err != nil {
			pr.add("scopes.rules", "%v", err)
		}
		if len(r.Scopes) == 0 {
			pr.add("scopes.rules", "rule %q has no scopes", r.Match)
		}
	}
}

// Infer returns the sorted scopes of files.
func (s *Scopes) Infer(files []string) []string {
	set := map[string]bool{}
	for _, f := range files {
		matched := false
		for _, r := range s.Rules {
			if Match(r.Match, f) {
				for _, sc := range r.Scopes {
					set[sc] = true
				}
				matched = true
				break
			}
		}
		if !matched {
			top, _, _ := strings.Cut(f, "/")
			set[top] = true
		}
	}
	out := make([]string, 0, len(set))
	for sc := range set {
		out = append(out, sc)
	}
	sort.Strings(out)
	return out
}

// IsGeneric reports whether scope is generic.
func (s *Scopes) IsGeneric(scope string) bool {
	for _, g := range s.Generic {
		if g == scope {
			return true
		}
	}
	return false
}
