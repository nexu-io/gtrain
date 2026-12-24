package checkrun

import (
	"reflect"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/testutil"
)

func TestInputKeys(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		"orchard/go.mod":           "module example.org/orchard\n\nreplace example.org/plum => ../plum\n",
		"orchard/main.go":          "package main\n",
		"plum/go.mod":              "module example.org/plum\n",
		"plum/fruit.go":            "package plum\n",
		"seed/go.mod":              "module example.org/seed\n",
		"seed/tray.go":             "package seed\n",
		"site/garden/package.json": "{}",
		"docs/a.md":                "# a\n",
		".forgejo/ci.yml":          "on: push\n",
		"tests/test_a.py":          "",
		"tests/sub/x.py":           "",
		"escape/go.mod":            "module example.org/escape\n\nreplace example.org/pit => ../../x\n",
	}, "test: fixture")
	g := gitx.New(r.Root, r.Env())
	orchard := plan.Step{Name: "orchardCheck", Run: "cd orchard && go test ./...", Reuse: policy.ReuseGoModuleClosure}
	docs := plan.Step{Name: "docs", Run: "check-docs", Reuse: policy.ReuseInputFiles, Inputs: []string{"docs/", "*.md"}}
	none := plan.Step{Name: "lint", Run: "lint", Reuse: policy.ReuseNone}
	escape := plan.Step{Name: "esc", Run: "cd escape && go test", Reuse: policy.ReuseGoModuleClosure}
	missing := plan.Step{Name: "miss", Run: "cd nowhere && go test", Reuse: policy.ReuseGoModuleClosure}

	keys := func() map[string]string {
		t.Helper()
		content := r.Git("rev-parse", "HEAD^{tree}")
		in, err := LoadInputs(g, r.Root, content)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, s := range []plan.Step{orchard, docs, none, escape, missing} {
			k, reusable, err := in.Key(s)
			if err != nil {
				t.Fatal(err)
			}
			if k == "" || reusable != (s.Name == "orchardCheck" || s.Name == "docs") {
				t.Fatalf("%s: key %q reusable %v", s.Name, k, reusable)
			}
			out[s.Name] = k
		}
		// Steps that are never reused are keyed by the content they ran on.
		for _, name := range []string{"lint", "esc", "miss"} {
			if out[name] != content {
				t.Fatalf("%s key %q is not the content %q", name, out[name], content)
			}
		}
		if got := in.Foreign([]string{"orchard", "plum"}); !reflect.DeepEqual(got, []string{"escape", "seed", "site/garden"}) {
			t.Fatalf("foreign roots: %v", got)
		}
		return out
	}
	keys() // the initial content keys are checked inside keys

	for _, tc := range []struct {
		change                string
		orchardSame, docsSame bool
	}{
		{"seed/tray2.go", true, true},          // foreign build root
		{"site/garden/src/a.ts", true, true},   // foreign build root
		{".forgejo/other.yml", true, true},     // no Go build reads it
		{"tests/test_b.py", true, true},        // top-level Python tests
		{"tests/sub/y.py", false, true},        // deeper: read
		{"plum/q.go", false, true},             // replace target
		{"orchard/internal/x.go", false, true}, // the module itself
		{"README.md", false, false},            // root files are read; *.md is a docs input
		{"docs/b.md", false, false},
	} {
		prev := keys()
		r.Commit(r.Root, map[string]string{tc.change: "changed " + tc.change}, "test: change "+tc.change)
		now := keys()
		if (now["orchardCheck"] == prev["orchardCheck"]) != tc.orchardSame || (now["docs"] == prev["docs"]) != tc.docsSame {
			t.Errorf("%s: orchard same=%v (want %v), docs same=%v (want %v)", tc.change,
				now["orchardCheck"] == prev["orchardCheck"], tc.orchardSame, now["docs"] == prev["docs"], tc.docsSame)
		}
		if now["lint"] == prev["lint"] {
			t.Errorf("%s: the none key did not follow the content", tc.change)
		}
	}
	if !GoNeverReads(".github/workflows/x.yml") || !GoNeverReads("tests/a.py") || GoNeverReads("tests/a/b.py") || GoNeverReads("tests/data.json") {
		t.Fatal("GoNeverReads")
	}
}

func TestInputKeysFollowModesAndTheRootModule(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		"go.mod":              "module example.org/root\n",
		"studio/package.json": "{}",
		"studio/handler.go":   "package studio\n",
		"tools/go.mod":        "module tools\n",
		"scripts/run.sh":      "echo\n",
		"orchard/go.mod":      "module example.org/orchard\n",
	}, "test: fixture")
	g := gitx.New(r.Root, r.Env())
	root := plan.Step{Name: "go", Run: "go test ./...", Reuse: policy.ReuseGoModuleClosure, Modules: []string{"."}}
	scripts := plan.Step{Name: "scripts", Run: "scripts/run.sh", Reuse: policy.ReuseInputFiles, Inputs: []string{"scripts/"}}
	orchardCheck := plan.Step{Name: "orchardCheck", Run: "cd orchard && go test ./...", Reuse: policy.ReuseGoModuleClosure}
	orchardTools := orchardCheck
	orchardTools.Modules = []string{"orchard", "tools"}
	key := func(s plan.Step) string {
		t.Helper()
		in, err := LoadInputs(g, r.Root, r.Git("rev-parse", "HEAD^{tree}"))
		if err != nil {
			t.Fatal(err)
		}
		k, reusable, err := in.Key(s)
		if err != nil || !reusable {
			t.Fatalf("%s: key %q reusable %v, %v", s.Name, k, reusable, err)
		}
		return k
	}
	if key(orchardCheck) == key(orchardTools) {
		t.Fatal("declaring another module kept the key")
	}
	k0 := key(root)
	r.Commit(r.Root, map[string]string{"tools/x.go": "package tools\n"}, "test: another module")
	if key(root) != k0 {
		t.Fatal("a separate module changed the root module's key")
	}
	r.Commit(r.Root, map[string]string{"studio/handler.go": "package studio // changed\n"}, "test: root module code under a package.json")
	if key(root) == k0 {
		t.Fatal("root module code below a package.json directory was not read")
	}
	s0 := key(scripts)
	r.Git("update-index", "--chmod=+x", "scripts/run.sh")
	r.Git("commit", "-q", "-m", "test: make the script executable")
	if key(scripts) == s0 {
		t.Fatal("a mode change kept the input-files key")
	}
}

// A root go.work joins its modules: their code and the go.work itself are
// read by every workspace module's step.
func TestInputKeysFollowTheWorkspace(t *testing.T) {
	r := testutil.NewRepo(t)
	r.Commit(r.Root, map[string]string{
		"go.work":  "go 1.22\n\nuse (\n\t./a\n\t./b\n)\n",
		"a/go.mod": "module example.org/alpha\n",
		"b/go.mod": "module example.org/beta\n",
		"c/go.mod": "module example.org/basket\n",
	}, "test: workspace")
	g := gitx.New(r.Root, r.Env())
	a := plan.Step{Name: "a", Run: "cd a && go test ./...", Reuse: policy.ReuseGoModuleClosure}
	key := func() (string, bool) {
		t.Helper()
		in, err := LoadInputs(g, r.Root, r.Git("rev-parse", "HEAD^{tree}"))
		if err != nil {
			t.Fatal(err)
		}
		k, reusable, err := in.Key(a)
		if err != nil {
			t.Fatal(err)
		}
		return k, reusable
	}
	k0, ok := key()
	if !ok {
		t.Fatal("workspace module not reusable")
	}
	for _, tc := range []struct {
		file string
		same bool
	}{
		{"c/x.go", true},  // outside the workspace
		{"b/x.go", false}, // a workspace module
		{"go.work.sum", false},
		{"go.work", false},
	} {
		content := "package x // " + tc.file + "\n"
		if tc.file == "go.work" {
			content = "go 1.22\n\nuse (\n\t./a\n\t./b\n\t./c\n)\n"
		}
		r.Commit(r.Root, map[string]string{tc.file: content}, "test: change "+tc.file)
		k, _ := key()
		if (k == k0) != tc.same {
			t.Errorf("%s: key same=%v, want %v", tc.file, k == k0, tc.same)
		}
		k0 = k
	}
	r.Commit(r.Root, map[string]string{"go.work": "use ../outside\n"}, "test: unreadable workspace")
	if _, reusable := key(); reusable {
		t.Fatal("an unreadable go.work left the step reusable")
	}
}
