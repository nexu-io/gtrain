// Package archtest enforces the layering: imports only point down
// (cli → services → rules → judge → ledger/state → adapters/gitx/proc/
// policy/model), and judge never reaches rules. A developer adding a
// package adds its row to layers.
package archtest

import (
	"os/exec"
	"strings"
	"testing"
)

const module = "github.com/nexu-io/gtrain/"

// layers ranks packages by import-path prefix (longest prefix wins). A
// package may import only lower ranks; services may also import each other.
var layers = map[string]int{
	"internal/model":            0,
	"internal/testutil":         0, // stdlib only
	"internal/proc":             1,
	"internal/policy":           1,
	"internal/modelcfg":         2,
	"internal/gitx":             2,
	"internal/state":            2,
	"internal/adapter":          3,
	"internal/ledger":           4,
	"internal/judge":            5,
	"internal/rules":            6,
	"internal/importer":         7,
	"internal/checkrun":         7,
	"internal/admission":        7,
	"internal/review":           7,
	"internal/lifecycle":        7,
	"internal/assembly":         7,
	"internal/delivery":         7,
	"internal/cli":              8,
	"internal/testutil/clitest": 9,
	"internal/archtest":         9,
	"cmd/train":                 9,
}

const servicesRank = 7

func rank(pkg string) (int, bool) {
	best, r := "", 0
	for prefix, n := range layers {
		if (pkg == prefix || strings.HasPrefix(pkg, prefix+"/")) && len(prefix) > len(best) {
			best, r = prefix, n
		}
	}
	return r, best != ""
}

func goList(t *testing.T, args ...string) []string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list"}, args...)...)
	cmd.Dir = "../.."
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %v: %v", args, err)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

func TestImportsPointDown(t *testing.T) {
	for _, line := range goList(t, "-f", "{{.ImportPath}} {{join .Imports \" \"}}", "./...") {
		fields := strings.Fields(line)
		pkg := strings.TrimPrefix(fields[0], module)
		from, ok := rank(pkg)
		if !ok {
			t.Errorf("package %s has no layer: add it to archtest.layers", pkg)
			continue
		}
		for _, imp := range fields[1:] {
			if !strings.HasPrefix(imp, module) {
				continue
			}
			dep := strings.TrimPrefix(imp, module)
			to, ok := rank(dep)
			if !ok {
				continue // reported as its own package
			}
			if to > from || (to == from && from != servicesRank) {
				t.Errorf("%s (layer %d) imports %s (layer %d)", pkg, from, dep, to)
			}
		}
	}
}

func TestJudgeNeverReachesRules(t *testing.T) {
	for _, dep := range goList(t, "-deps", "./internal/judge") {
		if strings.HasPrefix(dep, module+"internal/rules") || strings.HasPrefix(dep, module+"internal/cli") {
			t.Fatalf("internal/judge depends on %s", dep)
		}
	}
}
