package lifecycle

import (
	"os/exec"
	"testing"
)

// A checkout that holds its own .git needs no extra directory (and codex
// would not write a directory called .git anyway).
func TestCodexAddDirsOfPlainCheckout(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if got := (&Env{}).codexAddDirs(dir); got != nil {
		t.Fatalf("plain checkout: %q", got)
	}
	if got := (&Env{}).codexAddDirs(t.TempDir()); got != nil {
		t.Fatalf("no repository: %q", got)
	}
}
