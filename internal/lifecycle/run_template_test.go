package lifecycle_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
)

// TestBuiltinWorkerTemplates runs the built-in launch commands through the
// real shell against stand-in CLIs that print their argv and stdin: the
// model flag is dropped when no model is set, values with spaces stay one
// argument, and the report lands in $TRAIN_REPORT.
func TestBuiltinWorkerTemplates(t *testing.T) {
	bin := t.TempDir()
	// claude: argv and stdin on stdout (the template redirects it to the report).
	claude := "#!/bin/sh\nfor a in \"$@\"; do printf '[%s]' \"$a\"; done; echo; cat\n"
	// codex: argv and stdin into the file after -o.
	codex := "#!/bin/sh\nout=\nargs=\nprev=\nfor a in \"$@\"; do args=\"$args[$a]\"; [ \"$prev\" = -o ] && out=$a; prev=$a; done\n" +
		"{ echo \"$args\"; cat; } > \"$out\"\n"
	for n, body := range map[string]string{"claude": claude, "codex": codex} {
		if err := os.WriteFile(filepath.Join(bin, n), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wt := t.TempDir()
	// zsh -lc reads the login profile, which may put the real CLIs first:
	// run it with an empty home, and refuse to go on unless the stand-ins win.
	home := t.TempDir()
	base := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "HOME="+home, "ZDOTDIR="+home)
	for _, n := range []string{"claude", "codex"} {
		var out strings.Builder
		if _, err := proc.Run(context.Background(), proc.Cmd{Shell: "command -v " + n, Env: base, Stdout: &out}); err != nil ||
			strings.TrimSpace(out.String()) != filepath.Join(bin, n) {
			t.Skipf("the login shell resolves %s to %q, not the stand-in", n, strings.TrimSpace(out.String()))
		}
	}
	cases := []struct{ runner, model, effort, want string }{
		{"codex+dirs", "", "high", "[exec][-c][model_reasoning_effort=\"high\"][-s][workspace-write][--add-dir][/git dir/worktrees/u1][--add-dir][/git dir/objects][-C][" + wt + "][-o][REPORT][-]\nTASK\n"},
		{"claude", "opus", "high", "[-p][--model][opus][--permission-mode][bypassPermissions]\nTASK\n"},
		{"claude", "", "high", "[-p][--permission-mode][bypassPermissions]\nTASK\n"},
		{"codex", "gpt-6.2-sol", "xhigh", "[exec][-m][gpt-6.2-sol][-c][model_reasoning_effort=\"xhigh\"][-s][workspace-write][-C][" + wt + "][-o][REPORT][-]\nTASK\n"},
		{"codex", "", "high", "[exec][-c][model_reasoning_effort=\"high\"][-s][workspace-write][-C][" + wt + "][-o][REPORT][-]\nTASK\n"},
		{"claude", "my model", "high", "[-p][--model][my model][--permission-mode][bypassPermissions]\nTASK\n"},
	}
	for _, tc := range cases {
		report := filepath.Join(t.TempDir(), "worker report.md")
		extra := "TRAIN_CODEX_ADD_DIRS="
		if tc.runner == "codex+dirs" { // one word a line, a path with a space stays one word
			tc.runner, extra = "codex", extra+"--add-dir\n/git dir/worktrees/u1\n--add-dir\n/git dir/objects"
		}
		env := append(append([]string(nil), base...), extra,
			"TRAIN_UNIT=u1", "TRAIN_WORKTREE="+wt, "TRAIN_REPORT="+report, "TRAIN_MODEL="+tc.model+suffix(tc.effort), "TRAIN_MODEL_BASE="+tc.model, "TRAIN_EFFORT="+tc.effort)
		res, err := runner.New(env).Run(context.Background(), runner.Request{
			Cmd: policy.BuiltinWorkerRunners[tc.runner].Cmd, CmdWritesReport: true, Dir: wt, Prompt: "TASK",
			ReportPath: report, LogPath: filepath.Join(t.TempDir(), "run.log"), Timeout: 30 * time.Second, Env: env,
		})
		if err != nil || res.Code != 0 {
			t.Fatalf("%s %q: %v code %d", tc.runner, tc.model, err, res.Code)
		}
		want := tc.want
		if tc.runner == "codex" {
			want = strings.Replace(want, "REPORT", report, 1)
		}
		if strings.TrimSpace(res.Report) != strings.TrimSpace(want) {
			t.Fatalf("%s %q report:\n%q\nwant\n%q", tc.runner, tc.model, res.Report, want)
		}
	}
}

// suffix is the reasoning level a test model name carries.
func suffix(effort string) string {
	if effort == "high" {
		return ""
	}
	return "-" + effort
}
