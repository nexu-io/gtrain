// Package modelcfg reads the model configuration: which runner and model
// each gtrain session uses (the `run` worker, the L1 reviewer of every
// tier, the L2 reviewer, the Verifier, the fallback reviewer and the second
// family of a dual review), the aliases of model names, the model families
// and the scouting-tier models that may not sign off.
//
// No model is named in gtrain's code: every choice comes from this file or
// from the agent roles it falls back to. A choice nothing configures is an
// error that names its key.
//
// Where the file is (first that exists wins, the whole file, no merging):
//
//  1. $GTRAIN_MODELS (an explicit path; it must exist)
//  2. $XDG_CONFIG_HOME/gtrain/models.yaml
//  3. $HOME/.config/gtrain/models.yaml
//
// A key the file does not set (or every key, without a file) falls back to
// an agent role, ~/.config/gtrain/roles/<role>.toml (backend, model, effort; the
// directory is roles_dir in the file): execution → coder, the review tiers
// and review.l2 → analyst. Every other key has no fallback. An entry may
// also name a role itself ({role: coder}).
//
// Above the file, the command line, the TRAIN_*_MODEL environment and the
// repository policy (review.l1/l2.models, worker.model,
// worker.runners.<name>.model) still win, as before.
package modelcfg

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/nexu-io/gtrain/internal/proc"
)

// FileName is the configuration file under the config directory.
const FileName = "gtrain/models.yaml"

// EnvPath names an explicit configuration file.
const EnvPath = "GTRAIN_MODELS"

// Keys of the model choices.
const (
	KeyExecution  = "execution"
	KeyL1Prefix   = "review.l1."
	KeyL1S        = "review.l1.S"
	KeyL1M        = "review.l1.M"
	KeyL1L        = "review.l1.L"
	KeySensitive  = "review.l1.sensitive"
	KeyL2         = "review.l2"
	KeyVerifier   = "review.verifier"
	KeyFallback   = "review.fallback"    // .<family>
	KeyDualSecond = "review.dual_second" // .<family>
	KeyFamilies   = "families"
)

// roleFallback is the agent role a key falls back to when the file does not
// set it.
var roleFallback = map[string]string{
	KeyExecution: "coder",
	KeyL1S:       "analyst", KeyL1M: "analyst", KeyL1L: "analyst", KeySensitive: "analyst",
	KeyL2: "analyst",
}

// Entry is one model choice: a runner (claude, codex, agy, or a worker
// runner of the policy), a model ID as that runner takes it, and for codex
// a reasoning effort. Role takes all three from an agent role instead.
type Entry struct {
	Runner string `yaml:"runner"`
	Model  string `yaml:"model"`
	Effort string `yaml:"effort"`
	Role   string `yaml:"role"`
	// CLIDefault (execution only) passes no model: the worker CLI picks
	// its own. It is an explicit choice, never assumed.
	CLIDefault bool `yaml:"cli_default"`
}

// Entries is a list of choices, tried in order; a single mapping is a list
// of one.
type Entries []Entry

// UnmarshalYAML takes a mapping or a sequence.
func (es *Entries) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		var e Entry
		if err := n.Decode(&e); err != nil {
			return err
		}
		*es = Entries{e}
		return nil
	}
	var list []Entry
	if err := n.Decode(&list); err != nil {
		return err
	}
	*es = list
	return nil
}

// Family is a model family: a dual review needs two. A model belongs to
// the first family one of whose prefixes starts its name, else to the
// family whose runner serves it.
type Family struct {
	Name     string   `yaml:"name"`
	Runner   string   `yaml:"runner"`
	Prefixes []string `yaml:"prefixes"`
}

// L1 holds the L1 reviewer by tier.
type L1 struct {
	S         Entries `yaml:"S"`
	M         Entries `yaml:"M"`
	L         Entries `yaml:"L"`
	Sensitive Entries `yaml:"sensitive"`
}

// Review holds the reviewers.
type Review struct {
	L1         L1                 `yaml:"l1"`
	L2         Entries            `yaml:"l2"`
	Verifier   Entries            `yaml:"verifier"`
	Fallback   map[string]Entries `yaml:"fallback"`
	DualSecond map[string]Entries `yaml:"dual_second"`
}

// File is the configuration file.
type File struct {
	RolesDir  string           `yaml:"roles_dir"`
	Execution Entries          `yaml:"execution"`
	Review    Review           `yaml:"review"`
	Families  []Family         `yaml:"families"`
	Aliases   map[string]Entry `yaml:"aliases"`
	Scouting  []string         `yaml:"scouting"`
}

// Config is the loaded configuration.
type Config struct {
	File
	// Path is the file read; "" when none exists (roles only).
	Path string
	// Searched lists the paths looked at, for error messages.
	Searched []string
	rolesDir string
	roles    map[string]*Choice
}

// Choice is a resolved entry and where it came from.
type Choice struct {
	Runner string
	Model  string
	Effort string
	Key    string // the configuration key
	From   string // the file or role file it came from
}

// MissingError is a choice nothing configures.
type MissingError struct {
	Key      string
	Path     string   // the file read; "" when none exists
	Searched []string // the files looked at
	Detail   string
}

func (e *MissingError) Error() string {
	where := "not set in " + e.Path
	if e.Path == "" {
		where = "no model configuration file found (looked at " + strings.Join(e.Searched, ", ") + ")"
	}
	msg := fmt.Sprintf("no model configured for `%s`: %s", e.Key, where)
	if e.Detail != "" {
		msg += "; " + e.Detail
	}
	return msg + " (see gtrain's README, \"Model configuration\")"
}

// IsMissing reports whether err is a missing model choice.
func IsMissing(err error) bool {
	var m *MissingError
	return errors.As(err, &m)
}

func getenv(env []string, k string) string {
	v, _ := proc.Getenv(env, k)
	return strings.TrimSpace(v)
}

func home(env []string) string {
	if h := getenv(env, "HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// Paths are the configuration files looked at, in order.
func Paths(env []string) []string {
	var out []string
	if x := getenv(env, "XDG_CONFIG_HOME"); x != "" {
		out = append(out, filepath.Join(x, FileName))
	}
	if h := home(env); h != "" {
		if p := filepath.Join(h, ".config", FileName); len(out) == 0 || out[0] != p {
			out = append(out, p)
		}
	}
	return out
}

// Load finds and reads the configuration. No file is not an error (the
// roles may still answer); a file that does not parse is.
func Load(env []string) (*Config, error) {
	c := &Config{}
	if p := getenv(env, EnvPath); p != "" {
		c.Searched = []string{p}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("%s=%s: %w", EnvPath, p, err)
		}
		if err := c.parse(data, p); err != nil {
			return nil, err
		}
	} else {
		c.Searched = Paths(env)
		for _, p := range c.Searched {
			data, err := os.ReadFile(p)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if err := c.parse(data, p); err != nil {
				return nil, err
			}
			c.Searched = []string{p}
			break
		}
	}
	c.rolesDir = expandHome(c.RolesDir, env)
	if c.rolesDir == "" {
		c.rolesDir = filepath.Join(home(env), ".config", "gtrain", "roles")
	} else if c.Path != "" && !filepath.IsAbs(c.rolesDir) {
		c.rolesDir = filepath.Join(filepath.Dir(c.Path), c.rolesDir)
	}
	return c, nil
}

// Parse reads configuration data (for tests and `policy`-style checks).
func Parse(data []byte, path string) (*Config, error) {
	c := &Config{Searched: []string{path}}
	if err := c.parse(data, path); err != nil {
		return nil, err
	}
	return c, nil
}

func expandHome(p string, env []string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		return filepath.Join(home(env), strings.TrimPrefix(p, "~"))
	}
	return p
}

func (c *Config) parse(data []byte, path string) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var f File
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: %w", path, err)
	}
	lower := map[string]Entry{}
	for k, v := range f.Aliases {
		lower[strings.ToLower(strings.TrimSpace(k))] = v
	}
	f.Aliases = lower
	c.File, c.Path = f, path
	return c.validate()
}

func (c *Config) validate() error {
	var probs []string
	check := func(key string, es Entries) {
		for i, e := range es {
			k := fmt.Sprintf("%s[%d]", key, i)
			if e.Role != "" {
				if e.Runner != "" || e.Model != "" || e.Effort != "" {
					probs = append(probs, k+": role excludes runner, model and effort")
				}
				continue
			}
			if e.CLIDefault {
				if key != KeyExecution || strings.TrimSpace(e.Runner) == "" || e.Model != "" || e.Effort != "" {
					probs = append(probs, k+": cli_default is for execution entries, with a runner and no model or effort")
				}
				continue
			}
			if strings.TrimSpace(e.Runner) == "" || strings.TrimSpace(e.Model) == "" {
				probs = append(probs, k+": needs runner and model (or role)")
			}
		}
	}
	check(KeyExecution, c.Execution)
	check(KeyL1S, c.Review.L1.S)
	check(KeyL1M, c.Review.L1.M)
	check(KeyL1L, c.Review.L1.L)
	check(KeySensitive, c.Review.L1.Sensitive)
	check(KeyL2, c.Review.L2)
	check(KeyVerifier, c.Review.Verifier)
	for _, f := range sortedKeys(c.Review.Fallback) {
		check(KeyFallback+"."+f, c.Review.Fallback[f])
	}
	for _, f := range sortedKeys(c.Review.DualSecond) {
		check(KeyDualSecond+"."+f, c.Review.DualSecond[f])
	}
	for _, a := range sortedKeys(c.Aliases) {
		check("aliases."+a, Entries{c.Aliases[a]})
	}
	for i, f := range c.Families {
		if f.Name == "" || f.Runner == "" {
			probs = append(probs, fmt.Sprintf("families[%d]: needs name and runner", i))
		}
	}
	if len(probs) > 0 {
		return fmt.Errorf("%s: %s", c.Path, strings.Join(probs, "; "))
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// entries returns the configured choices for a setting.
func (c *Config) entries(setting string) Entries {
	switch setting {
	case KeyExecution:
		return c.Execution
	case KeyL1S:
		return c.Review.L1.S
	case KeyL1M:
		return c.Review.L1.M
	case KeyL1L:
		return c.Review.L1.L
	case KeySensitive:
		return c.Review.L1.Sensitive
	case KeyL2:
		return c.Review.L2
	case KeyVerifier:
		return c.Review.Verifier
	}
	if f, ok := strings.CutPrefix(setting, KeyFallback+"."); ok {
		return c.Review.Fallback[f]
	}
	if f, ok := strings.CutPrefix(setting, KeyDualSecond+"."); ok {
		return c.Review.DualSecond[f]
	}
	return nil
}

// Candidates are the choices of key in order: the file's, else its role
// fallback. Nothing configured is a *MissingError naming key.
func (c *Config) Candidates(key string) ([]Choice, error) {
	from := c.Path
	es := c.entries(key)
	if len(es) == 0 {
		role, ok := roleFallback[key]
		if !ok {
			return nil, c.Missing(key, "")
		}
		ch, err := c.role(role)
		if err != nil {
			return nil, c.Missing(key, "its fallback "+err.Error())
		}
		ch.Key = key
		return []Choice{*ch}, nil
	}
	out := make([]Choice, 0, len(es))
	for _, e := range es {
		if e.Role != "" {
			ch, err := c.role(e.Role)
			if err != nil {
				return nil, fmt.Errorf("`%s` in %s: %w", key, from, err)
			}
			ch.Key = key
			out = append(out, *ch)
			continue
		}
		out = append(out, Choice{Runner: strings.TrimSpace(e.Runner), Model: strings.TrimSpace(e.Model), Effort: strings.TrimSpace(e.Effort), Key: key, From: from})
	}
	return out, nil
}

// Missing is the error of a key nothing configures.
func (c *Config) Missing(key, detail string) *MissingError {
	return &MissingError{Key: key, Path: c.Path, Searched: c.Searched, Detail: detail}
}

// Alias is the choice an alias names.
func (c *Config) Alias(name string) (Choice, bool) {
	e, ok := c.Aliases[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return Choice{}, false
	}
	if e.Role != "" {
		ch, err := c.role(e.Role)
		if err != nil {
			return Choice{}, false
		}
		return *ch, true
	}
	return Choice{Runner: e.Runner, Model: e.Model, Effort: e.Effort, Key: "aliases." + name, From: c.Path}, true
}

// IsScouting reports whether a model or reviewer label names a
// scouting-tier model (case-insensitive substring of a `scouting` entry).
func (c *Config) IsScouting(s string) bool {
	if c == nil {
		return false
	}
	low := strings.ToLower(s)
	for _, p := range c.Scouting {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" && strings.Contains(low, p) {
			return true
		}
	}
	return false
}

// RoleBackends maps an agent role's backend to a gtrain runner.
var RoleBackends = map[string]string{
	"openai": "codex", "codex": "codex",
	"ant": "claude", "anthropic": "claude", "claude": "claude",
	"agy": "agy",
}

// role reads ~/.config/gtrain/roles/<name>.toml.
func (c *Config) role(name string) (*Choice, error) {
	if ch, ok := c.roles[name]; ok {
		return ch, nil
	}
	p := filepath.Join(c.rolesDir, name+".toml")
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("role %q: %w", name, err)
	}
	kv := tomlStrings(data)
	backend, model := kv["backend"], kv["model"]
	r, ok := RoleBackends[strings.ToLower(backend)]
	if !ok || model == "" {
		return nil, fmt.Errorf("role %q (%s): needs a known backend (%s) and a model", name, p, strings.Join(sortedKeys(RoleBackends), ", "))
	}
	ch := &Choice{Runner: r, Model: model, Effort: kv["effort"], From: "role " + name + " (" + p + ")"}
	if c.roles == nil {
		c.roles = map[string]*Choice{}
	}
	c.roles[name] = ch
	return ch, nil
}

// tomlStrings reads the top-level `key = "string"` pairs of a TOML file,
// skipping multi-line strings and tables (all a role file needs).
func tomlStrings(data []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	inMulti := ""
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if inMulti != "" {
			if strings.Contains(line, inMulti) {
				inMulti = ""
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			break // a table: past the top level
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		for _, q := range []string{`"""`, `'''`} {
			if strings.HasPrefix(v, q) {
				if !strings.Contains(v[3:], q) {
					inMulti = q
				}
				v = ""
			}
		}
		if inMulti != "" || v == "" {
			continue
		}
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
			if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
				out[k] = v[1 : 1+end]
			}
		}
	}
	return out
}
