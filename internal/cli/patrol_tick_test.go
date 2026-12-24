package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// bin/gtrain-patrol-tick is what launchd runs every five minutes, and
// launchd starts no new tick while the script runs. The script therefore
// returns at once and leaves the patrol behind: a patrol that spends an
// hour on a sealed train does not hold up the next ticks.
func TestPatrolTickDoesNotWaitForThePatrol(t *testing.T) {
	_, here, _, _ := runtime.Caller(0)
	script := filepath.Join(filepath.Dir(here), "..", "..", "bin", "gtrain-patrol-tick")
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("the tick script is not where this test expects it: %v", err)
	}
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	// A patrol that stays busy until the test lets it go.
	fake := filepath.Join(dir, "gtrain")
	body := "#!/bin/bash\necho \"$$ $*\" >> " + started + "\nfor i in $(seq 600); do [ -e " + release + " ] && break; sleep 0.05; done\necho '  sealed train/x'\n"
	if err := os.WriteFile(fake, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	repos := filepath.Join(dir, "repos.txt")
	if err := os.WriteFile(repos, []byte("# patrolled\nrepo-a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "tick.log")
	log, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	defer os.WriteFile(release, nil, 0o644) // never leave the fake patrols behind

	lines := func(path string) []string {
		data, _ := os.ReadFile(path)
		return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(data)), "\n", "\x00"))
	}
	count := func() int {
		data, _ := os.ReadFile(started)
		return strings.Count(string(data), "\n")
	}
	tick := func() {
		t.Helper()
		cmd := exec.Command("/bin/bash", script)
		cmd.Env = append(os.Environ(), "GTRAIN_BIN="+fake, "GTRAIN_PATROL_REPOS="+repos, "GTRAIN_PATROL_STATE="+filepath.Join(dir, "state"))
		// A file, not a pipe: Wait must not wait for the patrol left behind.
		cmd.Stdout, cmd.Stderr = log, log
		begin := time.Now()
		if err := cmd.Run(); err != nil {
			t.Fatalf("tick: %v", err)
		}
		if d := time.Since(begin); d > 10*time.Second {
			t.Fatalf("the tick waited %s for its patrol", d)
		}
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("timed out waiting for %s (started: %v)", what, lines(started))
			}
		}
	}

	tick()
	waitFor("the first patrol to start", func() bool { return count() == 1 })
	// The first patrol is still busy: the next tick starts one all the same.
	tick()
	waitFor("the second patrol to start beside the first", func() bool { return count() == 2 })
	data, _ := os.ReadFile(started)
	if !strings.Contains(string(data), "-C repo-a patrol --cutoff --merge") {
		t.Fatalf("patrol was started as %q", data)
	}

	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// Both report the same thing: the log has it once, or twice when they
	// end in the same instant.
	waitFor("the patrol report in the log", func() bool {
		data, _ := os.ReadFile(logPath)
		return strings.Contains(string(data), "[repo-a] rc=0") && strings.Contains(string(data), "sealed train/x")
	})
	time.Sleep(300 * time.Millisecond)
	if data, _ := os.ReadFile(logPath); strings.Count(string(data), "sealed train/x") > 2 {
		t.Fatalf("log:\n%s", data)
	}
}
