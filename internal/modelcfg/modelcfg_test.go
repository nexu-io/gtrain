package modelcfg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadPrecedence(t *testing.T) {
	home, xdg := t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, ".config", FileName), "execution: {runner: codex, model: from-home}\n")
	env := []string{"HOME=" + home}
	pick := func(env []string) string {
		t.Helper()
		c, err := Load(env)
		if err != nil {
			t.Fatal(err)
		}
		ch, err := c.Candidates(KeyExecution)
		if err != nil {
			t.Fatal(err)
		}
		return ch[0].Model
	}
	if got := pick(env); got != "from-home" {
		t.Fatalf("home: %s", got)
	}
	write(t, filepath.Join(xdg, FileName), "execution: {runner: codex, model: from-xdg}\n")
	env = append(env, "XDG_CONFIG_HOME="+xdg)
	if got := pick(env); got != "from-xdg" {
		t.Fatalf("xdg: %s", got)
	}
	explicit := filepath.Join(t.TempDir(), "m.yaml")
	write(t, explicit, "execution: [{runner: claude, model: from-env}]\n")
	if got := pick(append(env, EnvPath+"="+explicit)); got != "from-env" {
		t.Fatalf("env: %s", got)
	}
	if _, err := Load(append(env, EnvPath+"="+explicit+".missing")); err == nil || !strings.Contains(err.Error(), EnvPath) {
		t.Fatalf("missing explicit file: %v", err)
	}
}

func TestMissingNamesKey(t *testing.T) {
	home := t.TempDir()
	c, err := Load([]string{"HOME=" + home})
	if err != nil || c.Path != "" {
		t.Fatalf("no file: %v %q", err, c.Path)
	}
	for _, key := range []string{KeyExecution, KeyL1S, KeyL1M, KeyL1L, KeySensitive, KeyL2, KeyVerifier, KeyFallback + ".gemini", KeyDualSecond + ".openai"} {
		_, err := c.Candidates(key)
		if !IsMissing(err) || !strings.Contains(err.Error(), "no model configured for `"+key+"`") || !strings.Contains(err.Error(), filepath.Join(home, ".config", FileName)) {
			t.Errorf("%s: %v", key, err)
		}
	}
}

func TestMissingSaysWhetherAFileExists(t *testing.T) {
	home := t.TempDir()
	env := []string{"HOME=" + home}
	c, _ := Load(env)
	if _, err := c.Candidates(KeyVerifier); err == nil || !strings.Contains(err.Error(), "no model configuration file found") {
		t.Fatalf("no file: %v", err)
	}
	p := filepath.Join(home, ".config", FileName)
	write(t, p, "scouting: [x]\n")
	c, _ = Load(append(env, "XDG_CONFIG_HOME="+filepath.Join(home, ".config")))
	if len(c.Searched) != 1 {
		t.Fatalf("searched %v", c.Searched)
	}
	if _, err := c.Candidates(KeyVerifier); err == nil || !strings.Contains(err.Error(), "not set in "+p) {
		t.Fatalf("file: %v", err)
	}
}

func TestRoleFallbackAndRoleEntries(t *testing.T) {
	home := t.TempDir()
	roles := filepath.Join(home, ".config", "gtrain", "roles")
	write(t, filepath.Join(roles, "coder.toml"), "description = \"x = y\"\nbackend = \"openai\"\nmodel = \"coder-model\"\neffort = \"high\"\nprompt = \"\"\"\nmodel = \"inside the prompt\"\n\"\"\"\n")
	write(t, filepath.Join(roles, "analyst.toml"), "backend = 'agy'\nmodel = 'analyst-model'\n")
	write(t, filepath.Join(roles, "odd.toml"), "backend = \"mystery\"\nmodel = \"m\"\n")
	write(t, filepath.Join(home, ".config", FileName), "review:\n  verifier: {role: coder}\n  l2: [{role: odd}]\n")
	c, err := Load([]string{"HOME=" + home})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := c.Candidates(KeyExecution)
	if err != nil || len(ch) != 1 || ch[0].Runner != "codex" || ch[0].Model != "coder-model" || ch[0].Effort != "high" || !strings.Contains(ch[0].From, "coder.toml") {
		t.Fatalf("execution fallback: %+v %v", ch, err)
	}
	if ch, err := c.Candidates(KeyL1M); err != nil || ch[0].Runner != "agy" || ch[0].Model != "analyst-model" {
		t.Fatalf("review fallback: %+v %v", ch, err)
	}
	if ch, err := c.Candidates(KeyVerifier); err != nil || ch[0].Model != "coder-model" || ch[0].Key != KeyVerifier {
		t.Fatalf("role entry: %+v %v", ch, err)
	}
	if _, err := c.Candidates(KeyL2); err == nil || !strings.Contains(err.Error(), "known backend") {
		t.Fatalf("bad role backend: %v", err)
	}
	if _, err := c.Candidates(KeyFallback + ".claude"); !IsMissing(err) {
		t.Fatalf("no fallback for review.fallback: %v", err)
	}
}

func TestParseRejects(t *testing.T) {
	for in, want := range map[string]string{
		"execution: {model: m}\n":                                    "execution[0]: needs runner and model",
		"review: {l1: {S: [{runner: codex}]}}\n":                     "review.l1.S[0]: needs runner and model",
		"execution: {role: coder, model: m}\n":                       "role excludes runner",
		"families: [{name: x}]\n":                                    "families[0]: needs name and runner",
		"review: {l1: {XL: {runner: codex, model: m}}}\n":            "field XL not found",
		"aliases: {x: {runner: codex}}\n":                            "aliases.x[0]",
		"review: {verifier: {runner: claude, cli_default: true}}\n":  "cli_default is for execution entries",
		"execution: {runner: claude, cli_default: true, model: m}\n": "cli_default is for execution entries",
	} {
		if _, err := Parse([]byte(in), "m.yaml"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", in, err, want)
		}
	}
}

func TestScouting(t *testing.T) {
	c, err := Parse([]byte("scouting: [Light]\n"), "m.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !c.IsScouting("codex:very-LIGHT-1") || c.IsScouting("heavy") || (*Config)(nil).IsScouting("light") {
		t.Fatal("scouting")
	}
}
