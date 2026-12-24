package policy

import (
	"regexp"
	"time"
)

// Review section.
type Review struct {
	L1 ReviewLevel `yaml:"l1" json:"l1"`
	L2 ReviewLevel `yaml:"l2" json:"l2"`
	// DualPaths: a unit touching one of these is reviewed by two model
	// families. DualPathsRegex is the legacy form (matched case-insensitively
	// anywhere in a changed path); it defaults to the default expression when
	// neither is set.
	DualPaths      []string `yaml:"dual_paths" json:"dual_paths,omitempty"`
	DualPathsRegex string   `yaml:"dual_paths_regex" json:"dual_paths_regex,omitempty"`
	// BlockerTags are the categories a finding may block on.
	BlockerTags []string `yaml:"blocker_tags" json:"blocker_tags"`
	// Chokepoints are shared contracts the L2 surface and the PR body call
	// out when a train touches them.
	Chokepoints []Chokepoint `yaml:"chokepoints" json:"chokepoints,omitempty"`
}

// ReviewLevel configures L1 or L2.
type ReviewLevel struct {
	Models   []string `yaml:"models" json:"models,omitempty"`
	MaxHeads int      `yaml:"max_heads" json:"max_heads,omitempty"` // distinct heads reviewed per unit (L1) or train (L2)
	Timeout  Duration `yaml:"timeout" json:"timeout"`
	Verify   *bool    `yaml:"verify" json:"verify,omitempty"` // run fast-model Verifier to refute false-positive blockers (default: true)
}

// VerifyEnabled reports whether the fast-model Verifier refutation pass is on
// (default: true unless explicitly set to false in policy).
func (r ReviewLevel) VerifyEnabled() bool {
	if r.Verify != nil {
		return *r.Verify
	}
	return true
}

// Chokepoint names a shared contract by its paths.
type Chokepoint struct {
	Name  string   `yaml:"name" json:"name"`
	Paths []string `yaml:"paths" json:"paths"`
}

// DefaultDualPathsRegex is the default pattern for dual review.
const DefaultDualPathsRegex = `session|auth|credential|login|oidc|secret|permission|billing|migrat|keychain`

// DefaultReviewTimeout bounds one reviewer run; a timeout is UNKNOWN and
// costs no review round.
const DefaultReviewTimeout = 30 * time.Minute

func (r *Review) setDefaults() {
	if r.L1.MaxHeads == 0 {
		r.L1.MaxHeads = 3
	}
	if r.L1.Timeout == 0 {
		r.L1.Timeout = Duration(DefaultReviewTimeout)
	}
	if r.L2.MaxHeads == 0 {
		r.L2.MaxHeads = 3
	}
	if r.L2.Timeout == 0 {
		r.L2.Timeout = Duration(DefaultReviewTimeout)
	}
	if len(r.BlockerTags) == 0 {
		r.BlockerTags = []string{"data-loss", "permission", "crash", "purpose"}
	}
	if len(r.DualPaths) == 0 && r.DualPathsRegex == "" {
		r.DualPathsRegex = DefaultDualPathsRegex
	}
}

func (r *Review) validate(pr *problems) {
	if r.L1.MaxHeads < 0 {
		pr.add("review.l1", "max_heads must be positive")
	}
	if r.L2.MaxHeads < 0 {
		pr.add("review.l2", "max_heads must be positive")
	}
	if r.L1.Timeout < 0 || r.L2.Timeout < 0 {
		pr.add("review", "negative timeout")
	}
	validGlobs(pr, "review.dual_paths", r.DualPaths)
	if r.DualPathsRegex != "" {
		if _, err := regexp.Compile("(?i)" + r.DualPathsRegex); err != nil {
			pr.add("review.dual_paths_regex", "%v", err)
		}
	}
	for _, c := range r.Chokepoints {
		if c.Name == "" || len(c.Paths) == 0 {
			pr.add("review.chokepoints", "each chokepoint needs a name and paths")
		}
		validGlobs(pr, "review.chokepoints", c.Paths)
	}
}

// WantsDual reports whether any changed file triggers dual review.
func (r *Review) WantsDual(files []string) bool {
	if AnyFileMatches(r.DualPaths, files) {
		return true
	}
	if r.DualPathsRegex == "" {
		return false
	}
	re, err := regexp.Compile("(?i)" + r.DualPathsRegex)
	if err != nil {
		return false
	}
	for _, f := range files {
		if re.MatchString(f) {
			return true
		}
	}
	return false
}
