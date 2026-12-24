package cli

// An argparse-compatible parser: options and positionals interleave, both
// --x=v and --x v, unique long-option prefixes are accepted (allow_abbrev),
// optional-value flags take the next bare word or their Const, --x/--no-x
// pairs, repeatable options, choices, required options, mutually exclusive
// groups and `--`. Usage errors exit 64 (argparse used 2).

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kind is how a flag takes values.
type Kind int

const (
	Bool     Kind = iota // --x
	Value                // --x V; the last one wins
	List                 // --x V, repeatable
	Optional             // --x [V]; given bare it takes Const
	BoolOpt              // --x / --no-x; absent = unset
)

// Flag is one option.
type Flag struct {
	Name     string // long name without dashes
	Short    string // one letter without the dash, optional
	Kind     Kind
	Const    string // Optional: the value when given without one
	Default  string // Value/Optional: the value when absent
	Choices  []string
	Metavar  string
	Help     string
	Required bool
	Hidden   bool
}

// Nargs is how many words a positional takes.
type Nargs int

const (
	One  Nargs = iota // exactly one
	Opt               // ?
	Any               // *
	Some              // +
)

// Positional is one positional argument.
type Positional struct {
	Name    string
	Nargs   Nargs
	Choices []string
	Help    string
}

// Spec is a command's arguments. Flag and positional names share one
// namespace in Args.
type Spec struct {
	Flags            []Flag
	Positionals      []Positional
	Exclusive        [][]string // groups of flag names; at most one per group
	RequireSeparator bool       // accept positional words only after --
}

// UsageError is a command-line error; it exits 64 after the usage line.
type UsageError struct{ Msg string }

func (e *UsageError) Error() string { return e.Msg }

func usagef(format string, args ...any) error { return &UsageError{fmt.Sprintf(format, args...)} }

// errHelp asks for the help text.
var errHelp = errors.New("help requested")

// Args holds parsed values.
type Args struct {
	vals map[string][]string
	set  map[string]bool
}

func newArgs() *Args { return &Args{vals: map[string][]string{}, set: map[string]bool{}} }

// Has reports whether a flag or positional was given.
func (a *Args) Has(name string) bool { return a.set[name] }

// Bool is a Bool flag.
func (a *Args) Bool(name string) bool { return a.set[name] && last(a.vals[name]) == "true" }

// OptBool is a BoolOpt flag: nil when absent.
func (a *Args) OptBool(name string) *bool {
	if !a.set[name] {
		return nil
	}
	v := last(a.vals[name]) == "true"
	return &v
}

// String is the value of a Value/Optional flag or a single positional.
func (a *Args) String(name string) string { return last(a.vals[name]) }

// Strings is every value of a List flag or a multi-word positional.
func (a *Args) Strings(name string) []string { return append([]string(nil), a.vals[name]...) }

// Int parses a value; absent gives def.
func (a *Args) Int(name string, def int) (int, error) {
	s := a.String(name)
	if s == "" {
		return def, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, usagef("argument --%s: invalid int value: '%s'", name, s)
	}
	return n, nil
}

// Duration parses a value as a Go duration ("90s", "15m") or a number of
// seconds; absent gives def.
func (a *Args) Duration(name string, def time.Duration) (time.Duration, error) {
	s := a.String(name)
	if s == "" {
		return def, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f >= 0 {
		return time.Duration(f * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, usagef("argument --%s: invalid duration: '%s'", name, s)
	}
	return d, nil
}

func last(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}

func (a *Args) put(f *Flag, v string) {
	if f.Kind == List {
		a.vals[f.Name] = append(a.vals[f.Name], v)
	} else {
		a.vals[f.Name] = []string{v}
	}
	a.set[f.Name] = true
}

// optionString is one spelling of a long option.
type optionString struct {
	text string // without dashes
	flag *Flag
	neg  bool // --no-x of a BoolOpt
}

func (s *Spec) longOptions() []optionString {
	opts := []optionString{{text: "help"}}
	for i := range s.Flags {
		f := &s.Flags[i]
		opts = append(opts, optionString{text: f.Name, flag: f})
		if f.Kind == BoolOpt {
			opts = append(opts, optionString{text: "no-" + f.Name, flag: f, neg: true})
		}
	}
	return opts
}

func (s *Spec) lookupLong(name string) (optionString, error) {
	var matches []optionString
	for _, o := range s.longOptions() {
		if o.text == name {
			return o, nil
		}
		if strings.HasPrefix(o.text, name) {
			matches = append(matches, o)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return optionString{}, usagef("unrecognized arguments: --%s", name)
	}
	var names []string
	for _, m := range matches {
		names = append(names, "--"+m.text)
	}
	return optionString{}, usagef("ambiguous option: --%s could match %s", name, strings.Join(names, ", "))
}

func (s *Spec) lookupShort(c string) *Flag {
	for i := range s.Flags {
		if s.Flags[i].Short == c {
			return &s.Flags[i]
		}
	}
	return nil
}

func isNumber(s string) bool { _, err := strconv.ParseFloat(s, 64); return err == nil }

func looksLikeFlag(s string) bool { return len(s) > 1 && s[0] == '-' && !isNumber(s) }

func checkChoice(what, v string, choices []string) error {
	if len(choices) == 0 {
		return nil
	}
	for _, c := range choices {
		if c == v {
			return nil
		}
	}
	return usagef("argument %s: invalid choice: '%s' (choose from %s)", what, v, quoteList(choices))
}

func quoteList(list []string) string {
	q := make([]string, len(list))
	for i, s := range list {
		q[i] = "'" + s + "'"
	}
	return strings.Join(q, ", ")
}

// Parse parses argv against the spec.
func (s *Spec) Parse(argv []string) (*Args, error) {
	a, rest, err := s.parse(argv, false)
	if err != nil {
		return nil, err
	}
	return a, s.finish(a, rest)
}

// parse consumes options; with stop it returns at the first positional
// (the top-level parser stops at the command name).
func (s *Spec) parse(argv []string, stop bool) (*Args, []string, error) {
	a := newArgs()
	var pos []string
	for i := 0; i < len(argv); i++ {
		tok := argv[i]
		switch {
		case tok == "--":
			if stop {
				return a, argv[i+1:], nil
			}
			pos = append(pos, argv[i+1:]...)
			i = len(argv)
		case strings.HasPrefix(tok, "--"):
			name, val, hasVal := strings.Cut(tok[2:], "=")
			o, err := s.lookupLong(name)
			if err != nil {
				return nil, nil, err
			}
			if o.flag == nil {
				return nil, nil, errHelp
			}
			n, err := s.take(a, o.flag, "--"+o.text, o.neg, val, hasVal, argv[i+1:])
			if err != nil {
				return nil, nil, err
			}
			i += n
		case looksLikeFlag(tok):
			c := tok[1:2]
			if c == "h" && len(tok) == 2 {
				return nil, nil, errHelp
			}
			f := s.lookupShort(c)
			if f == nil {
				return nil, nil, usagef("unrecognized arguments: %s", tok)
			}
			val, hasVal := tok[2:], len(tok) > 2
			n, err := s.take(a, f, "-"+c, false, val, hasVal, argv[i+1:])
			if err != nil {
				return nil, nil, err
			}
			i += n
		default:
			if stop {
				return a, argv[i:], nil
			}
			if s.RequireSeparator {
				return nil, nil, usagef("unexpected argument %q (use -- before command arguments)", tok)
			}
			pos = append(pos, tok)
		}
	}
	return a, pos, nil
}

// take stores one option and returns how many following words it used.
func (s *Spec) take(a *Args, f *Flag, spelled string, neg bool, val string, hasVal bool, next []string) (int, error) {
	used := 0
	switch f.Kind {
	case Bool, BoolOpt:
		if hasVal {
			return 0, usagef("argument %s: ignored explicit argument '%s'", spelled, val)
		}
		val = strconv.FormatBool(!neg)
	case Value, List:
		if !hasVal {
			if len(next) == 0 || looksLikeFlag(next[0]) {
				return 0, usagef("argument %s: expected one argument", spelled)
			}
			val, used = next[0], 1
		}
	case Optional:
		if !hasVal {
			if len(next) > 0 && !looksLikeFlag(next[0]) {
				val, used = next[0], 1
			} else {
				val = f.Const
			}
		}
	}
	if f.Kind != Bool && f.Kind != BoolOpt && !(f.Kind == Optional && val == f.Const) {
		if err := checkChoice(spelled, val, f.Choices); err != nil {
			return 0, err
		}
	}
	a.put(f, val)
	return used, nil
}

// finish assigns positionals and checks requirements.
func (s *Spec) finish(a *Args, pos []string) error {
	minAfter := func(k int) int {
		n := 0
		for _, p := range s.Positionals[k:] {
			if p.Nargs == One || p.Nargs == Some {
				n++
			}
		}
		return n
	}
	i := 0
	var missing []string
	for k, p := range s.Positionals {
		avail := len(pos) - i - minAfter(k+1)
		take := 0
		left := len(pos) - i
		switch p.Nargs {
		case One:
			take = min(1, left) // a required word is taken even if a later one starves
		case Opt:
			take = min(1, max(avail, 0))
		case Any:
			take = max(avail, 0)
		case Some:
			take = max(avail, min(1, left))
		}
		if take == 0 && (p.Nargs == One || p.Nargs == Some) {
			missing = append(missing, p.Name)
			continue
		}
		for _, v := range pos[i : i+take] {
			if err := checkChoice(p.Name, v, p.Choices); err != nil {
				return err
			}
		}
		if take > 0 {
			a.vals[p.Name] = append([]string(nil), pos[i:i+take]...)
			a.set[p.Name] = true
		}
		i += take
	}
	if i < len(pos) {
		return usagef("unrecognized arguments: %s", strings.Join(pos[i:], " "))
	}
	for _, f := range s.Flags {
		if f.Required && !a.set[f.Name] {
			missing = append(missing, "--"+f.Name)
		}
		if !a.set[f.Name] && f.Default != "" {
			a.vals[f.Name] = []string{f.Default}
		}
	}
	if len(missing) > 0 {
		return usagef("the following arguments are required: %s", strings.Join(missing, ", "))
	}
	for _, group := range s.Exclusive {
		var given []string
		for _, name := range group {
			if a.set[name] {
				given = append(given, "--"+name)
			}
		}
		if len(given) > 1 {
			return usagef("argument %s: not allowed with argument %s", given[1], given[0])
		}
	}
	return nil
}

func (f Flag) metavar() string {
	if f.Metavar != "" {
		return f.Metavar
	}
	if len(f.Choices) > 0 {
		return "{" + strings.Join(f.Choices, ",") + "}"
	}
	return strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
}

func (f Flag) spelling() string {
	name := "--" + f.Name
	if f.Short != "" {
		name = "-" + f.Short
	}
	switch f.Kind {
	case Value, List:
		return name + " " + f.metavar()
	case Optional:
		return name + " [" + f.metavar() + "]"
	case BoolOpt:
		return "--" + f.Name + " | --no-" + f.Name
	}
	return name
}

func (p Positional) spelling() string {
	switch p.Nargs {
	case Opt:
		return "[" + p.Name + "]"
	case Any:
		return "[" + p.Name + " ...]"
	case Some:
		return p.Name + " [" + p.Name + " ...]"
	}
	return p.Name
}

// Usage is the one-line usage of a command.
func (s *Spec) Usage(prog string) string {
	parts := []string{"usage: " + prog, "[-h]"}
	for _, f := range s.Flags {
		if f.Hidden {
			continue
		}
		if f.Required {
			parts = append(parts, f.spelling())
		} else {
			parts = append(parts, "["+f.spelling()+"]")
		}
	}
	for _, p := range s.Positionals {
		parts = append(parts, p.spelling())
	}
	return strings.Join(parts, " ")
}

// Help is the full help text.
func (s *Spec) Help(prog, summary string) string {
	var b strings.Builder
	b.WriteString(s.Usage(prog) + "\n")
	if summary != "" {
		b.WriteString("\n" + summary + "\n")
	}
	if len(s.Positionals) > 0 {
		b.WriteString("\npositional arguments:\n")
		for _, p := range s.Positionals {
			fmt.Fprintf(&b, "  %-24s %s\n", p.Name, p.Help)
		}
	}
	b.WriteString("\noptions:\n")
	fmt.Fprintf(&b, "  %-24s %s\n", "-h, --help", "show this help message and exit")
	flags := append([]Flag(nil), s.Flags...)
	sort.SliceStable(flags, func(i, j int) bool { return flags[i].Name < flags[j].Name })
	for _, f := range flags {
		if !f.Hidden {
			fmt.Fprintf(&b, "  %-24s %s\n", f.spelling(), f.Help)
		}
	}
	return b.String()
}

// validate catches spec mistakes at registration.
func (s *Spec) validate(cmd string) error {
	seen := map[string]bool{"help": true}
	shorts := map[string]bool{"h": true}
	for _, f := range s.Flags {
		if f.Name == "" || seen[f.Name] || (f.Kind == BoolOpt && seen["no-"+f.Name]) {
			return fmt.Errorf("%s: duplicate or empty flag %q", cmd, f.Name)
		}
		seen[f.Name] = true
		if f.Short != "" {
			if len(f.Short) != 1 || shorts[f.Short] {
				return fmt.Errorf("%s: bad short flag %q", cmd, f.Short)
			}
			shorts[f.Short] = true
		}
		if f.Kind == Optional && f.Const == "" {
			return fmt.Errorf("%s: optional flag %q needs a Const", cmd, f.Name)
		}
	}
	for _, p := range s.Positionals {
		if p.Name == "" || seen[p.Name] {
			return fmt.Errorf("%s: duplicate or empty positional %q", cmd, p.Name)
		}
		seen[p.Name] = true
	}
	for _, g := range s.Exclusive {
		for _, n := range g {
			if !seen[n] {
				return fmt.Errorf("%s: exclusive group names unknown flag %q", cmd, n)
			}
		}
	}
	return nil
}
