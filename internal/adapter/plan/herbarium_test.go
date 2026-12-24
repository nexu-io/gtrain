package plan

import (
	"os"
	"path"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// Synthetic repository features selected independently by each test.
type herbariumFixture struct {
	flora    bool // refs/remotes/origin/datasets/flora resolves
	lanes    bool // automation/check-images has every CI lane
	atlasPkg bool // site/atlas/package.json exists
	toolsCI  bool // scripts/quality is a directory
}

const imageEnv = "SPECIMENS=sample "

// Derive expected steps independently from the example YAML.
func expectedHerbariumPlan(files []string, train bool, fx herbariumFixture) []string {
	plan := []string{"validate specimen manifest: python3 scripts/validate_manifest.py"}
	if len(files) == 0 {
		return plan
	}
	anyFile := func(pred func(string) bool) bool {
		for _, f := range files {
			if pred(f) {
				return true
			}
		}
		return false
	}
	prefix := func(ps ...string) func(string) bool {
		return func(f string) bool {
			for _, p := range ps {
				if strings.HasPrefix(f, p) {
					return true
				}
			}
			return false
		}
	}
	touchBotany := anyFile(prefix("botany/"))
	touchClimate := anyFile(prefix("climate/"))
	touchCard := anyFile(func(f string) bool { return f == "catalog/formats/card.json" })
	touchSpecies := anyFile(prefix("botany/species/"))
	touchCatalog := anyFile(prefix("catalog/"))
	touchImages := anyFile(prefix("images/", "automation/images/", "automation/check-images"))
	touchAtlas := anyFile(prefix("site/atlas/")) || touchCard
	touchDocs := anyFile(func(f string) bool { return strings.HasPrefix(f, "docs/") || strings.HasSuffix(f, ".md") })
	touchCIWorkflow := anyFile(prefix(".github/", "scripts/quality/"))
	touchPyTools := anyFile(func(f string) bool {
		return prefix("scripts/", "fixtures/", ".github/", "automation/")(f) || f == "Containerfile" || f == ".containerignore"
	})

	if touchBotany || touchSpecies {
		plan = append(plan, "botany vet & race test: cd botany && "+imageEnv+"go vet -tests ./... && "+imageEnv+"go test -race -count=1 ./...")
	}
	if touchClimate {
		plan = append(plan, "climate vet & race test: cd climate && "+imageEnv+"go vet -tests ./... && "+imageEnv+"go test -race -count=1 ./...")
	}
	if touchCard || touchSpecies {
		plan = append(plan, "species card compatibility: cd catalog && "+imageEnv+"go test ./formats -run TestCardSpecies")
	}
	if touchCatalog {
		if train || touchBotany || touchClimate {
			plan = append(plan, "catalog full go vet & race test: cd catalog && "+imageEnv+"go vet -tests ./... && "+imageEnv+"go test -race -count=1 ./...")
		} else {
			pkgs := map[string]bool{}
			for _, f := range files {
				if strings.HasPrefix(f, "catalog/") && strings.HasSuffix(f, ".go") {
					rel := path.Dir(strings.TrimPrefix(f, "catalog/"))
					if rel == "." {
						pkgs["."] = true
					} else {
						pkgs["./"+rel] = true
					}
				}
			}
			if len(pkgs) > 0 {
				var list []string
				for p := range pkgs {
					list = append(list, p)
				}
				sort.Strings(list)
				arg := strings.Join(list, " ")
				plan = append(plan, "catalog targeted packages ("+strconv.Itoa(len(list))+"): cd catalog && "+imageEnv+"go vet -tests "+arg+" && "+imageEnv+"go test -race -count=1 "+arg)
			}
		}
	}
	if touchImages {
		if fx.flora {
			plan = append(plan, "compare flora index: python3 scripts/compare_flora.py")
		}
		plan = append(plan, expectedImageChecks(train, fx.lanes)...)
	}
	if touchAtlas && fx.atlasPkg {
		if train {
			plan = append(plan, "site/atlas bundle: cd site/atlas && npm test && npm run bundle")
		} else {
			plan = append(plan, "site/atlas tests: cd site/atlas && npm test")
		}
	}
	if touchCIWorkflow && fx.toolsCI {
		plan = append(plan, "dataset validation tests: python3 -m unittest discover scripts/quality")
	}
	if touchPyTools {
		plan = append(plan, "fixture validation: python3 scripts/check_samples.py")
	} else if touchDocs {
		plan = append(plan, "field guide links: python3 scripts/links.py")
	}
	return plan
}

func expectedImageChecks(train, lanes bool) []string {
	tiers := []string{"vet", "preview", "bundle"}
	if train {
		tiers = []string{"vet", "archive", "preview", "bundle"}
	}
	goTests := func(tier, shard string) string {
		s := ""
		if shard != "" {
			s = "IMAGE_PART=" + shard + " "
		}
		return s + imageEnv + "../automation/check-images " + tier
	}
	if !lanes {
		var cmds []string
		for _, t := range tiers {
			cmds = append(cmds, goTests(t, ""))
		}
		return []string{"images tiers (" + strings.Join(tiers, ",") + "): cd images && " + strings.Join(cmds, " && ")}
	}
	steps := []string{"images vet: cd images && " + goTests("vet", "")}
	if train {
		steps = append(steps, "images archive (normalization): cd images && "+goTests("normalization", ""))
		for _, s := range []string{"1/3", "2/3", "3/3"} {
			steps = append(steps, "images archive (large "+s+"): cd images && "+goTests("large", s))
		}
	}
	steps = append(steps, "images preview (pixels, offline): cd images && "+goTests("pixels", "")+" && "+goTests("offline", ""))
	for _, s := range []string{"1/3", "2/3", "3/3"} {
		steps = append(steps, "images preview (small "+s+"): cd images && "+goTests("small", s))
	}
	steps = append(steps,
		"images preview (metadata): cd images && "+goTests("metadata", ""),
		"images preview (thumbnail): cd images && "+goTests("thumbnail", ""),
		"images bundle: cd images && "+goTests("bundle", ""))
	return steps
}

// herbariumRepo is a synthetic checkout with herbarium's layout.
func herbariumRepo(t *testing.T, fx herbariumFixture) string {
	t.Helper()
	r := testutil.NewRepo(t)
	example, err := os.ReadFile("../../../examples/herbarium/policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lanes := "case \"$1\" in\n  vet)\n  normalization)\n  large)\n  pixels)\n  offline)\n  small)\n  metadata)\n"
	if fx.lanes {
		lanes += "  thumbnail)\n"
	}
	files := map[string]string{
		".train/policy":                          string(example),
		"Makefile":                               "test:\n",
		"Containerfile":                          "FROM scratch\n",
		"scripts/validate_manifest.py":           "",
		"botany/go.mod":                          "module example.org/botany\n",
		"climate/go.mod":                         "module example.org/climate\n\nreplace example.org/botany => ../botany\n",
		"catalog/go.mod":                         "module example.org/catalog\n\nreplace (\n\texample.org/botany => ../botany\n\texample.org/climate => ../climate\n)\n",
		"catalog/main.go":                        "package main\n",
		"images/go.mod":                          "module example.org/images\n",
		"automation/check-images":                lanes + "esac\n",
		"automation/images/plugins/package.json": "{}",
	}
	if fx.atlasPkg {
		files["site/atlas/package.json"] = `{"scripts": {"test": "vitest"}}`
	}
	if fx.toolsCI {
		files["scripts/quality/test_workflows.py"] = ""
	}
	r.Commit(r.Root, files, "test: herbarium layout")
	if fx.flora {
		r.Git("update-ref", "refs/remotes/origin/datasets/flora", "HEAD")
	}
	return r.Root
}

// Compare the ordered plan at both levels across all fixture variants.
func TestHerbariumPolicyCheckMatrix(t *testing.T) {
	fileSets := [][]string{
		nil,
		{"README.md"},
		{"src/main.rs"},
		{"docs/a.md", "scripts/x.py"},
		{"images/README.md"},
		{"catalog/internal/api/x.go"},
		{"catalog/main.go", "catalog/internal/a/b.go", "catalog/internal/a/c_test.go", "catalog/go.sum"},
		{"catalog/go.sum"},
		{"catalog/x.go", "botany/y.go"},
		{"catalog/x.go", "climate/y.go"},
		{"botany/species/catalog.go"},
		{"catalog/formats/card.json"},
		{"site/atlas/src/a.ts"},
		{"images/internal/a.go"},
		{"automation/check-images"},
		{"automation/images/Containerfile", "images/.containerignore"},
		{".github/workflows/ci.yml"},
		{"scripts/quality/test_a.py"},
		{"Containerfile"},
		{".containerignore", "docs/x.md"},
		{"fixtures/test_x.py", "SECURITY.md"},
		{"catalog/x.go", "images/y.go", "site/atlas/z.ts", "docs/d.md", "scripts/quality/q.py", "botany/c.go", "climate/t.go", "catalog/formats/card.json"},
	}
	for _, fx := range []herbariumFixture{{true, true, true, true}, {false, false, false, false}, {true, false, true, false}} {
		dir := herbariumRepo(t, fx)
		pol, err := policy.Load(dir, "", true)
		if err != nil {
			t.Fatal(err)
		}
		for _, files := range fileSets {
			for _, train := range []bool{false, true} {
				level := LevelUnit
				if train {
					level = LevelTrain
				}
				steps, err := Build(dir, files, level, pol)
				if err != nil {
					t.Fatal(err)
				}
				want := expectedHerbariumPlan(files, train, fx)
				if got := names(steps); !reflect.DeepEqual(got, want) {
					t.Errorf("%+v %s %v:\n got  %q\n want %q", fx, level, files, got, want)
				}
				for _, s := range steps {
					alone := strings.HasPrefix(s.Name, "validate specimen manifest") || strings.HasPrefix(s.Name, "site/atlas")
					if shared := s.Lane != "" && !s.Exclusive; shared == alone {
						t.Errorf("%s: shared=%v, expected parallel=%v", s.Name, shared, !alone)
					}
					if s.Env["GOFLAGS"] != "-trimpath" {
						t.Errorf("%s: env %v", s.Name, s.Env)
					}
				}
			}
		}
	}
}

// Literal spot checks, independent of the hand-ported oracle.
func TestHerbariumPolicySpotChecks(t *testing.T) {
	dir := herbariumRepo(t, herbariumFixture{flora: true, lanes: true, atlasPkg: true, toolsCI: true})
	pol, err := policy.Load(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := Build(dir, []string{"catalog/internal/b/x.go", "catalog/a.go", "docs/x.md"}, LevelUnit, pol)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(unit), []string{
		"validate specimen manifest: python3 scripts/validate_manifest.py",
		"catalog targeted packages (2): cd catalog && SPECIMENS=sample go vet -tests . ./internal/b && SPECIMENS=sample go test -race -count=1 . ./internal/b",
		"field guide links: python3 scripts/links.py",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unit plan:\n got  %q\n want %q", got, want)
	}
	if unit[1].Reuse != policy.ReuseGoModuleClosure || !reflect.DeepEqual(StepModules(unit[1]), []string{"catalog", "images"}) {
		t.Fatalf("catalog step reuse: %+v", unit[1])
	}
	train, err := Build(dir, []string{"images/a.go"}, LevelTrain, pol)
	if err != nil {
		t.Fatal(err)
	}
	if len(train) != 14 || train[1].Name != "compare flora index" || train[3].Name != "images archive (normalization)" ||
		train[13].Run != "cd images && SPECIMENS=sample ../automation/check-images bundle" {
		t.Fatalf("train images plan: %q", names(train))
	}
}
