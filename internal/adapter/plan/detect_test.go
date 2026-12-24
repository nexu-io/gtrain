package plan

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// names returns "name: run" of each step.
func names(steps []Step) []string {
	out := []string{}
	for _, s := range steps {
		out = append(out, s.Name+": "+s.Run)
	}
	return out
}

func TestDetect(t *testing.T) {
	const gomod = "module example.com/m\n\ngo 1.26\n"
	for _, tc := range []struct {
		name    string
		files   map[string]string
		changed []string
		want    []string
	}{
		{"root go module", map[string]string{"go.mod": gomod, "main.go": "package main\n"}, []string{"main.go"},
			[]string{"go vet & test: " + goVetTest}},
		{"root go module, nothing changed", map[string]string{"go.mod": gomod}, nil,
			[]string{"go vet & test: " + goVetTest}},
		{"go module hides the Makefile", map[string]string{"go.mod": gomod, "Makefile": "test:\n"}, nil,
			[]string{"go vet & test: " + goVetTest}},
		{"Makefile alone", map[string]string{"Makefile": "test:\n"}, nil,
			[]string{"make test: make test"}},
		{"pnpm scripts in configured order", map[string]string{
			"package.json":   `{"scripts": {"test": "vitest", "build": "vite", "lint": "eslint", "typecheck": "tsc"}}`,
			"pnpm-lock.yaml": "lockfileVersion: 9\n", "Makefile": "test:\n"}, nil,
			[]string{"pnpm typecheck: pnpm run typecheck", "pnpm lint: pnpm run lint", "pnpm test: pnpm run test"}},
		{"package.json without matching scripts falls back to make", map[string]string{"package.json": `{"scripts": {"build": "x"}}`, "Makefile": "test:\n"}, nil,
			[]string{"make test: make test"}},
		{"package.json without scripts falls back to make", map[string]string{"package.json": `{"name": "x"}`, "Makefile": "test:\n"}, nil,
			[]string{"make test: make test"}},
		{"package.json without matching scripts and no Makefile", map[string]string{"package.json": `{"scripts": {"build": "x"}}`}, nil,
			nil},
		{"pyproject", map[string]string{"pyproject.toml": "[project]\n", "Makefile": "test:\n"}, nil,
			[]string{"pytest: pytest -q"}},
		{"pytest.ini", map[string]string{"pytest.ini": "[pytest]\n"}, nil,
			[]string{"pytest: pytest -q"}},
		{"nested module changed", nestedModules(), []string{"c/sub/y.go"},
			[]string{"go vet & test (c): cd c && " + goVetTest}},
		{"replace target change runs its dependents", nestedModules(), []string{"b/x.go"},
			[]string{"go vet & test (a): cd a && " + goVetTest, "go vet & test (b): cd b && " + goVetTest}},
		{"dependent change runs only itself", nestedModules(), []string{"a/x.go"},
			[]string{"go vet & test (a): cd a && " + goVetTest}},
		{"go.work change selects its modules", workspace(testGoWork), []string{"go.work"},
			[]string{"go vet & test (a): cd a && " + goVetTest, "go vet & test (b): cd b && " + goVetTest}},
		{"go.work.sum change selects its modules", workspace(testGoWork), []string{"go.work.sum"},
			[]string{"go vet & test (a): cd a && " + goVetTest, "go vet & test (b): cd b && " + goVetTest}},
		{"workspace module change selects the workspace", workspace(testGoWork), []string{"b/x.go"},
			[]string{"go vet & test (a): cd a && " + goVetTest, "go vet & test (b): cd b && " + goVetTest}},
		{"module outside the workspace stays alone", workspace(testGoWork), []string{"c/x.go"},
			[]string{"go vet & test (c): cd c && " + goVetTest}},
		{"removed go.work selects every module", workspace(""), []string{"go.work"},
			[]string{"go vet & test (a): cd a && " + goVetTest, "go vet & test (b): cd b && " + goVetTest, "go vet & test (c): cd c && " + goVetTest}},
		{"unreadable go.work selects every module", workspace("go 1.22\nuse (\n\t./a\n"), []string{"go.work"},
			[]string{"go vet & test (a): cd a && " + goVetTest, "go vet & test (b): cd b && " + goVetTest, "go vet & test (c): cd c && " + goVetTest}},
		{"unreadable go.work joins every module", workspace("use ../outside\n"), []string{"c/x.go"},
			[]string{"go vet & test (a): cd a && " + goVetTest, "go vet & test (b): cd b && " + goVetTest, "go vet & test (c): cd c && " + goVetTest}},
		{"hidden modules are not modules", nestedModules(), []string{".hidden/z.go", "README.md"},
			nil},
		{"testdata belongs to its enclosing module", nestedModules(), []string{"a/testdata/x/y.go"},
			[]string{"go vet & test (a): cd a && " + goVetTest}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testutil.NewRepo(t)
			r.Commit(r.Root, tc.files, "test: fixture")
			steps, err := Detect(r.Root, tc.changed, LevelTrain)
			if err != nil {
				t.Fatal(err)
			}
			if got := names(steps); !reflect.DeepEqual(got, append([]string{}, tc.want...)) {
				t.Fatalf("got %q\nwant %q", got, tc.want)
			}
			for _, s := range steps {
				if s.Level != LevelTrain || s.Origin != OriginDetected {
					t.Fatalf("step %q: level %q origin %q", s.Name, s.Level, s.Origin)
				}
				if wantReuse := map[bool]string{true: policy.ReuseGoModuleClosure, false: policy.ReuseNone}[strings.Contains(s.Run, "go vet")]; s.Reuse != wantReuse {
					t.Fatalf("step %q: reuse %q", s.Name, s.Reuse)
				}
			}
		})
	}
	t.Run("an export without .git plans like its checkout", func(t *testing.T) {
		// The judge plans a train tip from an export of the commit (files
		// only, no .git); it must find the same modules as `check` does in
		// the checkout, or no def_hash would match.
		r := testutil.NewRepo(t)
		r.Commit(r.Root, nestedModules(), "test: fixture")
		export := t.TempDir()
		r.Git("--work-tree="+export, "checkout", "HEAD", "--", ".")
		changed := []string{"b/x.go", "c/y.go"}
		want, err := Detect(r.Root, changed, LevelTrain)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Detect(export, changed, LevelTrain)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(names(got), names(want)) || len(want) != 3 {
			t.Fatalf("export %q\ncheckout %q", names(got), names(want))
		}
	})
	t.Run("invalid package.json", func(t *testing.T) {
		r := testutil.NewRepo(t)
		r.Commit(r.Root, map[string]string{"package.json": "{"}, "test: fixture")
		if _, err := Detect(r.Root, nil, LevelUnit); err == nil {
			t.Fatal("expected an error")
		}
	})
}

const testGoWork = "go 1.22\n\nuse (\n\t./a\n\t./b // b\n)\n"

// workspace: a root go.work (none when work is "") using a and b; c is
// outside it.
func workspace(work string) map[string]string {
	files := map[string]string{
		"a/go.mod": "module example.com/a\n\ngo 1.22\n",
		"b/go.mod": "module example.com/b\n\ngo 1.22\n",
		"c/go.mod": "module example.com/c\n\ngo 1.22\n",
	}
	if work != "" {
		files["go.work"] = work
		files["go.work.sum"] = ""
	}
	return files
}

// nestedModules: a replaces b, c is alone; a/testdata and .hidden hold go.mod
// files Go ignores.
func nestedModules() map[string]string {
	return map[string]string{
		"a/go.mod":            "module example.com/a\n\ngo 1.26\n\nreplace example.com/b => ../b\n",
		"a/x.go":              "package a\n",
		"b/go.mod":            "module example.com/b\n\ngo 1.26\n",
		"c/go.mod":            "module example.com/c\n\ngo 1.26\n",
		"a/testdata/x/go.mod": "module example.com/x\n",
		".hidden/go.mod":      "module example.com/h\n",
	}
}

func TestClosure(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		"orchard/go.mod":         "module example.org/orchard\n\nreplace (\n\texample.org/plum => ../plum\n\texample.org/basket => ../basket // keep\n)\n",
		"plum/go.mod":            "module example.org/plum\n\nreplace example.org/pit => ./extras/pit\n",
		"basket/go.mod":          "module example.org/basket\n",
		"plum/extras/pit/go.mod": "module example.org/pit\n",
		"escape/go.mod":          "module example.org/escape\n\nreplace example.org/outside => ../../outside\n",
	}, "test: fixture")
	for _, tc := range []struct {
		seeds []string
		want  []string
		ok    bool
	}{
		{[]string{"orchard"}, []string{"basket", "orchard", "plum", "plum/extras/pit"}, true},
		{[]string{"basket"}, []string{"basket"}, true},
		{[]string{"basket", "plum"}, []string{"basket", "plum", "plum/extras/pit"}, true},
		{[]string{"escape"}, nil, false},
		{[]string{"missing"}, nil, false},
		{[]string{"basket", "missing"}, []string{"basket", "missing"}, true}, // only the first seed must be a module
		{nil, nil, false},
	} {
		got, ok, err := Closure(r.Root, tc.seeds)
		if err != nil {
			t.Fatal(err)
		}
		if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Closure(%v) = %v, %v; want %v, %v", tc.seeds, got, ok, tc.want, tc.ok)
		}
	}
	for run, want := range map[string]string{"cd orchard && go test": "orchard", "cd ./a/ && x": "a", "go test": "", "cd a&&x": ""} {
		if got := CdDir(run); got != want {
			t.Errorf("CdDir(%q) = %q, want %q", run, got, want)
		}
	}
	if got := StepModules(Step{Run: "cd orchard && x", Modules: []string{"orchard/", "plum"}}); !reflect.DeepEqual(got, []string{"orchard", "plum"}) {
		t.Errorf("StepModules with modules: %v", got)
	}
	if got := StepModules(Step{Run: "go test"}); !reflect.DeepEqual(got, []string{"."}) {
		t.Errorf("StepModules default: %v", got)
	}
}

func TestMerge(t *testing.T) {
	detected := func() []Step {
		return []Step{
			{Name: NameGo, Run: goVetTest, Reuse: policy.ReuseGoModuleClosure, Modules: []string{"."}, Level: LevelUnit, Origin: OriginDetected},
			{Name: "make test", Run: "make test", Reuse: policy.ReuseNone, Level: LevelUnit, Origin: OriginDetected},
		}
	}
	type want struct{ name, run, origin, reuse string }
	for _, tc := range []struct {
		name   string
		policy string // YAML; "" = no policy
		legacy string // config.json instead of YAML
		level  string
		want   []want
	}{
		{"no policy", "", "", LevelUnit, []want{
			{NameGo, goVetTest, OriginDetected, policy.ReuseGoModuleClosure},
			{"make test", "make test", OriginDetected, policy.ReuseNone}}},
		{"same name overrides in place", "checks:\n  unit:\n    - {name: go vet & test, run: go test ./...}\n", "", LevelUnit, []want{
			{NameGo, "go test ./...", OriginPolicy, policy.ReuseNone},
			{"make test", "make test", OriginDetected, policy.ReuseNone}}},
		{"new name appends", "checks:\n  unit:\n    - {name: lint, run: cd tools && golangci-lint run}\n", "", LevelUnit, []want{
			{NameGo, goVetTest, OriginDetected, policy.ReuseGoModuleClosure},
			{"make test", "make test", OriginDetected, policy.ReuseNone},
			{"lint", "cd tools && golangci-lint run", OriginPolicy, policy.ReuseGoModuleClosure}}},
		{"disable removes, unknown disable is a no-op", "checks:\n  unit:\n    - {name: make test, disable: true}\n    - {name: nothing, disable: true}\n", "", LevelUnit, []want{
			{NameGo, goVetTest, OriginDetected, policy.ReuseGoModuleClosure}}},
		{"other level untouched", "checks:\n  train:\n    - {name: make test, disable: true}\n", "", LevelUnit, []want{
			{NameGo, goVetTest, OriginDetected, policy.ReuseGoModuleClosure},
			{"make test", "make test", OriginDetected, policy.ReuseNone}}},
		{"explicit reuse kept", "checks:\n  unit:\n    - {name: e2e, run: cd e2e && make, reuse: input-files, inputs: [e2e/]}\n", "", LevelUnit, []want{
			{NameGo, goVetTest, OriginDetected, policy.ReuseGoModuleClosure},
			{"make test", "make test", OriginDetected, policy.ReuseNone},
			{"e2e", "cd e2e && make", OriginPolicy, policy.ReuseInputFiles}}},
		{"legacy replaces the level", "", `{"unit_checks": ["cd train && go test ./...", "make lint"]}`, LevelUnit, []want{
			{"config:1", "cd train && go test ./...", OriginLegacy, policy.ReuseGoModuleClosure},
			{"config:2", "make lint", OriginLegacy, policy.ReuseNone}}},
		{"legacy without the level keeps detection", "", `{"unit_checks": ["make lint"]}`, LevelTrain, []want{
			{NameGo, goVetTest, OriginDetected, policy.ReuseGoModuleClosure},
			{"make test", "make test", OriginDetected, policy.ReuseNone}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pol *policy.Policy
			var err error
			switch {
			case tc.legacy != "":
				pol, err = policy.FromLegacy([]byte(tc.legacy), "config.json")
			case tc.policy != "":
				pol, err = policy.Parse([]byte(tc.policy), "p", true)
			}
			if err != nil {
				t.Fatal(err)
			}
			det := detected()
			for i := range det {
				det[i].Level = tc.level
			}
			steps, err := Merge(det, pol, tc.level)
			if err != nil {
				t.Fatal(err)
			}
			var got []want
			for _, s := range steps {
				got = append(got, want{s.Name, s.Run, s.Origin, s.Reuse})
				if s.Level != tc.level || s.DefHash != s.Hash() || s.DefHash == "" || s.Timeout != policy.DefaultCheckTimeout {
					t.Fatalf("step %q: level %q def %q timeout %s", s.Name, s.Level, s.DefHash, s.Timeout)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %v\nwant %v", got, tc.want)
			}
			if tc.legacy != "" && tc.level == LevelUnit && !steps[0].Exclusive {
				t.Fatal("legacy steps run alone")
			}
		})
	}
	t.Run("env and timeout", func(t *testing.T) {
		pol, err := policy.Parse([]byte("checks:\n  env: {A: '1', B: '1'}\n  timeout: 5m\n  unit:\n    - {name: x, run: x, env: {B: '2'}, timeout: 1m}\n"), "p", true)
		if err != nil {
			t.Fatal(err)
		}
		steps, err := Merge(detected(), pol, LevelUnit)
		if err != nil {
			t.Fatal(err)
		}
		if steps[0].Timeout != 5*time.Minute || !reflect.DeepEqual(steps[0].Env, map[string]string{"A": "1", "B": "1"}) {
			t.Fatalf("detected step: %+v", steps[0])
		}
		if x := steps[2]; x.Timeout != time.Minute || !reflect.DeepEqual(x.Env, map[string]string{"A": "1", "B": "2"}) {
			t.Fatalf("policy step: %+v", x)
		}
		// The section environment is part of the definition: changing it
		// makes earlier evidence stale.
		pol.Checks.Env["A"] = "changed"
		again, _ := Merge(detected(), pol, LevelUnit)
		if again[0].DefHash == steps[0].DefHash {
			t.Fatal("env change kept the definition hash")
		}
	})
}

// An exported commit has no .git: its `ref` conditions are the
// repository's, its file conditions the export's.
func TestResolveAtExport(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Git("update-ref", "refs/remotes/origin/datasets/fruit", "HEAD")
	export := t.TempDir()
	if err := os.WriteFile(filepath.Join(export, "ci.sh"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	steps := []Step{
		{Name: "ref", Run: "x", When: []policy.Condition{{Ref: "refs/remotes/origin/datasets/fruit"}}},
		{Name: "ref missing", Run: "x", When: []policy.Condition{{Ref: "refs/remotes/origin/datasets/y"}}},
		{Name: "exists", Run: "x", When: []policy.Condition{{Exists: "ci.sh"}}},
	}
	if out, err := ResolveAt(steps, export, r.Root, nil); err != nil || !reflect.DeepEqual(names(out), []string{"ref: x", "exists: x"}) {
		t.Fatalf("ResolveAt: %q %v", names(out), err)
	}
	if out, err := Resolve(steps, export, nil); err != nil || !reflect.DeepEqual(names(out), []string{"exists: x"}) {
		t.Fatalf("Resolve without a repository: %q %v", names(out), err)
	}
}

func TestResolve(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		"studio/package.json": "{}",
		"ci.sh":               "case $1 in\n  lint)\n  test)\nesac\n",
	}, "test: fixture")
	r.Git("update-ref", "refs/remotes/origin/datasets/fruit", "HEAD")
	orchardCheck := &policy.Packages{Dir: "orchard", Match: "*.go"}
	pkgRun := "go vet {packages} && go test {packages}"
	for _, tc := range []struct {
		name  string
		step  Step
		files []string
		want  []string // name: run; nil = dropped
	}{
		{"no conditions", Step{Name: "a", Run: "x"}, nil, []string{"a: x"}},
		{"paths miss", Step{Name: "a", Run: "x", Paths: []string{"orchard/"}}, []string{"plum/a.go"}, nil},
		{"paths hit", Step{Name: "a", Run: "x", Paths: []string{"orchard/"}}, []string{"orchard/a.go"}, []string{"a: x"}},
		{"paths with no files", Step{Name: "a", Run: "x", Paths: []string{"*.md"}}, nil, nil},
		{"root-only name", Step{Name: "a", Run: "x", Paths: []string{"Dockerfile/"}}, []string{"deploy/Dockerfile"}, nil},
		{"root-only name hit", Step{Name: "a", Run: "x", Paths: []string{"Dockerfile/"}}, []string{"Dockerfile"}, []string{"a: x"}},
		{"changed", Step{Name: "a", Run: "x", When: []policy.Condition{{Changed: []string{"basket/"}}}}, []string{"basket/a"}, []string{"a: x"}},
		{"not changed", Step{Name: "a", Run: "x", When: []policy.Condition{{Not: &policy.Condition{Changed: []string{"basket/"}}}}}, []string{"basket/a"}, nil},
		{"exists", Step{Name: "a", Run: "x", When: []policy.Condition{{Exists: "studio/package.json"}}}, nil, []string{"a: x"}},
		{"exists directory", Step{Name: "a", Run: "x", When: []policy.Condition{{Exists: "studio"}}}, nil, []string{"a: x"}},
		{"exists missing", Step{Name: "a", Run: "x", When: []policy.Condition{{Exists: "tools/harvest"}}}, nil, nil},
		{"ref", Step{Name: "a", Run: "x", When: []policy.Condition{{Ref: "refs/remotes/origin/datasets/fruit"}}}, nil, []string{"a: x"}},
		{"ref missing", Step{Name: "a", Run: "x", When: []policy.Condition{{Ref: "refs/remotes/origin/datasets/y"}}}, nil, nil},
		{"file contains all", Step{Name: "a", Run: "x", When: []policy.Condition{{File: "ci.sh", Contains: []string{"\n  lint)", "\n  test)"}}}}, nil, []string{"a: x"}},
		{"file lacks one", Step{Name: "a", Run: "x", When: []policy.Condition{{File: "ci.sh", Contains: []string{"\n  lint)", "\n  e2e)"}}}}, nil, nil},
		{"file missing", Step{Name: "a", Run: "x", When: []policy.Condition{{File: "nope.sh", Contains: []string{"x"}}}}, nil, nil},
		{"not file missing", Step{Name: "a", Run: "x", When: []policy.Condition{{Not: &policy.Condition{File: "nope.sh", Contains: []string{"x"}}}}}, nil, []string{"a: x"}},
		{"every when entry must hold", Step{Name: "a", Run: "x", When: []policy.Condition{{Exists: "studio"}, {Exists: "tools/harvest"}}}, nil, nil},
		{"packages", Step{Name: "orchardCheck ({n})", Run: pkgRun, Packages: orchardCheck},
			[]string{"orchard/z/b.go", "orchard/main.go", "orchard/a/x.go", "orchard/a/y.go", "orchard/a/README.md", "plum/fruit.go", "orchardx/q.go"},
			[]string{"orchardCheck (3): go vet . ./a ./z && go test . ./a ./z"}},
		{"packages none changed", Step{Name: "orchardCheck ({n})", Run: pkgRun, Packages: orchardCheck}, []string{"orchard/go.mod"}, nil},
		{"packages at the root", Step{Name: "pk", Run: "go test {packages}", Packages: &policy.Packages{Dir: ".", Match: "*.go"}},
			[]string{"main.go", "x/y.go"}, []string{"pk: go test . ./x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.step.DefHash = tc.step.Hash()
			out, err := Resolve([]Step{tc.step}, r.Root, tc.files)
			if err != nil {
				t.Fatal(err)
			}
			if got := names(out); !reflect.DeepEqual(got, append([]string{}, tc.want...)) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for _, s := range out {
				if s.When != nil || s.Packages != nil || s.DefHash != s.Hash() {
					t.Fatalf("resolved step keeps conditions or a stale hash: %+v", s)
				}
			}
			again, err := Resolve(out, r.Root, tc.files)
			if err != nil || !reflect.DeepEqual(again, out) {
				t.Fatalf("resolve is not idempotent: %+v vs %+v (%v)", again, out, err)
			}
		})
	}
}

func TestReadGoWork(t *testing.T) {
	for _, tc := range []struct {
		work         string
		use, replace []string
		ok           bool
	}{
		{"go 1.22\nuse ./a\nuse \"./b/c\" // quoted\n", []string{"a", "b/c"}, nil, true},
		{"use(\n\t./a\n\t.\n)\nreplace example.com/x => ./extras/pit\n", []string{"a", "."}, []string{"extras/pit"}, true},
		{"use (./a)\n", nil, nil, false}, // one-line blocks are not parsed
		{"use (\n\t./a\n", nil, nil, false},
		{"use ../a\n", nil, nil, false},
		{"use /abs\n", nil, nil, false},
		{"use ./a\nreplace example.org/pit => ../y\n", nil, nil, false},
	} {
		r := testutil.NewRepo(t)
		r.WriteFile(r.Root, "go.work", tc.work)
		w, ok, err := readGoWork(r.Root)
		if err != nil || ok != tc.ok {
			t.Errorf("%q: ok %v, %v", tc.work, ok, err)
			continue
		}
		if ok && (!reflect.DeepEqual(w.use, tc.use) || !reflect.DeepEqual(w.replace, tc.replace)) {
			t.Errorf("%q: use %q replace %q", tc.work, w.use, w.replace)
		}
	}
	r := testutil.NewRepo(t)
	if w, ok, err := readGoWork(r.Root); w != nil || !ok || err != nil {
		t.Fatalf("no go.work: %v %v %v", w, ok, err)
	}
}

func TestClosureFollowsTheWorkspace(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, workspace(testGoWork), "test: workspace")
	for _, tc := range []struct {
		seed string
		want []string
	}{
		{"a", []string{"a", "b"}},
		{"c", []string{"c"}},
	} {
		got, ok, err := Closure(r.Root, []string{tc.seed})
		if err != nil || !ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Closure(%s) = %v, %v, %v; want %v", tc.seed, got, ok, err, tc.want)
		}
	}
	r.WriteFile(r.Root, "go.work", "use ../outside\n")
	if _, ok, _ := Closure(r.Root, []string{"c"}); ok {
		t.Fatal("an unreadable go.work gave a reusable closure")
	}
}

func TestDetectUntrackedGoModule(t *testing.T) {
	r := testutil.NewRepo(t)
	r.WriteFile(r.Root, "new/go.mod", "module example.com/new\n\ngo 1.26\n")
	steps, err := Detect(r.Root, []string{"new/go.mod"}, LevelQuick)
	if err != nil || len(steps) != 1 || steps[0].Name != NameGo+" (new)" {
		t.Fatalf("untracked module: %+v (%v)", steps, err)
	}
}
