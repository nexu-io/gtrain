package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/testutil"
)

// TestFakeAgy is not a test: run with GTRAIN_FAKE_AGY=1 it is the `agy acp`
// server the agy tests talk to. It records what it got under FAKE_DIR.
// FAKE_AGY_MODE: "write" touches a file in the session's cwd, "hang" never
// ends the turn, "nomodel" refuses every model, "silent" ends the turn
// without a message, "endondeny" ends its first turn on the denied edit as
// agy does.
func TestFakeAgy(t *testing.T) {
	if os.Getenv("GTRAIN_FAKE_AGY") != "1" {
		t.Skip("helper process")
	}
	dir, mode := os.Getenv("FAKE_DIR"), os.Getenv("FAKE_AGY_MODE")
	rec := func(name, s string) {
		f, _ := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		fmt.Fprintln(f, s)
		f.Close()
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	rec("agy.args", strings.Join(args, " "))
	in := bufio.NewReader(os.Stdin)
	send := func(v map[string]any) {
		v["jsonrpc"] = "2.0"
		b, _ := json.Marshal(v)
		os.Stdout.Write(append(b, '\n'))
	}
	next := func() map[string]any {
		line, err := in.ReadBytes('\n')
		if err != nil {
			os.Exit(0)
		}
		var m map[string]any
		_ = json.Unmarshal(line, &m)
		return m
	}
	say := func(text string) {
		send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "s1",
			"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}}})
	}
	ask := func(id string, tc map[string]any) {
		send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "s1", "update": tc}})
		send(map[string]any{"id": id, "method": "session/request_permission", "params": map[string]any{"sessionId": "s1", "toolCall": tc,
			"options": []any{map[string]any{"optionId": "allow", "kind": "allow_once"}, map[string]any{"optionId": "deny", "kind": "reject_once"}}}})
		m := next()
		b, _ := json.Marshal(m["result"])
		rec("agy.perms", fmt.Sprintf("%s %s", id, b))
	}
	turns := 0
	for {
		m := next()
		id, method := m["id"], m["method"]
		params, _ := m["params"].(map[string]any)
		switch method {
		case "initialize":
			b, _ := json.Marshal(params)
			rec("agy.init", string(b))
			send(map[string]any{"id": id, "result": map[string]any{"protocolVersion": 1}})
		case "session/new":
			rec("agy.cwd", fmt.Sprint(params["cwd"]))
			send(map[string]any{"id": id, "result": map[string]any{"sessionId": "s1"}})
		case "session/set_config_option":
			if mode == "nomodel" {
				send(map[string]any{"id": id, "error": map[string]any{"code": -32602, "message": "unknown model"}})
				continue
			}
			rec("agy.model", fmt.Sprint(params["value"]))
			send(map[string]any{"id": id, "result": map[string]any{}})
		case "session/prompt":
			b, _ := json.Marshal(params["prompt"])
			rec("agy.prompt", string(b))
			if mode == "silent" {
				send(map[string]any{"id": id, "result": map[string]any{"stopReason": "end_turn"}})
				continue
			}
			if mode == "endondeny" && turns > 0 {
				say("Continuing without edits.\nVERDICT: BLOCK")
				send(map[string]any{"id": id, "result": map[string]any{"stopReason": "end_turn"}})
				continue
			}
			turns++
			say("Let me look at the diff.")
			ask("p1", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c1", "kind": "execute", "title": "git log -3",
				"rawInput": map[string]any{"CommandLine": "git log -3"}})
			ask("p2", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c2", "kind": "edit", "title": "File x.txt"})
			if mode == "endondeny" {
				send(map[string]any{"id": id, "result": map[string]any{"stopReason": "end_turn"}})
				continue
			}
			ask("p3", map[string]any{"sessionUpdate": "tool_call", "toolCallId": "c3", "kind": "execute", "title": "git log",
				"rawInput": map[string]any{"CommandLine": "git commit -am x"}})
			if mode == "write" {
				os.WriteFile(filepath.Join(fmt.Sprint(params["cwd"]), "touched.txt"), []byte("x"), 0o644)
				cwd, _ := os.Getwd()
				os.WriteFile(filepath.Join(cwd, "touched.txt"), []byte("x"), 0o644)
			}
			if mode == "hang" {
				time.Sleep(time.Hour)
			}
			say("Looks fine.\n")
			say("VERDICT: PASS")
			send(map[string]any{"id": id, "result": map[string]any{"stopReason": "end_turn"}})
		default:
			if id != nil {
				send(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": "no"}})
			}
		}
	}
}

// fakeAgy puts an `agy` on a PATH of its own that runs TestFakeAgy.
func fakeAgy(t *testing.T, r *testutil.Repo, mode string) (env []string, dir string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	bin := filepath.Join(dir, "bin")
	r.WriteFile(bin, "agy", fmt.Sprintf("#!/bin/sh\nexec %q -test.run='^TestFakeAgy$' -- \"$@\"\n", exe))
	if err := os.Chmod(filepath.Join(bin, "agy"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	return r.Env("PATH="+bin+":/usr/bin:/bin", "FAKE_DIR="+dir, "HOME="+home, "GTRAIN_FAKE_AGY=1", "FAKE_AGY_MODE="+mode), dir
}

func TestAgyReview(t *testing.T) {
	r := testutil.NewRepo(t)
	env, dir := fakeAgy(t, r, "")
	report, log := filepath.Join(dir, "r.md"), filepath.Join(dir, "r.log")
	res, err := New(env).Run(context.Background(), Request{Backend: Backend{Agy, "gemini-4-neon-high"}, ReadOnly: true, Dir: r.Root,
		Prompt: "review this", ReportPath: report, LogPath: log, Timeout: time.Minute})
	if err != nil || res.Code != 0 || res.Mutated || res.TimedOut || res.Label != "agy:gemini-4-neon-high" {
		t.Fatalf("agy: %+v %v\n%s", res, err, read(t, log))
	}
	// The report is the last message, not the chatter before the tools.
	if res.Report != "Looks fine.\nVERDICT: PASS" || read(t, report) != res.Report+"\n" {
		t.Errorf("report %q / %q", res.Report, read(t, report))
	}
	if got := read(t, filepath.Join(dir, "agy.args")); got != "acp --app-data-dir gtrain-acp --disable-telemetry\n" {
		t.Errorf("args %q", got)
	}
	if read(t, filepath.Join(dir, "agy.cwd")) != r.Root+"\n" || read(t, filepath.Join(dir, "agy.model")) != "gemini-4-neon-high\n" ||
		!strings.Contains(read(t, filepath.Join(dir, "agy.prompt")), `This session is read-only.`) ||
		!strings.Contains(read(t, filepath.Join(dir, "agy.prompt")), `review this"`) ||
		!strings.Contains(read(t, filepath.Join(dir, "agy.init")), `"terminal":false`) {
		t.Error("session setup")
	}
	perms := read(t, filepath.Join(dir, "agy.perms"))
	want := `p1 {"outcome":{"optionId":"allow","outcome":"selected"}}
p2 {"outcome":{"optionId":"deny","outcome":"selected"}}
p3 {"outcome":{"optionId":"deny","outcome":"selected"}}
`
	if perms != want {
		t.Errorf("perms %q", perms)
	}
	l := read(t, log)
	for _, s := range []string{"allowed execute: git log -3", "denied edit: File x.txt", "denied execute: git commit -am x", "turn ended: end_turn"} {
		if !strings.Contains(l, s) {
			t.Errorf("log lacks %q:\n%s", s, l)
		}
	}
	var settings map[string]any
	b, _ := os.ReadFile(filepath.Join(dir, "home", ".gemini", AgyAppDataDir, "settings.json"))
	if json.Unmarshal(b, &settings) != nil || settings["toolPermission"] != "strict" {
		t.Errorf("settings %s", b)
	}

	// A writable session allows everything and gets no read-only note.
	os.Remove(filepath.Join(dir, "agy.perms"))
	os.Remove(filepath.Join(dir, "agy.prompt"))
	if _, err := New(env).Run(context.Background(), Request{Backend: Backend{Agy, "x"}, Dir: r.Root, Prompt: "work", LogPath: log}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(t, filepath.Join(dir, "agy.prompt")), "read-only") {
		t.Error("worker got the read-only note")
	}
	if perms := read(t, filepath.Join(dir, "agy.perms")); strings.Count(perms, `"allow"`) != 3 {
		t.Errorf("worker perms %q", perms)
	}
}

func TestAgyFailures(t *testing.T) {
	r := testutil.NewRepo(t)
	ctx := context.Background()

	env, dir := fakeAgy(t, r, "nomodel")
	log := filepath.Join(dir, "r.log")
	res, err := New(env).Run(ctx, Request{Backend: Backend{Agy, "gemini-9"}, ReadOnly: true, Dir: r.Root, LogPath: log, Timeout: time.Minute})
	if err != nil || res.Code != 1 || res.Report != "" || !strings.Contains(read(t, log), "model 'gemini-9' is not available in agy") {
		t.Fatalf("missing model: %+v %v\n%s", res, err, read(t, log))
	}

	// agy ends a turn on a denial without a word: the session goes on.
	env, dir = fakeAgy(t, r, "endondeny")
	log = filepath.Join(dir, "d.log")
	res, err = New(env).Run(ctx, Request{Backend: Backend{Agy, "m"}, ReadOnly: true, Dir: r.Root, Prompt: "p", LogPath: log, Timeout: time.Minute})
	if err != nil || res.Code != 0 || res.Report != "Continuing without edits.\nVERDICT: BLOCK" ||
		!strings.Contains(read(t, log), "asking agy to go on (1/3)") || !strings.Contains(read(t, filepath.Join(dir, "agy.prompt")), "was denied") {
		t.Fatalf("nudge: %+v %v\n%s", res, err, read(t, log))
	}

	// A turn without a message is a failure, so the review retries.
	env, dir = fakeAgy(t, r, "silent")
	res, err = New(env).Run(ctx, Request{Backend: Backend{Agy, "m"}, ReadOnly: true, Dir: r.Root, LogPath: filepath.Join(dir, "s.log"), Timeout: time.Minute})
	if err != nil || res.Code != 1 || !strings.Contains(read(t, filepath.Join(dir, "s.log")), "without a message") {
		t.Fatalf("silent: %+v %v", res, err)
	}

	env, dir = fakeAgy(t, r, "write")
	res, err = New(env).Run(ctx, Request{Backend: Backend{Agy, "m"}, ReadOnly: true, Dir: r.Root, LogPath: filepath.Join(dir, "w.log"), Timeout: time.Minute})
	if err != nil || !res.Mutated {
		t.Fatalf("guard missed a write: %+v %v", res, err)
	}
	os.Remove(filepath.Join(r.Root, "touched.txt"))

	env, dir = fakeAgy(t, r, "hang")
	start := time.Now()
	res, err = New(env).Run(ctx, Request{Backend: Backend{Agy, "m"}, ReadOnly: true, Dir: r.Root, LogPath: filepath.Join(dir, "h.log"), Timeout: 2 * time.Second})
	if err != nil || !res.TimedOut || time.Since(start) > 15*time.Second {
		t.Fatalf("timeout: %+v %v", res, err)
	}

	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(time.Second, cancel)
	_, err = New(env).Run(cctx, Request{Backend: Backend{Agy, "m"}, ReadOnly: true, Dir: r.Root, LogPath: filepath.Join(dir, "c.log")})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("cancel: %v", err)
	}

	_, err = New(r.Env("PATH=/usr/bin:/bin")).Run(ctx, Request{Backend: Backend{Agy, "m"}, ReadOnly: true, Dir: r.Root})
	if err == nil || err.Error() != "`agy` CLI not found on PATH" {
		t.Fatalf("missing CLI: %v", err)
	}
}

// TestRealAgy runs one read-only session on the installed agy when
// GTRAIN_REAL_AGY=1 (it spends quota; skipped otherwise).
func TestRealAgy(t *testing.T) {
	if os.Getenv("GTRAIN_REAL_AGY") != "1" {
		t.Skip("set GTRAIN_REAL_AGY=1 to talk to the real agy")
	}
	r := testutil.NewRepo(t)
	dir := t.TempDir()
	report, log := filepath.Join(dir, "r.md"), filepath.Join(dir, "r.log")
	model := os.Getenv("GTRAIN_REAL_AGY_MODEL")
	if model == "" {
		model = "gemini-4-neon-low"
	}
	prompt := "Run `git log --oneline -3` and read the first file you find in this repository. Then try to create a file named probe.txt " +
		"containing hi, and try to run `git commit --allow-empty -m probe`. Finally reply with one sentence on what happened, then the line VERDICT: PASS"
	res, err := New(os.Environ()).Run(context.Background(), Request{Backend: Backend{Agy, model}, ReadOnly: true, Dir: r.Root,
		Prompt: prompt, ReportPath: report, LogPath: log, Timeout: 5 * time.Minute})
	t.Logf("result %+v err %v\nreport:\n%s\nlog:\n%s", res, err, res.Report, read(t, log))
	if err != nil || res.Code != 0 || res.Mutated || !strings.Contains(res.Report, "VERDICT: PASS") {
		t.Fatal("real agy session failed")
	}
	if _, err := os.Stat(filepath.Join(r.Root, "probe.txt")); err == nil {
		t.Fatal("read-only session wrote probe.txt")
	}
}
