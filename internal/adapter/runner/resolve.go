package runner

import (
	"errors"
	"fmt"
	"strings"

	"github.com/nexu-io/gtrain/internal/modelcfg"
)

// DefaultEffort is the Codex reasoning level of a model name without an
// effort suffix.
const DefaultEffort = "high"

// checkRunner validates a --runner value ("" is auto).
func checkRunner(runner string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(runner))
	if r == "" {
		r = Auto
	}
	switch r {
	case Auto, Claude, Codex, Agy:
		return r, nil
	}
	return "", fmt.Errorf("unsupported review runner '%s' (expected auto, codex, claude, or agy)", runner)
}

// FromChoice is the backend of a configured choice. A Codex effort becomes
// the model's suffix, except the default effort (an unsuffixed name runs
// at it), so labels stay "<runner>:<model>[-<effort>]".
func FromChoice(ch modelcfg.Choice) Backend {
	b := Backend{Runner: strings.ToLower(strings.TrimSpace(ch.Runner)), Model: strings.TrimSpace(ch.Model)}
	e := strings.ToLower(strings.TrimSpace(ch.Effort))
	if b.Runner == Codex && e != "" {
		base, _ := SplitEffort(b.Model)
		b.Model = base
		if e != DefaultEffort {
			b.Model = base + "-" + e
		}
	}
	return b
}

// Resolve picks the backend of a named model (--model, TRAIN_*_MODEL or the
// policy): an alias of the configuration, else the runner of the family
// whose prefix starts the name, else codex. An explicit runner other than
// auto keeps the model and replaces the runner.
func Resolve(cfg *modelcfg.Config, model, runner string) (Backend, error) {
	raw := strings.TrimSpace(model)
	r, err := checkRunner(runner)
	if err != nil {
		return Backend{}, err
	}
	if raw == "" {
		return Backend{}, errors.New("no model named")
	}
	if ch, ok := cfg.Alias(raw); ok {
		b := FromChoice(ch)
		if r != Auto {
			b.Runner = r
		}
		return b, nil
	}
	if r != Auto {
		return Backend{r, raw}, nil
	}
	if f, ok := prefixFamily(cfg, raw); ok {
		return Backend{strings.ToLower(strings.TrimSpace(f.Runner)), raw}, nil
	}
	return Backend{Codex, raw}, nil
}

// Pick is the configured backend of key (modelcfg.Key*): the first
// candidate on the forced runner when runner names one, else the first
// whose CLI is on PATH.
func Pick(cfg *modelcfg.Config, key, runner string, has func(cli string) bool) (Backend, error) {
	r, err := checkRunner(runner)
	if err != nil {
		return Backend{}, err
	}
	cands, err := cfg.Candidates(key)
	if err != nil {
		return Backend{}, err
	}
	var clis []string
	for _, ch := range cands {
		b := FromChoice(ch)
		if r != Auto {
			if b.Runner == r {
				return b, nil
			}
			continue
		}
		if has(b.Runner) {
			return b, nil
		}
		clis = append(clis, "`"+b.Runner+"`")
	}
	if r != Auto {
		return Backend{}, fmt.Errorf("`%s` (%s) has no %s entry; add one, or pass --model", key, cands[0].From, r)
	}
	return Backend{}, fmt.Errorf("none of the CLIs %s that `%s` names (%s) found on PATH (pass `--cmd` or use `--record` after reviewing via subagent)",
		strings.Join(clis, ", "), key, cands[0].From)
}

// prefixFamily is the family whose prefix starts the model name.
func prefixFamily(cfg *modelcfg.Config, model string) (modelcfg.Family, bool) {
	low := strings.ToLower(strings.TrimSpace(model))
	for _, f := range cfg.Families {
		for _, p := range f.Prefixes {
			if p = strings.ToLower(strings.TrimSpace(p)); p != "" && strings.HasPrefix(low, p) {
				return f, true
			}
		}
	}
	return modelcfg.Family{}, false
}

// Family is the model family of a backend: the vendor of the model, not
// the CLI (a model of one family served by another family's CLI belongs to
// its own). The configured prefixes decide, else the family whose runner
// serves it; "" when neither does.
func Family(cfg *modelcfg.Config, b Backend) string {
	if f, ok := prefixFamily(cfg, b.Model); ok {
		return f.Name
	}
	for _, f := range cfg.Families {
		if strings.EqualFold(f.Runner, b.Runner) {
			return f.Name
		}
	}
	return ""
}

// FamilyOf is the model family of a recorded reviewer: a model name or an
// alias, or a label "<runner>:<model>". ok is false for a name nothing
// resolves.
func FamilyOf(cfg *modelcfg.Config, reviewer string) (string, bool) {
	s := strings.TrimSpace(reviewer)
	if i := strings.IndexByte(s, ':'); i > 0 {
		switch r := strings.ToLower(s[:i]); r {
		case Claude, Codex, Agy:
			if ch, ok := cfg.Alias(s[i+1:]); ok {
				s := Family(cfg, FromChoice(ch))
				return s, s != ""
			}
			f := Family(cfg, Backend{r, s[i+1:]})
			return f, f != ""
		}
	}
	b, err := Resolve(cfg, s, "")
	if err != nil {
		return "", false
	}
	f := Family(cfg, b)
	return f, f != ""
}

// IsLight reports whether model (or a reviewer label) is scouting-tier
// (the configuration's `scouting`).
func IsLight(cfg *modelcfg.Config, model string) bool { return cfg.IsScouting(model) }

// RefuseLight rejects scouting-tier models for sign-off (reviews and
// coupling; `run` allows them).
func RefuseLight(cfg *modelcfg.Config, model string) error {
	if IsLight(cfg, model) {
		return fmt.Errorf("review model '%s' is a scouting-tier model and cannot sign off a review (`scouting` in %s); use a reviewer that may sign off", model, cfg.Path)
	}
	return nil
}

// OtherFamily is the reviewer from another model family than primary's:
// the first candidate of key.<primary's family> (modelcfg.KeyFallback or
// KeyDualSecond) of another family whose CLI is on PATH.
func OtherFamily(cfg *modelcfg.Config, key string, primary Backend, has func(cli string) bool) (Backend, error) {
	fam := Family(cfg, primary)
	if fam == "" {
		return Backend{}, cfg.Missing(modelcfg.KeyFamilies, "no family matches "+primary.Label())
	}
	k := key + "." + fam
	cands, err := cfg.Candidates(k)
	if err != nil {
		return Backend{}, err
	}
	var clis []string
	for _, ch := range cands {
		b := FromChoice(ch)
		if f := Family(cfg, b); f == "" || f == fam {
			continue
		}
		if has(b.Runner) {
			return b, nil
		}
		clis = append(clis, "`"+b.Runner+"`")
	}
	if len(clis) == 0 {
		return Backend{}, fmt.Errorf("`%s` (%s) names no model of another family than %s", k, cands[0].From, fam)
	}
	return Backend{}, fmt.Errorf("none of the CLIs %s that `%s` names found on PATH", strings.Join(clis, ", "), k)
}

// New returns the CLI-backed runner.
func New(env []string) Runner { return &cliRunner{env: env} }
