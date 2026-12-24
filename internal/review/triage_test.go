package review

import (
	"reflect"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/testutil"
)

func TestMechanicalAndLowRiskPaths(t *testing.T) {
	for _, p := range []string{"pnpm-lock.yaml", "examples/fruit/bun.lock", "garden/src/api/schema.d.ts", "api/v1/foo.pb.go", "assets/logo.png", "go.sum"} {
		if !IsMechanicalPath(p) {
			t.Errorf("IsMechanicalPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"orchard/internal/fruit/select.go", "docs/guide.md", "garden/src/App.tsx"} {
		if IsMechanicalPath(p) {
			t.Errorf("IsMechanicalPath(%q) = true, want false", p)
		}
	}
	for _, p := range []string{"docs/guide.md", "README.md", "orchard/select_test.go", "garden/src/app.test.tsx", "garden/e2e/fruit.spec.ts"} {
		if !IsLowRiskPath(p) {
			t.Errorf("IsLowRiskPath(%q) = false, want true", p)
		}
	}
	if IsLowRiskPath("orchard/select.go") {
		t.Errorf("IsLowRiskPath(orchard/select.go) = true, want false")
	}
}

func TestPreExistingFindingNeverBlocks(t *testing.T) {
	tags := []string{model.CategoryDataLoss, model.CategoryPermission, model.CategoryCrash, model.CategoryPurpose}
	text := "FINDING: P1 | orchard/access.go:8 | guest can rename a seed | category=permission | trigger=guest rename | repro=go test ./orchard | real-path=yes | introduced=pre_existing\n" +
		"FINDING: P1 | orchard/new.go:12 | nil deref on empty body | category=crash | trigger=empty body | repro=go test ./orchard | real-path=yes | introduced=new\n"
	items := ParseFindings(text, tags, false)
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2", len(items))
	}
	byWhere := map[string]model.FindingItem{}
	for _, it := range items {
		byWhere[it.Where] = it
	}
	if got := rules.Classify(byWhere["orchard/access.go:8"], tags, false); got != model.FindingSuggestion {
		t.Fatalf("pre_existing classified as %s, want suggestion", got)
	}
	if got := rules.Classify(byWhere["orchard/new.go:12"], tags, false); got != model.FindingBlocker {
		t.Fatalf("new finding classified as %s, want blocker", got)
	}
}

func TestSanitizeUnrunnableRepros(t *testing.T) {
	tags := []string{model.CategoryCrash, model.CategoryPurpose}
	items := []model.FindingItem{
		{P: "P1", Where: "a.go:10", Title: "hallucinated helper", Category: model.CategoryPurpose, Trigger: "t", Repro: `test -n "$(missing-demo-tool seeds)"`, RealPath: true},
		{P: "P1", Where: "b.go:20", Title: "real go test", Category: model.CategoryCrash, Trigger: "t", Repro: "go test ./pkg -run TestFoo", RealPath: true},
	}
	known := func(words []string) map[string]bool {
		return map[string]bool{"test": true, "go": true, "missing-demo-tool": false}
	}
	demoted := sanitizeRepros(items, tags, false, known)
	if len(demoted) != 1 || !strings.Contains(demoted[0], "missing-demo-tool not found") {
		t.Fatalf("demoted = %v", demoted)
	}
	if items[0].Repro != "" {
		t.Fatalf("hallucinated repro not cleared: %q", items[0].Repro)
	}
	if rules.Classify(items[0], tags, false) != model.FindingSuggestion {
		t.Fatalf("demoted item still blocks")
	}
	if items[1].Repro != "go test ./pkg -run TestFoo" || rules.Classify(items[1], tags, false) != model.FindingBlocker {
		t.Fatalf("valid repro unexpectedly altered: %+v", items[1])
	}
}

func TestAnalyzeDiffTiersAndCleanRebaseFingerprint(t *testing.T) {
	r := testutil.NewRepo(t)
	g := gitx.New(r.Root, nil)

	// Base has a file we will later shift lines in on main.
	base := r.Commit(r.Root, map[string]string{"app.go": "package app\n\nfunc A() {}\n\nfunc B() {}\n"}, "init")
	r.Git("checkout", "-q", "-b", "unit/u1", base)
	head1 := r.Commit(r.Root, map[string]string{
		"app.go":         "package app\n\nfunc A() {}\n\nfunc B() { println(1) }\n",
		"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
	}, "feat: update B")

	tr1 := AnalyzeDiff(g, base, head1, false)
	if tr1.Tier != TierSmall {
		t.Fatalf("tier = %s, want S (lines=%d)", tr1.Tier, tr1.ChangedLines)
	}
	if !reflect.DeepEqual(tr1.Excluded, []string{"pnpm-lock.yaml"}) || !reflect.DeepEqual(tr1.Files, []string{"app.go"}) {
		t.Fatalf("files=%v excluded=%v", tr1.Files, tr1.Excluded)
	}
	if tr1.PatchFingerprint == "" {
		t.Fatal("empty PatchFingerprint")
	}

	// Dual risk forces TierLarge even for a tiny diff.
	if trRisk := AnalyzeDiff(g, base, head1, true); trRisk.Tier != TierLarge {
		t.Fatalf("dual risk tier = %s, want L", trRisk.Tier)
	}

	// Move main by adding lines at the top of app.go (shifts B's line numbers),
	// then cleanly rebase unit/u1 onto the new main.
	r.Git("checkout", "-q", "main")
	newBase := r.Commit(r.Root, map[string]string{"app.go": "package app\n\n// comment 1\n// comment 2\n\nfunc A() {}\n\nfunc B() {}\n"}, "docs: comment")
	r.Git("checkout", "-q", "unit/u1")
	r.Git("rebase", "-q", newBase)
	head2 := r.RevParse("HEAD")

	tr2 := AnalyzeDiff(g, newBase, head2, false)
	if tr2.PatchFingerprint != tr1.PatchFingerprint {
		t.Fatalf("clean rebase changed fingerprint: before=%s after=%s", tr1.PatchFingerprint, tr2.PatchFingerprint)
	}

	// Adding a second file leaves app.go in UnchangedFiles.
	head3 := r.Commit(r.Root, map[string]string{"other.go": "package app\nfunc C() {}\n"}, "feat: add C")
	tr3 := AnalyzeDiff(g, newBase, head3, false)
	unchanged := UnchangedFiles(g, newBase, head2, tr3.FileHashes)
	if !reflect.DeepEqual(unchanged, []string{"app.go"}) {
		t.Fatalf("unchanged = %v, want [app.go]", unchanged)
	}
}
