package policy

import "time"

// Forge section.
type Forge struct {
	PerPRSquash bool `yaml:"per_pr_squash" json:"per_pr_squash,omitempty"`
	// Kind forces the forge: "forgejo" (tea), "managed" (forge-helper), "github" (gh).
	// Empty: detected from the remote URL.
	Kind       string `yaml:"kind" json:"kind,omitempty"`
	Remote     string `yaml:"remote" json:"remote"`
	MaxOpenPRs int    `yaml:"max_open_prs" json:"max_open_prs"` // in-flight train PRs per repo
	Merge      string `yaml:"merge" json:"merge"`               // "rebase" | "merge"; never squash
	Login      string `yaml:"login" json:"login,omitempty"`     // tea --login name
	Host       string `yaml:"host" json:"host,omitempty"`       // web origin for relative status URLs
	// AutomationPrefixes: PR head branches that do not count as train PRs.
	AutomationPrefixes []string `yaml:"automation_prefixes" json:"automation_prefixes"`
	AlwaysDraft        bool     `yaml:"always_draft" json:"always_draft,omitempty"`
	// Timeout bounds a read call of the forge CLI (list, view, api GET);
	// MutateTimeout a call that changes the forge (create, edit, ready,
	// merge). Defaults: 25 s and 60 s.
	Timeout       Duration `yaml:"timeout" json:"timeout"`
	MutateTimeout Duration `yaml:"mutate_timeout" json:"mutate_timeout"`
}

// Forge kinds.
const (
	ForgeForgejo = "forgejo"
	ForgeManaged = "managed"
	ForgeGitHub  = "github"
)

// Default forge call timeouts.
const (
	DefaultForgeTimeout       = 25 * time.Second
	DefaultForgeMutateTimeout = 60 * time.Second
)

func (f *Forge) setDefaults() {
	if f.Remote == "" {
		f.Remote = "origin"
	}
	if f.MaxOpenPRs == 0 {
		f.MaxOpenPRs = 2
	}
	if f.Merge == "" {
		f.Merge = "rebase"
	}
	if f.AutomationPrefixes == nil {
		f.AutomationPrefixes = []string{"sync/", "dependabot/", "renovate/"}
	}
	if f.Timeout == 0 {
		f.Timeout = Duration(DefaultForgeTimeout)
	}
	if f.MutateTimeout == 0 {
		f.MutateTimeout = Duration(DefaultForgeMutateTimeout)
	}
}

func (f *Forge) validate(pr *problems) {
	switch f.Kind {
	case "", ForgeForgejo, ForgeManaged, ForgeGitHub:
	default:
		pr.add("forge.kind", "unknown forge %q", f.Kind)
	}
	if f.Merge != "rebase" && f.Merge != "merge" {
		pr.add("forge.merge", "must be rebase or merge (never squash), got %q", f.Merge)
	}
	if f.PerPRSquash && f.Kind != "" && f.Kind != ForgeGitHub {
		pr.add("forge.per_pr_squash", "requires github, got %s", f.Kind)
	}
	if f.MaxOpenPRs < 0 {
		pr.add("forge.max_open_prs", "must be positive")
	}
	if f.Timeout < 0 || f.MutateTimeout < 0 {
		pr.add("forge", "negative timeout")
	}
}
