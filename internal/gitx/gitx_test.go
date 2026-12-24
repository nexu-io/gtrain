package gitx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/testutil"
)

func TestBasics(t *testing.T) {
	r := testutil.NewRepo(t)
	g := New(r.Root, r.Env())

	common, err := g.CommonDir()
	if err != nil || common != r.CommonDir() {
		t.Fatalf("common dir %q %v", common, err)
	}
	top, _ := g.TopLevel()
	if top != r.Root {
		t.Fatalf("top %q", top)
	}
	head, err := g.RevParse("HEAD")
	if err != nil || len(head) != 40 {
		t.Fatalf("rev-parse %q %v", head, err)
	}
	if g.Verify("does-not-exist") {
		t.Fatal("Verify of a missing ref")
	}
	if _, err := g.RevParse("does-not-exist"); err == nil {
		t.Fatal("RevParse of a missing ref must fail")
	}
	tree, err := g.Tree("HEAD")
	if err != nil || len(tree) != 40 || tree == head {
		t.Fatalf("tree %q %v", tree, err)
	}

	second := r.Commit(r.Root, map[string]string{"a/x.go": "package a\n"}, "feat: x")
	if ok, _ := g.IsAncestor(head, second); !ok {
		t.Fatal("head must be an ancestor of second")
	}
	if ok, err := g.IsAncestor(second, head); ok || err != nil {
		t.Fatalf("second is not an ancestor of head: %v %v", ok, err)
	}
	names, _ := g.DiffNames(head, second, false)
	if len(names) != 1 || names[0] != "a/x.go" {
		t.Fatalf("diff names %v", names)
	}
	if n, _ := g.RevListCount(head + ".." + second); n != 1 {
		t.Fatalf("count %d", n)
	}
	if mb, _ := g.MergeBase(head, second); mb != head {
		t.Fatalf("merge base %s", mb)
	}
	files, _ := g.LsFiles("*.go")
	if len(files) != 1 {
		t.Fatalf("ls-files %v", files)
	}
	if dirty, _ := g.Dirty(); dirty {
		t.Fatal("clean tree reported dirty")
	}
	r.WriteFile(r.Root, "new.txt", "x")
	if dirty, _ := g.Dirty(); !dirty {
		t.Fatal("untracked file not reported")
	}
	if err := g.ConfigSet("branch.main.pushRemote", "BLOCKED"); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := g.ConfigGet("branch.main.pushRemote"); !ok || v != "BLOCKED" {
		t.Fatalf("config %q %v", v, ok)
	}
	if _, ok, err := g.ConfigGet("no.such.key"); ok || err != nil {
		t.Fatalf("unset config: %v %v", ok, err)
	}
}

func TestErrorCarriesStderr(t *testing.T) {
	r := testutil.NewRepo(t)
	_, err := New(r.Root, r.Env()).Run("checkout", "no-such-branch")
	var ge *Error
	if err == nil || !strings.Contains(err.Error(), "no-such-branch") {
		t.Fatalf("error must carry stderr: %v", err)
	}
	if ge, _ = err.(*Error); ge == nil || ge.Code == 0 || ExitCode(err) != ge.Code {
		t.Fatalf("typed error: %#v", err)
	}
}

func TestWorktreesBranchesAndCherryPick(t *testing.T) {
	r := testutil.NewRepo(t)
	g := New(r.Root, r.Env())
	base, _ := g.RevParse("HEAD")

	wt := filepath.Join(r.WorktreeBase(), "u1")
	if err := g.WorktreeAdd(wt, base, WorktreeAddOptions{NewBranch: "unit/u1"}); err != nil {
		t.Fatal(err)
	}
	c1 := r.Commit(wt, map[string]string{"u1.txt": "1\n"}, "feat: one")
	c2 := r.Commit(wt, map[string]string{"u1.txt": "2\n"}, "feat: two")

	list, err := g.WorktreeList()
	if err != nil || len(list) != 2 || list[0].Path != r.Root || list[1].Path != wt || list[1].Branch != "unit/u1" || list[1].Head != c2 {
		t.Fatalf("worktree list %+v %v", list, err)
	}
	commits, _ := g.RevList("--reverse", "--no-merges", base+".."+c2)
	if len(commits) != 2 || commits[0] != c1 {
		t.Fatalf("rev-list %v", commits)
	}

	if err := g.BranchCreate("train/t1", base); err != nil {
		t.Fatal(err)
	}
	board := filepath.Join(r.WorktreeBase(), "_board-t1")
	if err := g.WorktreeAdd(board, "train/t1", WorktreeAddOptions{LockReason: "train pid 1"}); err != nil {
		t.Fatal(err)
	}
	list, _ = g.WorktreeList()
	var locked *Worktree
	for i := range list {
		if list[i].Path == board {
			locked = &list[i]
		}
	}
	if locked == nil || !locked.Locked || locked.Reason != "train pid 1" {
		t.Fatalf("lock %+v", list)
	}
	if err := g.In(board).CherryPick(commits, CherryPickOptions{}); err != nil {
		t.Fatal(err)
	}
	tip, _ := g.RevParse("train/t1")
	t1, _ := g.Tree(tip)
	t2, _ := g.Tree(c2)
	if t1 != t2 {
		t.Fatal("cherry-picked content must have the same tree")
	}
	if err := g.WorktreeRemove(board, 2); err != nil {
		t.Fatal(err)
	}
	if err := g.WorktreePrune(); err != nil {
		t.Fatal(err)
	}

	// A conflicting pick fails, leaves CHERRY_PICK_HEAD, and aborts cleanly.
	other := filepath.Join(r.WorktreeBase(), "u2")
	if err := g.WorktreeAdd(other, base, WorktreeAddOptions{NewBranch: "unit/u2"}); err != nil {
		t.Fatal(err)
	}
	r.Commit(other, map[string]string{"u1.txt": "conflict\n"}, "feat: other")
	og := g.In(other)
	if err := og.CherryPick([]string{c2}, CherryPickOptions{}); err == nil {
		t.Fatal("expected a conflict")
	}
	if u, _ := og.Unmerged(); len(u) != 1 || u[0] != "u1.txt" {
		t.Fatalf("unmerged %v", u)
	}
	cp, _ := og.GitPath("CHERRY_PICK_HEAD")
	if _, err := os.Stat(cp); err != nil {
		t.Fatalf("CHERRY_PICK_HEAD: %v", err)
	}
	if err := og.CherryPickAbort(); err != nil {
		t.Fatal(err)
	}

	if err := g.UpdateRef("refs/train/units/u1", c2); err != nil {
		t.Fatal(err)
	}
	if !g.Verify("refs/train/units/u1") {
		t.Fatal("update-ref")
	}
	if err := g.DeleteRef("refs/train/units/u1"); err != nil || g.Verify("refs/train/units/u1") {
		t.Fatal("delete-ref")
	}
	if err := g.WorktreeRemove(wt, 1); err != nil {
		t.Fatal(err)
	}
	if err := g.BranchDelete("unit/u1", true); err != nil {
		t.Fatal(err)
	}
	if g.Verify("unit/u1") {
		t.Fatal("branch not deleted")
	}
	if ab, _ := g.In(other).AbbrevRef(); ab != "unit/u2" {
		t.Fatalf("abbrev ref %q", ab)
	}
	if url, _ := g.RemoteURL("origin"); url != r.Origin {
		t.Fatalf("remote url %q", url)
	}
	if s, _ := g.Show(base, "README.md"); s != "# repo\n" {
		t.Fatalf("show %q", s)
	}
}

func TestTimeout(t *testing.T) {
	r := testutil.NewRepo(t)
	// An editor that never returns makes `git commit` hang until the timeout.
	g := New(r.Root, append(r.Env(), "GIT_EDITOR=sleep 30 #")).WithTimeout(200 * time.Millisecond)
	_, err := g.Run("commit", "--allow-empty")
	var ge *Error
	if err == nil {
		t.Fatal("expected timeout")
	}
	ge, _ = err.(*Error)
	if ge == nil || !ge.TimedOut || ExitCode(err) != -1 {
		t.Fatalf("timeout error: %#v", err)
	}
}
