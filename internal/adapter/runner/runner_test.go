package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/modelcfg"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// shipped is the model configuration the repository ships.
func shipped(t *testing.T) *modelcfg.Config {
	t.Helper()
	data, err := os.ReadFile(testutil.ShippedModels())
	if err != nil {
		t.Fatal(err)
	}
	c, err := modelcfg.Parse(data, testutil.ShippedModels())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestResolve(t *testing.T) {
	mc := shipped(t)
	cases := []struct {
		model, runner string
		want          Backend
		err           string
	}{
		{"opus", "", Backend{Claude, "opus"}, ""},
		{"5.5-OPUS", "auto", Backend{Claude, "opus"}, ""},
		{"terra", "", Backend{Codex, "gpt-6.1-terra"}, ""},
		{"gpt-6.1-sol", "", Backend{Codex, "gpt-6.1-sol"}, ""},
		{"opus", "codex", Backend{Codex, "opus"}, ""}, // explicit runner beats the alias
		{"claude-sonnet-9", "", Backend{Claude, "claude-sonnet-9"}, ""},
		{"5.5-mini", "", Backend{Claude, "5.5-mini"}, ""},
		{"o9-pro", "", Backend{Codex, "o9-pro"}, ""},
		{"o9-pro", "claude", Backend{Claude, "o9-pro"}, ""},
		{"gemini", "", Backend{Agy, "gemini-4-neon-high"}, ""},
		{"gemini-4-carbon-medium", "", Backend{Agy, "gemini-4-carbon-medium"}, ""},
		{"claude-opus-5-5-high", "agy", Backend{Agy, "claude-opus-5-5-high"}, ""},
		{"6.2-astra", "", Backend{Codex, "gpt-6.2-astra"}, ""},
		{"gpt-6.2-sol", "", Backend{Codex, "gpt-6.2-sol"}, ""}, // retired alias still resolves
		{"astra", "", Backend{Codex, "gpt-6.3-astra"}, ""},
		{"GPT-6.3-Astra", "", Backend{Codex, "gpt-6.3-astra"}, ""},
		{"opus", "gemini", Backend{}, "unsupported review runner 'gemini'"},
	}
	for _, c := range cases {
		got, err := Resolve(mc, c.model, c.runner)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("Resolve(%q,%q): err %v, want %q", c.model, c.runner, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("Resolve(%q,%q): %v %v, want %v", c.model, c.runner, got, err, c.want)
		}
	}
}

// TestPickShippedDefaults pins the shipped configuration to the behaviour
// before models moved out of the code: agy (Gemini 4 Neon, medium for
// S/M, high for L and sensitive paths, low for the Verifier) when it is
// installed, else Codex GPT-6.3 Astra at high for every call, else Claude
// Opus.
func TestPickShippedDefaults(t *testing.T) {
	mc := shipped(t)
	all := func(string) bool { return true }
	none := func(string) bool { return false }
	only := func(cli string) func(string) bool { return func(c string) bool { return c == cli } }
	noAgy := func(c string) bool { return c != Agy }
	astra := Backend{Codex, "gpt-6.3-astra"}
	cases := []struct {
		key, runner string
		has         func(string) bool
		want        Backend
	}{
		{modelcfg.KeyL1S, "", all, Backend{Agy, "gemini-4-neon-medium"}},
		{modelcfg.KeyL1M, "", all, Backend{Agy, "gemini-4-neon-medium"}},
		{modelcfg.KeyL1L, "", all, Backend{Agy, "gemini-4-neon-high"}},
		{modelcfg.KeySensitive, "", all, Backend{Agy, "gemini-4-neon-high"}},
		{modelcfg.KeyL2, "", all, Backend{Agy, "gemini-4-neon-high"}},
		{modelcfg.KeyVerifier, "", all, Backend{Agy, "gemini-4-neon-low"}},
		{modelcfg.KeyL1S, "", noAgy, astra},
		{modelcfg.KeyL1M, "", noAgy, astra},
		{modelcfg.KeyL1L, "", noAgy, astra},
		{modelcfg.KeySensitive, "", noAgy, astra},
		{modelcfg.KeyVerifier, "", noAgy, astra},
		{modelcfg.KeyL1L, "", only(Claude), Backend{Claude, "opus"}},
		{modelcfg.KeyVerifier, "", only(Claude), Backend{Claude, "opus"}},
		{modelcfg.KeyL1S, "agy", none, Backend{Agy, "gemini-4-neon-medium"}},
		{modelcfg.KeyL1L, "codex", all, astra},
		{modelcfg.KeyL1L, "claude", none, Backend{Claude, "opus"}},
		{modelcfg.KeyExecution, "", all, Backend{Codex, "gpt-6.3-astra-medium"}},
		{modelcfg.KeyExecution, "", only(Claude), Backend{Claude, ""}}, // cli_default: the CLI's own model
	}
	for _, c := range cases {
		got, err := Pick(mc, c.key, c.runner, c.has)
		if err != nil || got != c.want {
			t.Errorf("Pick(%s, %q): %v %v, want %v", c.key, c.runner, got, err, c.want)
		}
	}
	if _, err := Pick(mc, modelcfg.KeyL1L, "", none); err == nil || !strings.Contains(err.Error(), "none of the CLIs `agy`, `codex`, `claude`") {
		t.Errorf("no CLI: %v", err)
	}
	for _, key := range []string{modelcfg.KeyFallback, modelcfg.KeyDualSecond} {
		for _, c := range []struct {
			primary Backend
			has     func(string) bool
			want    Backend
		}{
			{Backend{Codex, "x"}, only(Claude), Backend{Claude, "opus"}},
			{Backend{Codex, "x"}, all, Backend{Agy, "gemini-4-neon-high"}},
			{Backend{Claude, "x"}, only(Codex), astra},
			{Backend{Claude, "opus"}, all, Backend{Agy, "gemini-4-neon-high"}},
			{Backend{Agy, "gemini-4-neon-high"}, all, astra},
			{Backend{Agy, "gemini-4-neon-high"}, only(Claude), Backend{Claude, "opus"}},
			{Backend{Agy, "claude-opus-5-5-high"}, all, Backend{Agy, "gemini-4-neon-high"}},
		} {
			if got, err := OtherFamily(mc, key, c.primary, c.has); err != nil || got != c.want {
				t.Errorf("OtherFamily(%s, %v) = %v %v, want %v", key, c.primary, got, err, c.want)
			}
		}
	}
}

// TestPickFollowsConfig pins that a changed configuration changes the
// model, Codex effort included, and that an unset key with no role to fall
// back to is an error naming the key, never a model of gtrain's own.
func TestPickFollowsConfig(t *testing.T) {
	mc, err := modelcfg.Parse([]byte("review:\n  l1:\n    S: {runner: codex, model: m-small, effort: low}\n    L: [{runner: claude, model: m-large}]\n"), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	all := func(string) bool { return true }
	if b, err := Pick(mc, modelcfg.KeyL1S, "", all); err != nil || b != (Backend{Codex, "m-small-low"}) {
		t.Fatalf("S = %v %v", b, err)
	}
	if b, err := Pick(mc, modelcfg.KeyL1L, "", all); err != nil || b != (Backend{Claude, "m-large"}) {
		t.Fatalf("L = %v %v", b, err)
	}
	if _, err := Pick(mc, modelcfg.KeyL1L, "codex", all); err == nil || !strings.Contains(err.Error(), "`review.l1.L` (test.yaml) has no codex entry") {
		t.Fatalf("forced runner: %v", err)
	}
	for _, key := range []string{modelcfg.KeyVerifier, modelcfg.KeyFallback + ".claude", modelcfg.KeyDualSecond + ".openai"} {
		_, err := Pick(mc, key, "", all)
		if !modelcfg.IsMissing(err) || !strings.Contains(err.Error(), "no model configured for `"+key+"`") {
			t.Errorf("%s: %v", key, err)
		}
	}
	// No families: the error names `families`, not a broken key.
	if _, err := OtherFamily(mc, modelcfg.KeyDualSecond, Backend{Codex, "m"}, all); !modelcfg.IsMissing(err) || !strings.Contains(err.Error(), "no model configured for `families`") {
		t.Errorf("dual second without families: %v", err)
	}
	withFam, err := modelcfg.Parse([]byte("families: [{name: openai, runner: codex}, {name: claude, runner: claude}]\nreview:\n  dual_second:\n    openai: {runner: claude, model: m2}\n"), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := OtherFamily(withFam, modelcfg.KeyDualSecond, Backend{Codex, "m"}, all); err != nil || b != (Backend{Claude, "m2"}) {
		t.Errorf("dual second with families: %v %v", b, err)
	}
	if _, err := OtherFamily(withFam, modelcfg.KeyFallback, Backend{Codex, "m"}, all); err == nil || !strings.Contains(err.Error(), "no model configured for `review.fallback.openai`: not set in test.yaml") {
		t.Errorf("fallback missing: %v", err)
	}
}

func TestRefuseLight(t *testing.T) {
	mc := shipped(t)
	if err := RefuseLight(mc, "claude-HAIKU-5"); err == nil || !strings.Contains(err.Error(), "scouting-tier") {
		t.Fatalf("haiku accepted: %v", err)
	}
	for _, m := range []string{"opus", "gpt-6.1-terra"} {
		if err := RefuseLight(mc, m); err != nil {
			t.Fatalf("%s refused: %v", m, err)
		}
	}
	if err := RefuseLight(&modelcfg.Config{}, "claude-haiku-5"); err != nil {
		t.Fatalf("an empty scouting list refuses: %v", err)
	}
}

func TestFamilies(t *testing.T) {
	mc := shipped(t)
	for in, want := range map[string]string{
		"opus": "claude", "claude:opus": "claude", "agy:claude-opus-5-5-high": "claude",
		"gpt-6.2-sol-xhigh": "openai", "codex:gpt-6.2-sol": "openai", "terra": "openai",
		"agy:gemini-4-neon-high": "gemini", "gemini-4-neon-medium": "gemini", "agy:gemini": "gemini",
		"codex:o9-pro": "openai",
	} {
		if got, ok := FamilyOf(mc, in); !ok || got != want {
			t.Errorf("FamilyOf(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
}

// fakeCLIs puts fake claude and codex executables on a PATH of their own.
// Each records its argv and stdin under dir and answers with a report.
func fakeCLIs(t *testing.T, r *testutil.Repo, extra string) (env []string, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin := filepath.Join(dir, "bin")
	claude := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_DIR/claude.args\"\ncat > \"$FAKE_DIR/claude.stdin\"\n" + extra +
		"echo 'claude says hi' >&2\nprintf 'Looks fine.\\nVERDICT: PASS\\n'\n"
	codex := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_DIR/codex.args\"\ncat > \"$FAKE_DIR/codex.stdin\"\n" + extra +
		"out=''\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -o ]; then out=$2; fi; shift; done\n" +
		"echo 'codex progress'\nprintf 'Blocking.\\nVERDICT: BLOCK\\n' > \"$out\"\n"
	for name, body := range map[string]string{"claude": claude, "codex": codex} {
		r.WriteFile(bin, name, body)
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return r.Env("PATH="+bin+":/usr/bin:/bin", "FAKE_DIR="+dir), dir
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCLIInvocations(t *testing.T) {
	r := testutil.NewRepo(t)
	env, dir := fakeCLIs(t, r, "")
	run := New(env)
	ctx := context.Background()

	report, log := filepath.Join(dir, "r1.md"), filepath.Join(dir, "r1.log")
	res, err := run.Run(ctx, Request{Backend: Backend{Claude, "opus"}, ReadOnly: true, Dir: r.Root, Prompt: "review this", ReportPath: report, LogPath: log, Timeout: time.Minute})
	if err != nil || res.Code != 0 || res.Mutated || res.TimedOut || res.Label != "claude:opus" {
		t.Fatalf("claude: %+v %v", res, err)
	}
	if res.Report != "Looks fine.\nVERDICT: PASS" || read(t, report) != res.Report+"\n" {
		t.Errorf("claude report %q / %q", res.Report, read(t, report))
	}
	if args := read(t, filepath.Join(dir, "claude.args")); args != "-p\n--model\nopus\n--allowedTools\n"+claudeReadTools+"\n" {
		t.Errorf("claude args %q", args)
	}
	if read(t, filepath.Join(dir, "claude.stdin")) != "review this" || !strings.Contains(read(t, log), "claude says hi") {
		t.Error("claude stdin/log")
	}

	report = filepath.Join(dir, "r2.md")
	res, err = run.Run(ctx, Request{Backend: Backend{Codex, "gpt-6.1-terra"}, ReadOnly: true, Dir: r.Root, Prompt: "p", ReportPath: report, LogPath: log})
	if err != nil || res.Report != "Blocking.\nVERDICT: BLOCK\n" || !strings.Contains(read(t, log), "codex progress") {
		t.Fatalf("codex: %+v %v", res, err)
	}
	want := strings.Join([]string{
		"exec", "-C", r.Root, "-m", "gpt-6.1-terra", "-c", `model_reasoning_effort="high"`,
		"-c", "mcp_servers.node_repl.enabled=false",
		"--disable", "apps", "--disable", "browser_use", "--disable", "computer_use", "--disable", "chronicle",
		"-s", "read-only", "--ephemeral", "-o", report, "-",
	}, "\n") + "\n"
	if args := read(t, filepath.Join(dir, "codex.args")); args != want {
		t.Errorf("codex args %q", args)
	}

	// A trailing effort is the reasoning level, not part of the model.
	report = filepath.Join(dir, "r3.md")
	if _, err = run.Run(ctx, Request{Backend: Backend{Codex, "gpt-6.2-sol-xhigh"}, ReadOnly: true, Dir: r.Root, Prompt: "p", ReportPath: report, LogPath: log}); err != nil {
		t.Fatal(err)
	}
	want = strings.Join([]string{
		"exec", "-C", r.Root, "-m", "gpt-6.2-sol", "-c", `model_reasoning_effort="xhigh"`,
		"-c", "mcp_servers.node_repl.enabled=false",
		"--disable", "apps", "--disable", "browser_use", "--disable", "computer_use", "--disable", "chronicle",
		"-s", "read-only", "--ephemeral", "-o", report, "-",
	}, "\n") + "\n"
	if args := read(t, filepath.Join(dir, "codex.args")); args != want {
		t.Errorf("codex xhigh args %q", args)
	}

	// Workers are writable sessions.
	_, err = run.Run(ctx, Request{Backend: Backend{Claude, "opus"}, Dir: r.Root, ReportPath: filepath.Join(dir, "w.md"), LogPath: log})
	if args := read(t, filepath.Join(dir, "claude.args")); err != nil || !strings.Contains(args, "--permission-mode\nbypassPermissions") {
		t.Errorf("worker claude args %q %v", args, err)
	}
	_, err = run.Run(ctx, Request{Backend: Backend{Codex, "gpt-6.1-sol"}, Dir: r.Root, ReportPath: filepath.Join(dir, "w2.md"), LogPath: log})
	if args := read(t, filepath.Join(dir, "codex.args")); err != nil || !strings.Contains(args, "-s\nworkspace-write") || strings.Contains(args, "read-only") {
		t.Errorf("worker codex args %q %v", args, err)
	}
}

func TestCustomCommandGuardAndTimeout(t *testing.T) {
	r := testutil.NewRepo(t)
	env, dir := fakeCLIs(t, r, "")
	run := New(env)
	ctx := context.Background()
	report, log := filepath.Join(dir, "c.md"), filepath.Join(dir, "c.log")

	res, err := run.Run(ctx, Request{Cmd: "cat >/dev/null; echo noise >&2; echo 'VERDICT: PASS'", ReadOnly: true, Dir: r.Root, Prompt: "x", ReportPath: report, LogPath: log})
	if err != nil || res.Label != "cmd:cat" || res.Report != "VERDICT: PASS" || read(t, report) != "VERDICT: PASS\n" || !strings.Contains(read(t, log), "noise") {
		t.Fatalf("cmd: %+v %v", res, err)
	}

	res, err = run.Run(ctx, Request{Cmd: "echo x > touched.txt; echo 'VERDICT: PASS'", ReadOnly: true, Dir: r.Root, ReportPath: report, LogPath: log})
	if err != nil || !res.Mutated {
		t.Fatalf("guard missed a write: %+v %v", res, err)
	}
	os.Remove(filepath.Join(r.Root, "touched.txt"))

	start := time.Now()
	res, err = run.Run(ctx, Request{Cmd: "sleep 20", ReadOnly: true, Dir: r.Root, ReportPath: report, LogPath: log, Timeout: 200 * time.Millisecond})
	if err != nil || !res.TimedOut || time.Since(start) > 10*time.Second {
		t.Fatalf("timeout: %+v %v", res, err)
	}

	res, err = New(r.Env("PATH=/usr/bin:/bin")).Run(ctx, Request{Backend: Backend{Claude, "opus"}, ReadOnly: true, Dir: r.Root})
	if err == nil || err.Error() != "`claude` CLI not found on PATH" {
		t.Fatalf("missing CLI: %v", err)
	}
	_, err = New(r.Env("PATH=/usr/bin:/bin")).Run(ctx, Request{Backend: Backend{Codex, "x"}, Dir: r.Root})
	if err == nil || err.Error() != "`codex` CLI is not on PATH; cannot run worker" {
		t.Fatalf("missing worker CLI: %v", err)
	}
}

func TestSplitEffort(t *testing.T) {
	for in, want := range map[string][2]string{
		"gpt-6.2-sol-xhigh":  {"gpt-6.2-sol", "xhigh"},
		"gpt-6.2-astra-max":  {"gpt-6.2-astra", "max"},
		"gpt-6.3-astra-high": {"gpt-6.3-astra", "high"},
		"gpt-6.3-astra":      {"gpt-6.3-astra", "high"},
		"gpt-6.1-terra":      {"gpt-6.1-terra", "high"},
		"o9-pro":             {"o9-pro", "high"},
		"-high":              {"-high", "high"},
	} {
		if m, e := SplitEffort(in); m != want[0] || e != want[1] {
			t.Errorf("SplitEffort(%q) = %q, %q; want %q", in, m, e, want)
		}
	}
}

func TestReadOnlyCommand(t *testing.T) {
	for cmd, want := range map[string]bool{
		"git log --oneline -3":                        true,
		"git -C /x --no-pager diff a..b -- f.go":      true,
		"git show HEAD:README.md | head -50":          true,
		"git log -p a..b 2>/dev/null | grep -n foo":   true,
		"rg -n 'func Run' internal":                   true,
		"sed -n '10,40p' internal/x.go":               true,
		"find . -name '*.go' -newer x":                true,
		"cat a.go | wc -l":                            true,
		"git diff --output=/tmp/x a b":                false,
		"git -c alias.x=!rm x":                        false,
		"git commit -am x":                            false,
		"git checkout -- .":                           false,
		"git stash":                                   false,
		"echo hi > f":                                 false,
		"git log; rm -rf x":                           false,
		"git log && touch x":                          false,
		"git log --oneline -3 && ls -la":              true,
		"cd /x && git diff a b; git status || true":   true,
		"git log & rm x":                              false,
		"git log &":                                   false,
		"cd /x && rm y":                               false,
		"cat $(echo f)":                               false,
		"sed -i 's/a/b/' f":                           false,
		"sed -n '1p;w out' f":                         false,
		"find . -delete":                              false,
		"find . -exec rm {} +":                        false,
		"go test ./...":                               false,
		"GIT_EXTERNAL_DIFF=x git diff":                false,
		"python3 -c 'open(\"f\",\"w\")'":              false,
		"":                                            false,
		"git":                                         false,
		"git grep -O vim foo":                         false,
		"rm x":                                        false,
		"awk '{print > \"f\"}' x":                     false,
		"xargs rm < list":                             false,
		"ls | xargs rm":                               false,
		"git log --format='%H' | head":                true,
		"git rev-parse HEAD 2>&1":                     true,
		"cat a\nrm b":                                 false,
		"/usr/bin/git log":                            true,
		"git --git-dir=/x/.git log":                   true,
		"git --work-tree=/x status":                   true,
		"head -n 20 README.md | tail -5 | cut -c1-80": true,
	} {
		if got := readOnlyCommand(cmd); got != want {
			t.Errorf("readOnlyCommand(%q) = %v, want %v", cmd, got, want)
		}
	}
	if !agyAllows(false, acpToolCall{Kind: "edit"}) || agyAllows(true, acpToolCall{Kind: "edit"}) || agyAllows(true, acpToolCall{Kind: "delete"}) ||
		!agyAllows(true, acpToolCall{Kind: "read"}) || !agyAllows(true, acpToolCall{Kind: "search"}) || agyAllows(true, acpToolCall{Kind: "other"}) ||
		!agyAllows(true, acpToolCall{Kind: "execute", RawInput: []byte(`{"CommandLine":"git log -3"}`)}) ||
		agyAllows(true, acpToolCall{Kind: "execute", Title: "git log", RawInput: []byte(`{"CommandLine":"rm -rf x"}`)}) {
		t.Fatal("agyAllows")
	}
}
