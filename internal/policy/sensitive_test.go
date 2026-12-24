package policy

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestAcceptanceValidation(t *testing.T) {
	for _, tc := range []struct{ name, cases, want string }{
		{"valid", "- id: c1\n  run: make t\n  harness: [t/**]\n  faults: [{id: f, env: {X: '1'}}]\n", ""},
		{"no run", "- id: c1\n", "each case needs an id and run"},
		{"no harness", "- id: c1\n  run: make t\n", "list the files of its test code under harness"},
		{"duplicate case", "- {id: c1, run: a}\n- {id: c1, run: b}\n", `duplicate case "c1"`},
		{"fault without id", "- id: c1\n  run: a\n  faults: [{env: {X: '1'}}]\n", "a fault has no id"},
		{"duplicate fault", "- id: c1\n  run: a\n  faults: [{id: f, env: {X: '1'}}, {id: f, env: {X: '2'}}]\n", `duplicate fault "f"`},
		{"edits and env", "- id: c1\n  run: a\n  faults: [{id: f, env: {X: '1'}, edits: [{file: a.go, find: x}]}]\n", "not both or neither"},
		{"neither", "- id: c1\n  run: a\n  faults: [{id: f}]\n", "not both or neither"},
		{"escaping edit", "- id: c1\n  run: a\n  faults: [{id: f, edits: [{file: ../x.go, find: x}]}]\n", "clean path inside the repository"},
		{"empty find", "- id: c1\n  run: a\n  faults: [{id: f, edits: [{file: a.go}]}]\n", "has no find text"},
		{"negative timeout", "- id: c1\n  run: a\n  timeout: -1s\n", "negative timeout"},
		{"bad harness glob", "- id: c1\n  run: a\n  harness: ['[']\n", "acceptance.cases"},
		{"zero fail code", "- id: c1\n  run: a\n  harness: [t]\n  fail_exit_codes: [0]\n", "is not a failing exit code"},
		{"bad fail output", "- id: c1\n  run: a\n  harness: [t]\n  fail_output: '('\n", "fail_output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			indented := "    " + strings.ReplaceAll(strings.TrimSuffix(tc.cases, "\n"), "\n", "\n    ") + "\n"
			_, err := Parse([]byte("acceptance:\n  cases:\n"+indented), "test", true)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCaseFails(t *testing.T) {
	p, err := Parse([]byte("acceptance:\n  cases:\n    - {id: plain, run: a, harness: [t]}\n    - {id: go, run: go test, harness: [t], fail_output: '--- FAIL', fail_exit_codes: [1, 3]}\n"), "test", true)
	if err != nil {
		t.Fatal(err)
	}
	plain, gotest := p.Acceptance.Case("plain"), p.Acceptance.Case("go")
	if !slices.Equal(plain.FailExitCodes, []int{1}) {
		t.Fatalf("default fail codes %v", plain.FailExitCodes)
	}
	for _, tc := range []struct {
		c      *Case
		code   int
		output string
		want   bool
	}{
		{plain, 1, "", true}, {plain, 2, "", false}, {plain, 127, "sh: x: not found", false},
		{gotest, 1, "--- FAIL: TestRetry (0.00s)", true}, {gotest, 3, "x\n--- FAIL: TestX", true},
		{gotest, 1, "./retry.go:9: undefined: Backoff", false}, {gotest, 2, "--- FAIL: TestX", false},
	} {
		if got := tc.c.Fails(tc.code, tc.output); got != tc.want {
			t.Errorf("%s exit %d %q: %v", tc.c.ID, tc.code, tc.output, got)
		}
	}
}

func TestRepoRelative(t *testing.T) {
	for p, want := range map[string]bool{
		"a.go": true, "dir/a.go": true, "": false, "/etc/x": false, "../x": false, "a/../b": false,
		"./a": false, ".": false, "a//b": false, `a\b`: false,
	} {
		if RepoRelative(p) != want {
			t.Errorf("%q: %v", p, !want)
		}
	}
}

func TestCoveringAndRequired(t *testing.T) {
	a := Acceptance{RequireCases: []string{"billing/**", "api/*.go"}, Cases: []Case{
		{ID: "c1", Run: "a", Covers: []string{"billing/**"}, Faults: []Fault{{ID: "f1"}, {ID: "f2"}}},
		{ID: "c2", Run: "b", Covers: []string{"web/**"}},
		{ID: "c3", Run: "c", Covers: []string{"billing/retry.go"}},
	}}
	need := a.Required([]string{"billing/retry.go", "api/x.go", "docs/r.md"})
	if !reflect.DeepEqual(need, []string{"billing/retry.go", "api/x.go"}) {
		t.Fatalf("required %v", need)
	}
	cases, uncovered := a.Covering(need)
	if len(cases) != 2 || cases[0].ID != "c1" || cases[1].ID != "c3" || !reflect.DeepEqual(uncovered, []string{"api/x.go"}) {
		t.Fatalf("covering %+v uncovered %v", cases, uncovered)
	}
	if a.Case("c2") == nil || a.Case("c9") != nil || !reflect.DeepEqual(a.Cases[0].FaultIDs(), []string{"f1", "f2"}) {
		t.Fatal("lookup")
	}
	h := a.Cases[0].Hash()
	a.Cases[0].Run = "a2"
	if a.Cases[0].Hash() == h {
		t.Fatal("the case hash ignores the command")
	}
	s := Sensitive{Paths: []string{"auth/**"}}
	if got := s.Touched([]string{"auth/login.go", "web/x.ts"}); !reflect.DeepEqual(got, []string{"auth/login.go"}) {
		t.Fatalf("touched %v", got)
	}
}
