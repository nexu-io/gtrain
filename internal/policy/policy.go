// Package policy loads the repository policy file `.train/policy` (YAML; JSON
// is valid YAML). Everything repository-specific lives there: check plans,
// review settings, sensitive paths, budgets, forge, upstream sync, scopes,
// log retention, event sinks and the judge version. The CLI code names no
// repository.
//
// One file per section so each owner edits only theirs; this file (root,
// Load, Parse, defaults, validation driver, DefHash, Duration, legacy
// config.json translation) is stable contract.
package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// Path is the policy file, relative to the repository root.
const Path = ".train/policy"

// Policy is the parsed `.train/policy`.
type Policy struct {
	Version    int        `yaml:"version" json:"version"`
	Checks     Checks     `yaml:"checks" json:"checks"`
	Review     Review     `yaml:"review" json:"review"`
	Sensitive  Sensitive  `yaml:"sensitive" json:"sensitive"`
	Acceptance Acceptance `yaml:"acceptance" json:"acceptance"`
	Budgets    Budgets    `yaml:"budgets" json:"budgets"`
	Forge      Forge      `yaml:"forge" json:"forge"`
	Upstream   Upstream   `yaml:"upstream" json:"upstream"`
	Release    Release    `yaml:"release" json:"release"`
	Schedule   Schedule   `yaml:"schedule" json:"schedule"`
	Scopes     Scopes     `yaml:"scopes" json:"scopes"`
	Worker     Worker     `yaml:"worker" json:"worker"`
	Logs       Logs       `yaml:"logs" json:"logs"`
	Sinks      Sinks      `yaml:"sinks" json:"sinks"`
	JudgeRef   string     `yaml:"judge_ref" json:"judge_ref,omitempty"`

	// Source says where the policy came from: the file path, "default", or
	// "<state dir>/config.json (legacy)".
	Source string `yaml:"-" json:"-"`
	// Warnings are non-fatal problems (unknown keys outside `policy check`,
	// legacy translation notes). Callers print them once.
	Warnings []string `yaml:"-" json:"-"`
}

// Default returns the policy used when a repository has no policy file.
func Default() *Policy {
	p := &Policy{Source: "default"}
	p.setDefaults()
	return p
}

func (p *Policy) setDefaults() {
	if p.Version == 0 {
		p.Version = 1
	}
	p.Checks.setDefaults()
	p.Review.setDefaults()
	p.Sensitive.setDefaults()
	p.Acceptance.setDefaults()
	p.Budgets.setDefaults()
	p.Forge.setDefaults()
	p.Upstream.setDefaults()
	p.Schedule.setDefaults()
	p.Scopes.setDefaults()
	p.Worker.setDefaults()
	p.Logs.setDefaults()
	p.Sinks.setDefaults()
}

// problems collects validation messages, prefixed with the section.
type problems struct{ errs []error }

func (pr *problems) add(section, format string, args ...any) {
	pr.errs = append(pr.errs, fmt.Errorf("%s: %s", section, fmt.Sprintf(format, args...)))
}

// Validate checks every section; the error lists all problems.
func (p *Policy) Validate() error {
	var pr problems
	if p.Version != 1 {
		pr.add("version", "unsupported version %d (expected 1)", p.Version)
	}
	p.Checks.validate(&pr)
	p.Review.validate(&pr)
	p.Sensitive.validate(&pr)
	p.Acceptance.validate(&pr)
	p.Budgets.validate(&pr)
	p.Forge.validate(&pr)
	p.Upstream.validate(&pr)
	p.Release.validate(&pr)
	p.Schedule.validate(&pr)
	p.Scopes.validate(&pr)
	p.Worker.validate(&pr)
	p.Logs.validate(&pr)
	p.Sinks.validate(&pr)
	p.validateJudgeRef(&pr)
	return errors.Join(pr.errs...)
}

// Parse decodes a policy. Unknown keys are an error when strict (`policy
// check`) and a warning otherwise. Defaults fill unset fields, then the
// result is validated.
func Parse(data []byte, source string, strict bool) (*Policy, error) {
	p := &Policy{}
	if err := decode(data, p, true); err != nil {
		loose := &Policy{}
		if lerr := decode(data, loose, false); lerr != nil {
			return nil, fmt.Errorf("%s: %w", source, lerr)
		}
		if strict {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		p = loose
		p.Warnings = append(p.Warnings, fmt.Sprintf("%s: %v (ignored)", source, err))
	}
	p.Source = source
	p.setDefaults()
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return p, nil
}

func decode(data []byte, into *Policy, known bool) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(known)
	if err := dec.Decode(into); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// Load reads <repoRoot>/.train/policy. Without one, a legacy
// <stateDir>/config.json is translated (with a warning); without either, the
// defaults apply.
func Load(repoRoot, stateDir string, strict bool) (*Policy, error) {
	path := filepath.Join(repoRoot, Path)
	data, err := os.ReadFile(path)
	if err == nil {
		return Parse(data, path, strict)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if stateDir != "" {
		legacy := filepath.Join(stateDir, "config.json")
		data, err := os.ReadFile(legacy)
		if err == nil {
			return FromLegacy(data, legacy)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return Default(), nil
}

// FromLegacy translates a legacy config.json:
// unit_checks / train_checks replace the detected plan (checks.replace) and
// run one at a time; check_env → checks.env; sync_cmd / sync_timeout_s →
// upstream; review_model → review.l1/l2.models; worker_model → worker.model;
// dual_review_paths (a regex) → review.dual_paths_regex.
func FromLegacy(data []byte, source string) (*Policy, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	p := &Policy{Source: source + " (legacy)"}
	p.Warnings = append(p.Warnings, fmt.Sprintf("%s is a legacy configuration; move it to %s", source, Path))
	str := func(key string) (string, error) {
		var s string
		err := json.Unmarshal(raw[key], &s)
		return s, err
	}
	steps := func(key string) ([]Check, error) {
		var cmds []string
		if err := json.Unmarshal(raw[key], &cmds); err != nil {
			return nil, err
		}
		var out []Check
		for i, c := range cmds {
			out = append(out, Check{Name: "config:" + strconv.Itoa(i+1), Run: c, Exclusive: true})
		}
		return out, nil
	}
	var errs []error
	for key := range raw {
		var err error
		switch key {
		case "unit_checks":
			p.Checks.Unit, err = steps(key)
			p.Checks.Replace = p.Checks.Replace || len(p.Checks.Unit) > 0
		case "train_checks":
			p.Checks.Train, err = steps(key)
			p.Checks.Replace = p.Checks.Replace || len(p.Checks.Train) > 0
		case "check_env":
			var env map[string]any
			if err = json.Unmarshal(raw[key], &env); err == nil {
				p.Checks.Env = map[string]string{}
				for k, v := range env {
					p.Checks.Env[k] = fmt.Sprint(v)
				}
			}
		case "sync_cmd":
			p.Upstream.SyncCmd, err = str(key)
		case "sync_timeout_s":
			var secs float64
			if err = json.Unmarshal(raw[key], &secs); err == nil {
				p.Upstream.Timeout = Duration(time.Duration(secs * float64(time.Second)))
			}
		case "review_model":
			var m string
			if m, err = str(key); err == nil && m != "" {
				p.Review.L1.Models = []string{m}
				p.Review.L2.Models = []string{m}
			}
		case "worker_model":
			p.Worker.Model, err = str(key)
		case "dual_review_paths":
			p.Review.DualPathsRegex, err = str(key)
		default:
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s: unknown key %q ignored", source, key))
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", source, key, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	p.setDefaults()
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return p, nil
}

// DefHash is sha256 (hex) of the canonical JSON of v: encoding/json with
// struct fields in declaration order and map keys sorted. Receipts record
// the DefHash of the check definition they ran; a different hash makes them
// stale.
func DefHash(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("policy: DefHash: %v", err))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Duration is a time.Duration written as "15m" / "90s" (or a number of
// seconds) in the policy, and as its string form in JSON.
type Duration time.Duration

// D returns the duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

func (d Duration) String() string { return time.Duration(d).String() }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: duration must be a scalar", n.Line)
	}
	if secs, err := strconv.ParseFloat(n.Value, 64); err == nil {
		*d = Duration(time.Duration(secs * float64(time.Second)))
		return nil
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	*d = Duration(v)
	return err
}
