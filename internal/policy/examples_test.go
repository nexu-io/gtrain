package policy

import (
	"os"
	"strings"
	"testing"
)

// The shipped example policies parse strictly.
func TestExamplePoliciesParseStrictly(t *testing.T) {
	for _, file := range []string{"../../examples/herbarium/policy.yaml", "../../.train/policy"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Parse(data, file, true)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if len(p.Checks.Unit) == 0 || len(p.Checks.Train) == 0 {
			t.Fatalf("%s: no unit or train checks", file)
		}
	}
}

// Check representative review paths and remote configuration.
func TestHerbariumExampleReviewAndSync(t *testing.T) {
	data, err := os.ReadFile("../../examples/herbarium/policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(data, "herbarium", true)
	if err != nil {
		t.Fatal(err)
	}
	hit := func(f string) []string {
		var out []string
		for _, c := range p.Review.Chokepoints {
			if MatchAny(c.Paths, f) {
				out = append(out, c.Name)
			}
		}
		return out
	}
	for f, want := range map[string]string{
		"catalog/formats/card.json":                    "card.json",
		"botany/species/catalog.go":                    "botany/species",
		"catalog/records/sqlite/revision_v12.go":       "record-format",
		"catalog/records/schema_revisions/v3/apply.go": "record-format",
		"catalog/records/schema.sql":                   "record-format",
		"images/SOURCE":                                "flora-index",
		"scripts/species.lock":                         "flora-index",
		"catalog/records/store.go":                     "",
		"catalog/internal/browser/handler.go":          "",
	} {
		got := strings.Join(hit(f), ",")
		if got != want {
			t.Errorf("%s: chokepoints %q, want %q", f, got, want)
		}
	}
	if !strings.Contains(p.Upstream.SyncCmd, "scripts/load-species --ref") || strings.Contains(p.Upstream.SyncCmd, "\n") {
		t.Errorf("sync_cmd %q", p.Upstream.SyncCmd)
	}
	f := p.Forge
	if f.Kind != ForgeForgejo || f.Login != "example" || f.Host != "https://forge.example.com" ||
		strings.Join(f.AutomationPrefixes, " ") != "sync/ dependabot/ renovate/ data/import" {
		t.Errorf("forge %+v", f)
	}
}
