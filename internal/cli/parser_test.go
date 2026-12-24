package cli

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var testSpec = Spec{
	Flags: []Flag{
		{Name: "train", Kind: Optional, Const: "__ACTIVE__"},
		{Name: "record", Kind: Value, Choices: []string{"pass", "block"}},
		{Name: "reviewed-sha", Kind: Value},
		{Name: "reviewer", Kind: Value},
		{Name: "on", Kind: List},
		{Name: "fix", Kind: Bool},
		{Name: "dual", Kind: BoolOpt},
		{Name: "timeout", Kind: Value},
		{Name: "base", Short: "b", Kind: Value, Default: "origin/main"},
		{Name: "continue", Kind: Bool},
		{Name: "abort", Kind: Bool},
	},
	Positionals: []Positional{{Name: "unit", Nargs: Opt}},
	Exclusive:   [][]string{{"continue", "abort"}},
}

func parse(t *testing.T, s Spec, argv ...string) *Args {
	t.Helper()
	a, err := s.Parse(argv)
	if err != nil {
		t.Fatalf("%v: %v", argv, err)
	}
	return a
}

func parseErr(t *testing.T, s Spec, want string, argv ...string) {
	t.Helper()
	_, err := s.Parse(argv)
	var ue *UsageError
	if !errors.As(err, &ue) || !strings.Contains(ue.Msg, want) {
		t.Fatalf("%v: got %v, want usage error containing %q", argv, err, want)
	}
}

func TestParserArgparseBehaviours(t *testing.T) {
	a := parse(t, testSpec, "--rec", "pass", "u1", "--reviewed=abc", "--on", "x", "--on=y", "--fix", "--no-dual")
	if a.String("record") != "pass" || a.String("unit") != "u1" || a.String("reviewed-sha") != "abc" {
		t.Fatalf("values: %+v", a.vals)
	}
	if got := a.Strings("on"); len(got) != 2 || got[1] != "y" || !a.Bool("fix") || *a.OptBool("dual") {
		t.Fatalf("list/bool: %+v", a.vals)
	}
	if a.OptBool("missing") != nil || a.String("base") != "origin/main" {
		t.Fatal("defaults")
	}
	// An optional-value flag takes the next bare word, else its const.
	if a := parse(t, testSpec, "--train", "0.7.16"); a.String("train") != "0.7.16" || a.Has("unit") {
		t.Fatalf("optional with value: %+v", a.vals)
	}
	if a := parse(t, testSpec, "--train", "--fix"); a.String("train") != "__ACTIVE__" {
		t.Fatalf("optional const: %+v", a.vals)
	}
	if a := parse(t, testSpec, "-bupstream/main", "--", "--odd"); a.String("base") != "upstream/main" || a.String("unit") != "--odd" {
		t.Fatalf("short and --: %+v", a.vals)
	}
	if d, err := parse(t, testSpec, "--timeout", "90").Duration("timeout", 0); err != nil || d != 90*time.Second {
		t.Fatalf("seconds: %v %v", d, err)
	}
	if d, err := parse(t, testSpec, "--timeout", "15m").Duration("timeout", 0); err != nil || d != 15*time.Minute {
		t.Fatalf("duration: %v %v", d, err)
	}

	parseErr(t, testSpec, "ambiguous option: --re could match", "--re", "x")
	parseErr(t, testSpec, "invalid choice: 'maybe'", "--record", "maybe")
	parseErr(t, testSpec, "expected one argument", "--reviewer")
	parseErr(t, testSpec, "unrecognized arguments: u2", "u1", "u2")
	parseErr(t, testSpec, "unrecognized arguments: --nope", "--nope")
	parseErr(t, testSpec, "not allowed with argument", "--continue", "--abort")
	parseErr(t, testSpec, "ignored explicit argument", "--fix=yes")
	if _, err := testSpec.Parse([]string{"--he"}); err != errHelp {
		t.Fatalf("help: %v", err)
	}
}

func TestParserPositionalNargs(t *testing.T) {
	s := Spec{Positionals: []Positional{{Name: "unit", Nargs: One}, {Name: "units", Nargs: Any}, {Name: "last", Nargs: One}}}
	a := parse(t, s, "a", "b", "c", "d")
	if a.String("unit") != "a" || strings.Join(a.Strings("units"), ",") != "b,c" || a.String("last") != "d" {
		t.Fatalf("%+v", a.vals)
	}
	parseErr(t, s, "required: last", "a")
	some := Spec{Positionals: []Positional{{Name: "units", Nargs: Some}}, Flags: []Flag{{Name: "req", Kind: Value, Required: true}}}
	parseErr(t, some, "required: units, --req")
}

func TestSpecValidation(t *testing.T) {
	bad := []Spec{
		{Flags: []Flag{{Name: "x"}, {Name: "x"}}},
		{Flags: []Flag{{Name: "x", Kind: Optional}}},
		{Flags: []Flag{{Name: "x", Short: "h"}}},
		{Flags: []Flag{{Name: "x"}}, Positionals: []Positional{{Name: "x"}}},
		{Exclusive: [][]string{{"nope"}}},
	}
	for i, s := range bad {
		if s.validate("t") == nil {
			t.Errorf("spec %d accepted", i)
		}
	}
}
