package plan

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/nexu-io/gtrain/internal/policy"
)

// OriginOverride marks the single step of `check --cmd`.
const OriginOverride = "--cmd"

// NameOverride is the `check --cmd` step for a custom command.
const NameOverride = "custom override check"

// Commands of the detected steps.
const (
	goVetTest = "go vet ./... && go test -race -count=1 ./..."
	// NameGo is the root module's step; a nested module's is NameGo + " (<dir>)".
	NameGo = "go vet & test"
)

// Detect returns the generic steps for the checkout at dir given the files
// the subject changes. It includes nested Go modules:
//   - root go.mod: "go vet & test" (always);
//   - every other tracked or changed go.mod (outside testdata, vendor, ".x" and "_x"
//     directories): "go vet & test (<dir>)", when a changed file belongs to
//     a module of its closure (itself, its local replace targets and, for a
//     module of the root go.work, the workspace), or the root go.work or
//     go.work.sum changed and lists it (every module when the go.work is
//     gone or unreadable);
//   - root package.json: "<pm> <script>" for typecheck, lint, test present
//     in its scripts (pm = pnpm with a pnpm-lock.yaml, else npm);
//   - root pyproject.toml or pytest.ini: "pytest";
//   - a root Makefile when none of the root steps above was added (a
//     package.json without those scripts adds none): "make test".
//
// Detection is the same for both levels; steps carry level.
func Detect(dir string, files []string, level string) ([]Step, error) {
	var out []Step
	add := func(s Step) {
		s.Level, s.Origin = level, OriginDetected
		out = append(out, s)
	}
	mods, err := goModules(dir, files)
	if err != nil {
		return nil, fmt.Errorf("detect Go modules in %s: %w", dir, err)
	}
	work, workOK, err := readGoWork(dir)
	if err != nil {
		return nil, err
	}
	owners := map[string]bool{}
	for _, f := range files {
		if slices.Contains(GoWorkFiles, f) {
			// The workspace changed: its modules, or every module when the
			// go.work is gone or unreadable.
			use := mods
			if work != nil && workOK {
				use = work.use
			}
			for _, m := range use {
				owners[m] = true
			}
		}
		if m := owningModule(f, mods); m != "" {
			owners[m] = true
		}
	}
	root := false
	var nested []Step
	for _, m := range mods {
		if m == "." {
			root = true
			add(Step{Name: NameGo, Run: goVetTest, Reuse: policy.ReuseGoModuleClosure, Modules: []string{"."}})
			continue
		}
		closure, ok, err := Closure(dir, []string{m})
		if err != nil {
			return nil, err
		}
		switch {
		case !workOK:
			closure = mods // an unreadable go.work may join any of them
		case !ok:
			closure = []string{m}
		}
		for _, c := range closure {
			if owners[c] {
				nested = append(nested, Step{Name: NameGo + " (" + m + ")", Run: "cd " + m + " && " + goVetTest, Reuse: policy.ReuseGoModuleClosure})
				break
			}
		}
	}
	for _, s := range nested {
		add(s)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		var pkg struct {
			Scripts map[string]json.RawMessage `json:"scripts"`
		}
		if err := json.Unmarshal(data, &pkg); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(dir, "package.json"), err)
		}
		pm := "npm"
		if exists(filepath.Join(dir, "pnpm-lock.yaml")) {
			pm = "pnpm"
		}
		for _, s := range []string{"typecheck", "lint", "test"} {
			if _, ok := pkg.Scripts[s]; ok {
				root = true
				add(Step{Name: pm + " " + s, Run: pm + " run " + s, Reuse: policy.ReuseNone})
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if exists(filepath.Join(dir, "pyproject.toml")) || exists(filepath.Join(dir, "pytest.ini")) {
		root = true
		add(Step{Name: "pytest", Run: "pytest -q", Reuse: policy.ReuseNone})
	}
	if !root && exists(filepath.Join(dir, "Makefile")) {
		add(Step{Name: "make test", Run: "make test", Reuse: policy.ReuseNone})
	}
	return out, nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Merge combines detected steps with the policy's checks for level: a
// policy step with the same name overrides the detected one in place, a new
// name is appended, `disable` removes a step; nothing is replaced wholesale,
// except by the legacy `replace` (legacy config.json unit_checks /
// train_checks, which replaced the plan when the level's list was not
// empty). Every step gets the section's environment under its own, the
// section's timeout unless it sets one, and its DefHash. An empty reuse
// becomes go-module-closure for `cd <dir> && …`
// and none otherwise. Conditions (paths, when, packages) stay on the steps
// for Resolve.
func Merge(detected []Step, pol *policy.Policy, level string) ([]Step, error) {
	if pol == nil {
		pol = policy.Default()
	}
	declared := pol.Checks.Level(level)
	var out []Step
	if level == LevelQuick {
		var err error
		out, err = Merge(detected, pol, LevelUnit)
		if err != nil {
			return nil, err
		}
		out = overlay(out, declared, level)
	} else if pol.Checks.Replace && len(declared) > 0 {
		for _, c := range declared {
			if !c.Disable {
				out = append(out, fromCheck(c, level, OriginLegacy))
			}
		}
	} else {
		out = append(out, detected...)
		out = overlay(out, declared, level)
	}
	for i := range out {
		s := &out[i]
		s.Level = level
		s.Env = mergeEnv(pol.Checks.Env, s.Env)
		if s.Timeout == 0 {
			s.Timeout = pol.Checks.Timeout.D()
		}
		if s.Reuse == "" {
			s.Reuse = policy.ReuseNone
			if CdDir(s.Run) != "" {
				s.Reuse = policy.ReuseGoModuleClosure
			}
		}
		s.DefHash = s.Hash()
	}
	return out, nil
}

func overlay(out []Step, declared []policy.Check, level string) []Step {
	for _, c := range declared {
		i := indexOf(out, c.Name)
		switch {
		case c.Disable:
			if i >= 0 {
				out = append(out[:i], out[i+1:]...)
			}
		case i >= 0:
			out[i] = fromCheck(c, level, OriginPolicy)
		default:
			out = append(out, fromCheck(c, level, OriginPolicy))
		}
	}
	return out
}

func indexOf(steps []Step, name string) int {
	for i, s := range steps {
		if s.Name == name {
			return i
		}
	}
	return -1
}

func fromCheck(c policy.Check, level, origin string) Step {
	return Step{
		Name: c.Name, Run: c.Run, Level: level, Lane: c.Lane, Exclusive: c.Exclusive,
		Reuse: c.Reuse, Inputs: c.Inputs, Paths: c.Paths, Timeout: c.Timeout.D(), Slot: c.Slot,
		Env: c.Env, Origin: origin, When: c.When, Packages: c.Packages, Modules: c.Modules,
	}
}

func mergeEnv(section, step map[string]string) map[string]string {
	if len(section) == 0 && len(step) == 0 {
		return nil
	}
	out := map[string]string{}
	for k, v := range section {
		out[k] = v
	}
	for k, v := range step {
		out[k] = v
	}
	return out
}
