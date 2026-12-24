package policy

import (
	"strings"
	"testing"
)

func TestChecksValidation(t *testing.T) {
	step := func(extra string) string {
		return "checks:\n  unit:\n    - name: s\n      run: go test {packages}\n" + extra
	}
	for _, tc := range []struct {
		name, doc, want string // want: "" = valid, else a substring of the error
	}{
		{"when changed", step("      when: [{changed: [orchard/]}]\n"), ""},
		{"when not", step("      when: [{not: {exists: studio/package.json}}]\n"), ""},
		{"when ref", step("      when: [{ref: refs/remotes/origin/datasets}]\n"), ""},
		{"when file", step("      when: [{file: sample.sh, contains: [\"plums)\"]}]\n"), ""},
		{"when two kinds", step("      when: [{changed: [a/], exists: b}]\n"), "exactly one of"},
		{"when empty", step("      when: [{}]\n"), "exactly one of"},
		{"contains without file", step("      when: [{contains: [x]}]\n"), "file and contains go together"},
		{"file without contains", step("      when: [{file: x}]\n"), "file and contains go together"},
		{"exists escapes", step("      when: [{exists: ../x}]\n"), "inside the repository"},
		{"file absolute", step("      when: [{file: /etc/passwd, contains: [x]}]\n"), "inside the repository"},
		{"not nests validation", step("      when: [{not: {}}]\n"), "exactly one of"},
		{"changed glob", step("      when: [{changed: ['[']}]\n"), "checks.unit"},
		{"packages", step("      packages: {dir: orchard, match: '*.go'}\n"), ""},
		{"packages dir escapes", step("      packages: {dir: .., match: '*.go'}\n"), "packages.dir"},
		{"packages no match", step("      packages: {dir: orchard}\n"), "packages.match is required"},
		{"packages bad match", step("      packages: {dir: orchard, match: '['}\n"), "packages.match"},
		{"packages no placeholder", "checks:\n  unit:\n    - {name: s, run: go test ./..., packages: {dir: orchard, match: '*.go'}}\n", "needs {packages}"},
		{"modules", step("      modules: [orchard, plum]\n"), ""},
		{"modules with input-files", step("      modules: [orchard]\n      reuse: input-files\n      inputs: [a/]\n"), "go-module-closure only"},
		{"module escapes", step("      modules: [../x]\n"), "inside the repository"},
		{"negative timeout", step("      timeout: -1s\n"), "negative timeout"},
		{"slot", step("      slot: {name: sample-race, max: 2}\n"), ""},
		{"slot without max", step("      slot: {name: sample-race}\n"), "slot needs a name"},
		{"slot name escapes", step("      slot: {name: ../x, max: 1}\n"), "slot needs a name"},
		{"prepare", "checks:\n  prepare: [make deps]\n", ""},
		{"prepare empty", "checks:\n  prepare: ['  ']\n", "checks.prepare"},
		{"disable needs no run", "checks:\n  unit:\n    - {name: make test, disable: true}\n", ""},
		{"replace is not a policy key", "checks:\n  replace: true\n  unit:\n    - {name: a, run: x}\n", "replace"},
	} {
		_, err := Parse([]byte(tc.doc), tc.name, true)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case tc.want != "" && err == nil:
			t.Errorf("%s: expected an error containing %q", tc.name, tc.want)
		case tc.want != "" && !strings.Contains(err.Error(), tc.want):
			t.Errorf("%s: error %q lacks %q", tc.name, err, tc.want)
		}
	}
}

// A policy file never replaces the detected plan: only the legacy
// config.json translation sets Replace.
func TestReplaceOnlyFromLegacy(t *testing.T) {
	p, err := Parse([]byte("checks:\n  replace: true\n  unit:\n    - {name: a, run: x}\n"), "p", false)
	if err != nil || p.Checks.Replace || len(p.Warnings) != 1 {
		t.Fatalf("loose parse: %v %+v %v", err, p.Checks, p.Warnings)
	}
	p, err = FromLegacy([]byte(`{"unit_checks": ["make test"]}`), "config.json")
	if err != nil || !p.Checks.Replace {
		t.Fatalf("legacy: %v %+v", err, p.Checks)
	}
}
