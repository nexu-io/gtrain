package policy

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSpecExampleParsesStrictly(t *testing.T) {
	data, err := os.ReadFile("testdata/spec-example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(data, "spec-example", true)
	if err != nil {
		t.Fatal(err)
	}
	if p.Review.L1.Timeout.D() != 15*time.Minute || p.Review.L1.MaxHeads != 3 {
		t.Fatalf("review: %+v", p.Review.L1)
	}
	if len(p.Checks.Unit) != 2 || p.Checks.Unit[0].Reuse != ReuseGoModuleClosure || p.Checks.Train[0].Lane != "heavy" {
		t.Fatalf("checks: %+v", p.Checks)
	}
	if !p.Sensitive.RideAlone || p.Budgets.TrainCapacity.HalveWhen.Window != 10 || p.Forge.Kind != ForgeForgejo {
		t.Fatalf("sections: %+v %+v", p.Sensitive, p.Budgets)
	}
	if p.JudgeRef != "v2.0.0" || p.Upstream.SyncCmd != "scripts/sync-upstream" {
		t.Fatal("judge_ref / upstream")
	}
	// Defaults fill what the example leaves out.
	if p.Logs.KeepTrains != 5 || p.Forge.Remote != "origin" || p.Upstream.Timeout.D() != 600*time.Second {
		t.Fatalf("defaults: %+v %+v", p.Logs, p.Forge)
	}
	// dual_paths set: the legacy regex default does not apply.
	if p.Review.DualPathsRegex != "" || !p.Review.WantsDual([]string{"svc/auth/token.go"}) || p.Review.WantsDual([]string{"svc/api.go"}) {
		t.Fatal("dual paths")
	}
}

func TestUnknownKeysStrictVersusLoose(t *testing.T) {
	data := []byte("version: 1\nchecks:\n  unit:\n    - name: a\n      run: true\n      surprise: 1\n")
	if _, err := Parse(data, "p", true); err == nil || !strings.Contains(err.Error(), "surprise") {
		t.Fatalf("strict must reject unknown keys: %v", err)
	}
	p, err := Parse(data, "p", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "surprise") || p.Checks.Unit[0].Name != "a" {
		t.Fatalf("loose: %+v %v", p.Checks, p.Warnings)
	}
}

func TestValidationErrors(t *testing.T) {
	for name, doc := range map[string]string{
		"version":     "version: 2\n",
		"dup step":    "checks:\n  unit:\n    - {name: a, run: x}\n    - {name: a, run: y}\n",
		"no run":      "checks:\n  unit:\n    - {name: a}\n",
		"reuse":       "checks:\n  unit:\n    - {name: a, run: x, reuse: magic}\n",
		"inputs":      "checks:\n  unit:\n    - {name: a, run: x, reuse: input-files}\n",
		"squash":      "forge:\n  merge: squash\n",
		"forge kind":  "forge:\n  kind: gitlab\n",
		"regex":       "review:\n  dual_paths_regex: '('\n",
		"glob":        "sensitive:\n  paths: ['[']\n",
		"fault":       "acceptance:\n  cases:\n    - {id: c, run: x, faults: [{id: f}]}\n",
		"duration":    "review:\n  l1:\n    timeout: soon\n",
		"bad version": "version: one\n",
	} {
		if _, err := Parse([]byte(doc), name, true); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
	if p, err := Parse(nil, "empty", true); err != nil || p.Version != 1 {
		t.Fatalf("empty policy: %v", err)
	}
	if p, err := Parse([]byte(`{"version": 1, "forge": {"kind": "github"}}`), "json", true); err != nil || p.Forge.Kind != ForgeGitHub {
		t.Fatalf("JSON is YAML: %v", err)
	}
}

func TestLoadFallbacks(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	p, err := Load(repo, state, false)
	if err != nil || p.Source != "default" {
		t.Fatalf("default: %+v %v", p, err)
	}

	legacy := `{"unit_checks": ["make a", "make b"], "check_env": {"GOFLAGS": "-trimpath", "N": 5},
	"sync_cmd": "tools/sync", "sync_timeout_s": 90, "review_model": "opus", "worker_model": "sol",
	"dual_review_paths": "auth|billing", "mystery": true}`
	if err := os.WriteFile(filepath.Join(state, "config.json"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err = Load(repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(p.Source, "(legacy)") || !p.Checks.Replace || len(p.Checks.Unit) != 2 ||
		p.Checks.Unit[1].Name != "config:2" || !p.Checks.Unit[0].Exclusive {
		t.Fatalf("legacy checks: %+v", p.Checks)
	}
	if p.Checks.Env["N"] != "5" || p.Upstream.SyncCmd != "tools/sync" || p.Upstream.Timeout.D() != 90*time.Second {
		t.Fatalf("legacy env/upstream: %+v %+v", p.Checks.Env, p.Upstream)
	}
	if !reflect.DeepEqual(p.Review.L1.Models, []string{"opus"}) || p.Worker.Model != "sol" || p.Review.DualPathsRegex != "auth|billing" {
		t.Fatalf("legacy review/worker: %+v %+v", p.Review, p.Worker)
	}
	warned := strings.Join(p.Warnings, "\n")
	if !strings.Contains(warned, "mystery") || !strings.Contains(warned, Path) {
		t.Fatalf("legacy warnings: %v", p.Warnings)
	}

	if err := os.MkdirAll(filepath.Join(repo, ".train"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, Path), []byte("forge:\n  max_open_prs: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err = Load(repo, state, true)
	if err != nil || p.Forge.MaxOpenPRs != 3 || p.Checks.Replace {
		t.Fatalf("policy file wins over config.json: %+v %v", p, err)
	}

	p, err = LoadFrom(func(string) ([]byte, error) { return nil, fmt.Errorf("x: %w", os.ErrNotExist) }, "base", true)
	if err != nil || p.Version != 1 {
		t.Fatalf("LoadFrom missing: %v", err)
	}
}

func TestGlob(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"**/auth/**", "auth/x.go", true},
		{"**/auth/**", "svc/auth/a/b.go", true},
		{"**/auth/**", "svc/oauth/x.go", false},
		{"*.md", "plum/README.md", true},
		{"*.md", "README.md", true},
		{"docs/", "docs/a/b.md", true},
		{"docs/", "x/docs/a.md", false},
		{"orchard/bins/**/*.sql", "orchard/bins/m/1.sql", true},
		{"orchard/*.go", "orchard/a/b.go", false},
		{"**", "anything/at/all", true},
		{"Dockerfile", "Dockerfile", true},
	}
	for _, c := range cases {
		if got := Match(c.pat, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v", c.pat, c.path, got)
		}
	}
	if ValidGlob("[") == nil || ValidGlob("") == nil || ValidGlob("a/**/b") != nil {
		t.Fatal("ValidGlob")
	}
}

func TestScopesRespectRuleOrder(t *testing.T) {
	// An ordered scope map, expressed as policy rules.
	s := Scopes{Rules: []ScopeRule{
		{Match: "orchard/specs/fruit.yaml", Scopes: []string{"fruit", "orchard", "garden"}},
		{Match: "catalog/seedkit/", Scopes: []string{"seedkit", "contract"}},
		{Match: "orchard/bins/**/*.sql", Scopes: []string{"schema", "orchard"}},
		{Match: "site/garden/", Scopes: []string{"garden"}},
		{Match: "plum/", Scopes: []string{"plum"}},
		{Match: "orchard/", Scopes: []string{"orchard"}},
		{Match: "docs/", Scopes: []string{"docs"}},
		{Match: "*.md", Scopes: []string{"docs"}},
	}}
	s.setDefaults()
	got := s.Infer([]string{"orchard/specs/fruit.yaml", "plum/README.md", "README.md", "seed/x.go", "Makefile"})
	want := []string{"Makefile", "docs", "fruit", "garden", "orchard", "plum", "seed"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Infer = %v, want %v", got, want)
	}
	if !s.IsGeneric("docs") || s.IsGeneric("plum") {
		t.Fatal("generic scopes")
	}
}

func TestDefHashIsStableAndSensitive(t *testing.T) {
	a := Check{Name: "go-test", Run: "go test ./...", Env: map[string]string{"B": "2", "A": "1"}}
	b := Check{Name: "go-test", Run: "go test ./...", Env: map[string]string{"A": "1", "B": "2"}}
	if DefHash(a) != DefHash(b) || len(DefHash(a)) != 64 {
		t.Fatal("DefHash must not depend on map order")
	}
	b.Run = "go test -race ./..."
	if DefHash(a) == DefHash(b) {
		t.Fatal("DefHash must change with the definition")
	}
}
