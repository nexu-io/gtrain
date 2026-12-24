package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
)

// relPolicy turns release tags on in the sandbox repository.
func relPolicy(e *dlvEnv) {
	e.r.WriteFile(e.r.Root, ".train/policy", "version: 1\nrelease:\n  tag_prefix: v\n")
}

func relRemote(e *dlvEnv, tag string) string {
	out := strings.TrimSpace(e.r.Git("ls-remote", "--tags", "origin", "refs/tags/"+tag))
	sha, _, _ := strings.Cut(out, "\t")
	return sha
}

func TestReleaseTakesTheNextPatchAndKeepsIt(t *testing.T) {
	e := dlvSetup(t)
	relPolicy(e)
	main := e.r.RevParse("main")
	if res := e.run("release", "--commit", "main"); res.code != 1 || !strings.Contains(res.stderr, "has no vMAJOR.MINOR.PATCH tag yet: name the first release with --version") {
		t.Fatalf("first release without --version: %+v", res)
	}
	e.r.Git("push", "-q", "origin", main+":refs/tags/v2.3.12a")
	// Only a commit on the base gets a number: the train tip is not on origin/main.
	if res := e.run("release", "--commit", "train/0.2.0"); res.code != 1 || !strings.Contains(res.stderr, e.tip[:10]+" is not on origin/main") || relRemote(e, "v2.3.13") != "" {
		t.Fatalf("off the base: %+v", res)
	}
	// main already carries v2.3.12a: releasing it again names that release.
	if res := e.must("release", "--commit", "main"); res.stdout != main[:10]+" is already release 2.3.12a (v2.3.12a).\n" {
		t.Fatalf("existing: %q", res.stdout)
	}
	e.r.Git("push", "-q", "origin", "train/0.2.0:main")
	if res := e.run("release", "--commit", "origin/main", "--version", "2.3.12"); res.code != 1 || !strings.Contains(res.stderr, "--version 2.3.12 is not above the latest release 2.3.12a") {
		t.Fatalf("version below latest: %+v", res)
	}
	if res := e.run("release", "--commit", "origin/main", "--version", "2.3.12a"); res.code != 1 || !strings.Contains(res.stderr, "--version must be MAJOR.MINOR.PATCH") {
		t.Fatalf("letter version: %+v", res)
	}
	e.r.Git("reset", "-q", "--hard", "origin/main")

	next := e.r.Commit(e.r.Root, map[string]string{"hotfix.txt": "x\n"}, "fix: hotfix")
	e.r.Git("push", "-q", "origin", "main")
	if res := e.must("release", "--commit", "origin/main", "--dry-run"); res.stdout != next[:10]+" would be release 2.3.13 (v2.3.13); nothing pushed.\n" || relRemote(e, "v2.3.13") != "" {
		t.Fatalf("dry run: %q", res.stdout)
	}
	res := e.must("release", "--commit", "origin/main")
	if res.stdout != "Release 2.3.13: tagged v2.3.13 at "+next[:10]+". Ship it with this number.\n" || relRemote(e, "v2.3.13") != next || e.r.RevParse("v2.3.13") != next {
		t.Fatalf("release: %q remote %s", res.stdout, relRemote(e, "v2.3.13"))
	}
	if e.count(model.TypeReleaseTagged) != 1 {
		t.Fatal("release.tagged not recorded")
	}
	if res := e.must("release", "--commit", "origin/main"); !strings.Contains(res.stdout, "is already release 2.3.13") || e.count(model.TypeReleaseTagged) != 1 {
		t.Fatalf("second release minted again: %q", res.stdout)
	}
}

func TestReleaseSkipsANumberAnotherSessionTook(t *testing.T) {
	e := dlvSetup(t)
	relPolicy(e)
	main := e.r.RevParse("main")
	e.r.Git("push", "-q", "origin", main+":refs/tags/v2.3.12")
	// Another session pushes v2.3.13 between our listing and our push: the
	// pre-push hook of the bare origin stands in for it by taking the tag
	// the moment we first try it.
	hook := e.r.Origin + "/hooks/pre-receive"
	e.r.WriteFile(e.r.Origin, "hooks/pre-receive", "#!/bin/sh\nwhile read old new ref; do\n  if [ \"$ref\" = refs/tags/v2.3.13 ] && [ ! -f taken ]; then touch taken; env -u GIT_QUARANTINE_PATH git update-ref refs/tags/v2.3.13 "+main+"; echo 'tag already exists' >&2; exit 1; fi\ndone\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	e.r.Git("checkout", "-q", "main")
	next := e.r.Commit(e.r.Root, map[string]string{"x.txt": "x\n"}, "fix: x")
	e.r.Git("push", "-q", "origin", "main")
	res := e.must("release", "--commit", "origin/main")
	if !strings.Contains(res.stdout, "Release 2.3.14: tagged v2.3.14 at "+next[:10]) || relRemote(e, "v2.3.14") != next {
		t.Fatalf("after a taken number: %+v", res)
	}
}

func TestLandTagsTheLandedCommit(t *testing.T) {
	e := dlvSetup(t)
	relPolicy(e)
	e.r.Git("push", "-q", "origin", e.r.RevParse("main")+":refs/tags/v2.3.12")
	e.r.Git("merge", "-q", "--ff-only", "train/0.2.0")
	e.r.Git("push", "-q", "origin", "main")
	res := e.must("land")
	if !strings.Contains(res.stdout, "Release 2.3.13: tagged v2.3.13 at "+e.tip[:10]) || relRemote(e, "v2.3.13") != e.tip {
		t.Fatalf("land: %+v", res)
	}
	e.must("land", "--train", "0.2.0")
	if e.count(model.TypeReleaseTagged) != 1 || relRemote(e, "v2.3.14") != "" {
		t.Fatal("landing again minted a second release")
	}
}

func TestLandTagsTheMergeCommit(t *testing.T) {
	e := dlvSetup(t)
	relPolicy(e)
	e.r.Git("push", "-q", "origin", e.r.RevParse("main")+":refs/tags/v2.3.12")
	e.r.Git("checkout", "-q", "main")
	e.r.Commit(e.r.Root, map[string]string{"other.txt": "o\n"}, "chore: other")
	e.r.Git("merge", "-q", "--no-ff", "-m", "Merge train/0.2.0", "train/0.2.0")
	merge := e.r.RevParse("main")
	e.r.Commit(e.r.Root, map[string]string{"later.txt": "l\n"}, "chore: later")
	e.r.Git("push", "-q", "origin", "main")
	e.must("land")
	if got := relRemote(e, "v2.3.13"); got != merge {
		t.Fatalf("tagged %s, want merge %s", got, merge)
	}
}

func TestStartRefusesAVersionNameWhenReleasesAreTagged(t *testing.T) {
	e := dlvSetup(t)
	e.must("seal")
	if res := e.run("start", "0.3.0", "--force", "--reason", "test", "--no-switch"); res.code != 0 {
		t.Fatalf("without release tags a version name is fine: %+v", res)
	}
	relPolicy(e)
	res := e.run("start", "0.3.1", "--force", "--reason", "test", "--no-switch")
	if res.code != 1 || !strings.Contains(res.stderr, "train names are not release numbers here") {
		t.Fatalf("version name: %+v", res)
	}
	for _, name := range []string{"v0.3.2", "0.3.3-rc.1", "0.3.4+build.5", "0.3.5a-rc.1", "v0.3.6a+build.1"} {
		if res := e.run("start", name, "--force", "--reason", "test", "--no-switch"); res.code != 1 {
			t.Fatalf("version name %s: %+v", name, res)
		}
	}
	e.must("start", "orchard-demo", "--force", "--reason", "test", "--no-switch")
}

func TestReleaseRefusesACommitANewerReleaseHolds(t *testing.T) {
	e := dlvSetup(t)
	relPolicy(e)
	e.r.Git("push", "-q", "origin", e.r.RevParse("main")+":refs/tags/v2.3.12")
	older := e.r.Commit(e.r.Root, map[string]string{"a.txt": "a\n"}, "fix: a")
	newer := e.r.Commit(e.r.Root, map[string]string{"b.txt": "b\n"}, "fix: b")
	e.r.Git("push", "-q", "origin", "main")
	if res := e.must("release", "--commit", newer); !strings.Contains(res.stdout, "Release 2.3.13") {
		t.Fatalf("newer: %q", res.stdout)
	}
	res := e.run("release", "--commit", older)
	if res.code != 1 || !strings.Contains(res.stderr, older[:10]+" already ships in release 2.3.13") || relRemote(e, "v2.3.14") != "" {
		t.Fatalf("older after newer: %+v", res)
	}
}

// The train that turns release tags on is tagged although the main
// checkout still holds the old policy: land reads the policy the shipped
// commit committed.
func TestLandReadsTheCommittedPolicy(t *testing.T) {
	e := dlvSetup(t)
	e.r.Git("push", "-q", "origin", e.r.RevParse("main")+":refs/tags/v2.3.12")
	e.r.Git("checkout", "-q", "train/0.2.0")
	tip := e.r.Commit(e.r.Root, map[string]string{".train/policy": "version: 1\nrelease:\n  tag_prefix: v\n"}, "chore(train): tag releases")
	e.r.Git("checkout", "-q", "main")
	e.r.Git("push", "-q", "origin", "train/0.2.0:main") // merged on the forge; local main lags
	res := e.must("land")
	if !strings.Contains(res.stdout, "Release 2.3.13: tagged v2.3.13 at "+tip[:10]) || relRemote(e, "v2.3.13") != tip {
		t.Fatalf("land with the policy only on the base: %+v", res)
	}
	// And start refuses a version name from the base's policy alone.
	e.r.Git("fetch", "-q", "origin")
	if res := e.run("start", "0.3.0", "--force", "--no-switch"); res.code != 1 || !strings.Contains(res.stderr, "train names are not release numbers here") {
		t.Fatalf("start with the policy only on the base: %+v", res)
	}
}

// A rebase onto a base that moved rewrites the train's commits and tree;
// the release goes to the rewritten tip.
func TestLandTagsARewrittenRebase(t *testing.T) {
	e := dlvSetup(t)
	relPolicy(e)
	e.r.Git("push", "-q", "origin", e.r.RevParse("main")+":refs/tags/v2.3.12")
	e.r.Git("checkout", "-q", "main")
	e.r.Commit(e.r.Root, map[string]string{"other.txt": "o\n"}, "chore: other")
	e.r.Git("checkout", "-q", "-b", "rebased", "train/0.2.0")
	e.r.Git("rebase", "-q", "main")
	rewritten := e.r.RevParse("HEAD")
	e.r.Git("checkout", "-q", "main")
	e.r.Commit(e.r.Root, map[string]string{"later.txt": "l\n"}, "chore: later") // never part of the train
	later := e.r.RevParse("HEAD")
	e.r.Git("reset", "-q", "--hard", rewritten)
	e.r.Git("cherry-pick", later)
	e.r.Git("push", "-q", "origin", "main")
	e.must("land", "--merged")
	if got := relRemote(e, "v2.3.13"); got != rewritten {
		t.Fatalf("tagged %s, want the rewritten tip %s", got, rewritten)
	}
}

// A rebase onto a base that changed the same file rewrites the context, so
// neither the tree nor the patch ID finds the landed commit: the merge
// commit the forge reports decides.
func TestShippedTakesTheForgeMergeCommit(t *testing.T) {
	e := dlvSetup(t)
	g := gitx.New(e.r.Root, e.r.Env())
	e.r.Git("checkout", "-q", "main")
	e.r.Commit(e.r.Root, map[string]string{"README.md": "# repo\na\nb\nc\nd\ne\n"}, "docs: long")
	e.r.Git("checkout", "-q", "-b", "x")
	tip := e.r.Commit(e.r.Root, map[string]string{"README.md": "# repo, renamed\na\nb\nc\nd\ne\n"}, "docs: rename")
	e.r.Git("checkout", "-q", "main")
	e.r.Commit(e.r.Root, map[string]string{"README.md": "# repo\na\nb\nC\nd\ne\n"}, "docs: c") // inside the rename's context
	e.r.Git("checkout", "-q", "-b", "rebased", "x")
	e.r.Git("rebase", "-q", "main")
	rewritten := e.r.RevParse("HEAD")
	if e.r.Git("show", rewritten+":README.md") != "# repo, renamed\na\nb\nC\nd\ne" {
		t.Fatal("fixture: the rebase did not merge both edits")
	}
	e.r.Git("checkout", "-q", "main")
	e.r.Git("reset", "-q", "--hard", rewritten)
	e.r.Git("push", "-q", "origin", "main")
	e.r.Git("fetch", "-q", "origin")
	tr := e.state().Train("train/0.2.0")
	if got := dlvShipped(g, tr, tip, tip, ""); got != "" {
		t.Fatalf("without the forge's merge commit: %s", got)
	}
	if got := dlvShipped(g, tr, tip, tip, rewritten); got != rewritten {
		t.Fatalf("with the merge commit: %s, want %s", got, rewritten)
	}
	if got := dlvShipped(g, tr, tip, tip, tip); got != "" {
		t.Fatalf("a merge commit off the base was trusted: %s", got)
	}
}

// A tag push that fails once leaves the train landed and its branch gone;
// landing again tags the commit the first landing recorded.
func TestLandRetriesARejectedReleaseTag(t *testing.T) {
	e := dlvSetup(t)
	relPolicy(e)
	e.r.Git("push", "-q", "origin", e.r.RevParse("main")+":refs/tags/v2.3.12")
	e.r.WriteFile(e.r.Origin, "hooks/pre-receive", "#!/bin/sh\nwhile read old new ref; do\n  if [ \"$ref\" = refs/tags/v2.3.13 ] && [ ! -f refused ]; then touch refused; echo 'denied by policy' >&2; exit 1; fi\ndone\n")
	if err := os.Chmod(e.r.Origin+"/hooks/pre-receive", 0o755); err != nil {
		t.Fatal(err)
	}
	e.r.Git("merge", "-q", "--ff-only", "train/0.2.0")
	e.r.Git("push", "-q", "origin", "main")
	res := e.must("land")
	if !strings.Contains(res.stderr, "no release tagged") || relRemote(e, "v2.3.13") != "" || e.r.Git("branch", "--list", "train/0.2.0") != "" {
		t.Fatalf("first land: %+v", res)
	}
	res = e.must("land", "--train", "0.2.0")
	if !strings.Contains(res.stdout, "Release 2.3.13: tagged v2.3.13 at "+e.tip[:10]) || relRemote(e, "v2.3.13") != e.tip {
		t.Fatalf("retry: %+v", res)
	}
}

// Stacking on a parent forked before the policy, with a main checkout that
// lags too, still refuses a version name: the target trunk decides.
func TestStartStackedReadsTheTargetTrunkPolicy(t *testing.T) {
	e := dlvSetup(t)
	e.must("seal")
	e.r.Git("checkout", "-q", "-b", "policy", "main")
	e.r.Commit(e.r.Root, map[string]string{".train/policy": "version: 1\nrelease:\n  tag_prefix: v\n"}, "chore(train): tag releases")
	e.r.Git("push", "-q", "origin", "policy:main")
	e.r.Git("checkout", "-q", "main") // the main checkout keeps the old (no) policy
	e.r.Git("fetch", "-q", "origin")
	res := e.run("start", "0.2.1", "--stack", "0.2.0", "--no-sync", "--no-switch")
	if res.code != 1 || !strings.Contains(res.stderr, "train names are not release numbers here") {
		t.Fatalf("stacked version name: %+v", res)
	}
}

// `land --merged` after a merge on the forge asks it for the merge commit
// when neither the tip nor its change can be found on the base.
func TestLandMergedAsksTheForgeForTheMergeCommit(t *testing.T) {
	e := dlvSetup(t)
	relPolicy(e)
	e.r.Git("checkout", "-q", "main")
	e.r.Commit(e.r.Root, map[string]string{"README.md": "# repo\na\nb\nc\nd\n"}, "docs: long")
	e.r.Git("push", "-q", "origin", "main")
	e.r.Git("push", "-q", "origin", "main:refs/tags/v2.3.12")
	e.r.Git("checkout", "-q", "train/0.2.0")
	e.r.Git("merge", "-q", "main")
	tip := e.r.Commit(e.r.Root, map[string]string{"README.md": "# repo, renamed\na\nb\nc\nd\n"}, "docs: rename")
	e.r.Git("checkout", "-q", "main")
	e.r.Commit(e.r.Root, map[string]string{"README.md": "# repo\na\nB\nc\nd\n"}, "docs: b")
	e.r.Git("checkout", "-q", "-b", "rebased", tip)
	e.r.Git("rebase", "-q", "main")
	rewritten := e.r.RevParse("HEAD")
	e.r.Git("checkout", "-q", "main")
	e.r.Git("reset", "-q", "--hard", rewritten)
	e.r.Git("push", "-q", "origin", "main")
	e.seed(dlvEv(model.TrainSubject("train/0.2.0"), model.TrainDispatched{PR: model.PR{Host: "forgejo", Number: 1}, Head: tip, Remote: "origin"}))
	e.forge.Snapshots[1] = forge.Snapshot{Number: 1, State: "MERGED", HeadSHA: tip, MergeCommit: rewritten}
	e.must("land", "--merged")
	if got := relRemote(e, "v2.3.13"); got != rewritten {
		t.Fatalf("tagged %q, want the merge commit %s", got, rewritten)
	}
}

// A later commit that restores the landed tree (a revert) does not take the
// release: the PR's merge commit decides, and a tree match takes the oldest.
func TestLandIgnoresALaterRevert(t *testing.T) {
	e := dlvSetup(t)
	e.r.Git("push", "-q", "origin", e.r.RevParse("main")+":refs/tags/v2.3.12")
	e.r.Git("checkout", "-q", "main")
	other := e.r.Commit(e.r.Root, map[string]string{"other.txt": "o\n"}, "chore: other")
	e.r.Git("checkout", "-q", "-b", "rebased", "train/0.2.0")
	e.r.Git("rebase", "-q", "main")
	rewritten := e.r.RevParse("HEAD")
	e.r.Git("checkout", "-q", "main")
	e.r.Git("reset", "-q", "--hard", rewritten)
	e.r.Git("revert", "--no-edit", other) // restores the original tip's tree
	e.r.Git("push", "-q", "origin", "main")
	relPolicy(e) // after the revert, which would take an uncommitted file with it
	e.seed(dlvEv(model.TrainSubject("train/0.2.0"), model.TrainDispatched{PR: model.PR{Host: "forgejo", Number: 1}, Head: e.tip, Remote: "origin"}))
	e.forge.Snapshots[1] = forge.Snapshot{Number: 1, State: "MERGED", HeadSHA: e.tip, MergeCommit: rewritten}
	e.must("land", "--merged")
	if got := relRemote(e, "v2.3.13"); got != rewritten {
		t.Fatalf("tagged %q, want the merge commit %s, not the revert", got, rewritten)
	}
}
