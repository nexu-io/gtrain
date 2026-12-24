package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunExitCodeAndLog(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "logs", "x.log")
	res, err := Run(context.Background(), Cmd{Shell: "echo out; echo err >&2; exit 3", Dir: dir, LogPath: log})
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != 3 || res.OK() || res.TimedOut {
		t.Fatalf("result: %+v", res)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "out") || !strings.Contains(string(b), "err") {
		t.Fatalf("log: %q", b)
	}
}

func TestTimeoutKillsTheWholeGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// The shell ignores TERM so the grace period must escalate to KILL, and
	// a background grandchild must die with the group.
	script := "trap '' TERM; sleep 30 & echo $! > " + pidFile + "; wait"
	start := time.Now()
	res, err := Run(context.Background(), Cmd{Argv: []string{"/bin/sh", "-c", script}, Timeout: 300 * time.Millisecond, Grace: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.OK() {
		t.Fatalf("expected timeout: %+v", res)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("termination took too long")
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	for _, c := range strings.TrimSpace(string(b)) {
		pid = pid*10 + int(c-'0')
	}
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Fatalf("grandchild %d survived the group kill", pid)
	}
}

func TestCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	res, err := Run(ctx, Cmd{Argv: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Canceled || res.Code >= 0 {
		t.Fatalf("expected a signaled, canceled result: %+v", res)
	}
}

func TestOutputStdinAndEnvPath(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "mytool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\ncat; echo \"$GREETING\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := Setenv(os.Environ(), "PATH", dir+":/usr/bin:/bin")
	env = Setenv(env, "GREETING", "hi")
	res, out, _, err := Output(context.Background(), Cmd{Argv: []string{"mytool"}, Env: env, Stdin: strings.NewReader("in\n")})
	if err != nil || !res.OK() {
		t.Fatalf("%+v %v", res, err)
	}
	if out != "in\nhi\n" {
		t.Fatalf("output %q", out)
	}
	if v, _ := Getenv(env, "GREETING"); v != "hi" {
		t.Fatal("Getenv")
	}
}

func TestStartFailureIsAnError(t *testing.T) {
	_, err := Run(context.Background(), Cmd{Argv: []string{"definitely-not-a-binary-xyz"}})
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := Run(context.Background(), Cmd{}); err == nil {
		t.Fatal("empty command must fail")
	}
}

func TestToolPath(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := ToolPath(home, "/usr/bin:"+filepath.Join(home, ".local", "bin")+":/bin")
	parts := strings.Split(got, ":")
	if parts[0] != filepath.Join(home, ".local", "bin") {
		t.Fatalf("preferred dir first: %s", got)
	}
	count := 0
	for _, p := range parts {
		if p == filepath.Join(home, ".local", "bin") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("duplicates: %s", got)
	}
}

// A held file stays open beside the command, which does not get it: its
// exit code, output and timeout are those of a command run without one.
func TestHoldKeepsFilesFromTheCommand(t *testing.T) {
	held, err := os.CreateTemp(t.TempDir(), "held")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	var out strings.Builder
	res, err := Run(context.Background(), Cmd{Shell: "echo leaked >&3; echo ran; exit 7", Hold: []*os.File{held}, Stdout: &out, Stderr: &out})
	if err != nil || res.Code != 7 || !strings.Contains(out.String(), "ran") {
		t.Fatalf("res=%+v err=%v out=%q", res, err, out.String())
	}
	if data, _ := os.ReadFile(held.Name()); len(data) != 0 {
		t.Fatalf("the command wrote to the held file: %q", data)
	}
	res, err = Run(context.Background(), Cmd{Shell: "sleep 30", Hold: []*os.File{held}, Timeout: 200 * time.Millisecond, Grace: time.Second})
	if err != nil || !res.TimedOut || res.Elapsed > 5*time.Second {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}
