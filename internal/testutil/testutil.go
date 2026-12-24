// Package testutil builds throwaway git repositories for tests: a main
// checkout under a temporary HOME (so `-C <name>` and the worktree base
// ~/code/.worktree/<name> resolve inside it), a bare `origin`, an isolated
// git config, and TRAIN_STATE_DIR pointing at a temporary state dir.
//
// It imports only the standard library so every package's internal tests
// can use it. Running the CLI in-process lives in testutil/clitest.
//
// stable contract. Change only additively.
package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// Repo is a temporary repository with a bare origin.
type Repo struct {
	T        testing.TB
	Name     string // directory name of the main checkout
	Home     string // HOME for git and train
	Root     string // main checkout: $HOME/code/<Name>
	Origin   string // bare repository: $HOME/origin.git
	StateDir string // TRAIN_STATE_DIR
}

// NewRepo creates $HOME/code/repo with one commit on main, pushed to a bare
// origin, and origin/main fetched. Paths are symlink-resolved (macOS /var).
func NewRepo(t testing.TB) *Repo {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &Repo{
		T:        t,
		Name:     "repo",
		Home:     home,
		Root:     filepath.Join(home, "code", "repo"),
		Origin:   filepath.Join(home, "origin.git"),
		StateDir: filepath.Join(home, "state"),
	}
	// maintenance.auto=false: git >= 2.47 runs auto-maintenance detached
	// after commit/fetch, and a background pack-refs/commit-graph writing
	// into .git races t.TempDir's cleanup ("directory not empty").
	gitconfig := "[user]\n\tname = Test\n\temail = test@example.com\n" +
		"[init]\n\tdefaultBranch = main\n[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n" +
		"[maintenance]\n\tauto = false\n[gc]\n\tauto = 0\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	InstallModels(t, home)
	if err := os.MkdirAll(r.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	r.GitIn(home, "init", "--bare", "-q", r.Origin)
	r.Git("init", "-q")
	r.Commit(r.Root, map[string]string{"README.md": "# repo\n"}, "chore: initial commit")
	r.Git("remote", "add", "origin", r.Origin)
	r.Git("push", "-q", "origin", "main")
	r.Git("fetch", "-q", "origin")
	return r
}

// ShippedModels is the model configuration the repository ships
// (config/models.yaml).
func ShippedModels() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "config", "models.yaml")
}

// InstallModels copies the shipped model configuration to
// home/.config/gtrain/models.yaml, where gtrain looks for it.
func InstallModels(t testing.TB, home string) {
	t.Helper()
	data, err := os.ReadFile(ShippedModels())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "gtrain")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models.yaml"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Env returns the environment for git and the CLI in this repo: the process
// environment with HOME, TRAIN_STATE_DIR and an isolated git config, plus
// extra "K=V" entries (which win).
func (r *Repo) Env(extra ...string) []string {
	drop := map[string]bool{"TRAIN_NAME": true, "TRAIN_AS": true, "GTRAIN_NOTIFY_AS": true, "TRAIN_STATE_DIR": true,
		"HOME": true, "GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_CONFIG_GLOBAL": true, "GIT_CONFIG_NOSYSTEM": true, "TRAIN_AUTO_REVIEW": true, "TRAIN_AUTO_RESTACK": true,
		"GTRAIN_MODELS": true, "XDG_CONFIG_HOME": true, "TRAIN_REVIEW_MODEL": true, "TRAIN_WORKER_MODEL": true}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			env = append(env, kv)
		}
	}
	env = append(env,
		"HOME="+r.Home,
		"TRAIN_STATE_DIR="+r.StateDir,
		"GIT_CONFIG_GLOBAL="+filepath.Join(r.Home, ".gitconfig"),
		"GIT_CONFIG_NOSYSTEM=1",
		"TRAIN_AUTO_REVIEW=0",
	)
	return mergeEnv(env, extra)
}

func mergeEnv(env, extra []string) []string {
	if len(extra) == 0 {
		return env
	}
	override := map[string]bool{}
	for _, kv := range extra {
		k, _, _ := strings.Cut(kv, "=")
		override[k] = true
	}
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !override[k] {
			out = append(out, kv)
		}
	}
	return append(out, extra...)
}

// Git runs git in the main checkout and returns trimmed stdout.
func (r *Repo) Git(args ...string) string {
	r.T.Helper()
	return r.GitIn(r.Root, args...)
}

// GitIn runs git in dir and returns trimmed stdout; failure fails the test.
func (r *Repo) GitIn(dir string, args ...string) string {
	r.T.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = r.Env()
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		r.T.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, stderr)
	}
	return strings.TrimSpace(string(out))
}

// WriteFile writes rel (slash path) under dir, creating parents.
func (r *Repo) WriteFile(dir, rel, content string) {
	r.T.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.T.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.T.Fatal(err)
	}
}

// Commit writes files in dir (a checkout or worktree), commits them all with
// msg, and returns the new HEAD.
func (r *Repo) Commit(dir string, files map[string]string, msg string) string {
	r.T.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r.WriteFile(dir, name, files[name])
	}
	r.GitIn(dir, "add", "-A")
	r.GitIn(dir, "commit", "-q", "--allow-empty", "-m", msg)
	return r.GitIn(dir, "rev-parse", "HEAD")
}

// RevParse resolves rev in the main checkout.
func (r *Repo) RevParse(rev string) string {
	r.T.Helper()
	return r.Git("rev-parse", "--verify", rev)
}

// Branch creates branch name at start.
func (r *Repo) Branch(name, start string) {
	r.T.Helper()
	r.Git("branch", name, start)
}

// WorktreeBase is the default layout ~/code/.worktree/<repo>.
func (r *Repo) WorktreeBase() string {
	return filepath.Join(r.Home, "code", ".worktree", r.Name)
}

// AddWorktree creates <worktree base>/<name> on a new branch at start and
// returns its path.
func (r *Repo) AddWorktree(name, branch, start string) string {
	r.T.Helper()
	path := filepath.Join(r.WorktreeBase(), name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.T.Fatal(err)
	}
	r.Git("worktree", "add", "-q", "-b", branch, path, start)
	return path
}

// CommonDir is the main checkout's git common dir.
func (r *Repo) CommonDir() string {
	return filepath.Join(r.Root, ".git")
}
