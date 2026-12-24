package checkrun

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/policy"
)

// Inputs computes reuse input keys from one content tree. A receipt is
// reused for other content when its check definition (def_hash) and its
// input key are equal: nothing the step reads has changed.
//
//   - go-module-closure: the step
//     reads the whole tree except the build roots foreign to its module
//     closure (directories at most two deep holding a go.mod or
//     package.json that neither contain nor lie in a closure module) and
//     the files no Go build reads (.forgejo/, .github/, top-level
//     tests/*.py). The key hashes the git subtree and blob hashes of what it
//     reads. A closure whose first module has no go.mod, or a replace that
//     leaves the repository, is never reused.
//   - input-files hashes the blobs (mode, hash, path) matching the step's
//     input globs.
//   - none: the key is the content itself; such steps are never reused.
//     The key only records what ran.
type Inputs struct {
	dir     string // checkout, for go.mod files
	content string
	leaves  []treeEntry
	trees   []treeEntry
	all     []treeEntry // ls-tree order
	roots   []string
	goRoots map[string]bool // roots holding a go.mod (separate Go modules)
}

type treeEntry struct {
	mode, typ, hash, path string
}

// LoadInputs lists the content tree (`ls-tree -r -t`) once for all steps.
func LoadInputs(g *gitx.Git, dir, content string) (*Inputs, error) {
	out, err := g.Run("ls-tree", "-r", "-t", "-z", "--full-tree", content)
	if err != nil {
		return nil, err
	}
	in := &Inputs{dir: dir, content: content, goRoots: map[string]bool{}}
	rootSet := map[string]bool{}
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		meta, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("ls-tree %s: unexpected line %q", content, rec)
		}
		e := treeEntry{mode: f[0], typ: f[1], hash: f[2], path: p}
		in.all = append(in.all, e)
		if e.typ == "tree" {
			in.trees = append(in.trees, e)
			continue
		}
		in.leaves = append(in.leaves, e)
		if b := path.Base(p); b == "go.mod" || b == "package.json" {
			if d := path.Dir(p); d != "." && strings.Count(d, "/") <= 1 {
				rootSet[d] = true
				if b == "go.mod" {
					in.goRoots[d] = true
				}
			}
		}
	}
	for r := range rootSet {
		in.roots = append(in.roots, r)
	}
	sort.Strings(in.roots)
	return in, nil
}

// Key returns the input key of s and whether a receipt with that key may
// be carried to other content. A step that can never be reused (reuse
// none, or a Go closure that cannot be computed) is keyed by the content
// itself, so every receipt still names what it ran on.
func (in *Inputs) Key(s plan.Step) (key string, reusable bool, err error) {
	switch s.Reuse {
	case policy.ReuseGoModuleClosure:
		closure, ok, err := plan.Closure(in.dir, plan.StepModules(s))
		if err != nil {
			return "", false, err
		}
		if !ok {
			return in.content, false, nil
		}
		return in.closureKey(closure), true, nil
	case policy.ReuseInputFiles:
		var b strings.Builder
		fmt.Fprintf(&b, "input-files\ninputs %s\n", strings.Join(s.Inputs, "\x1f"))
		for _, e := range in.leaves {
			if policy.MatchAny(s.Inputs, e.path) {
				fmt.Fprintf(&b, "%s %s %s %s\n", e.mode, e.typ, e.hash, e.path)
			}
		}
		return digest(b.String()), true, nil
	default:
		return in.content, false, nil
	}
}

// Foreign returns the build roots that neither contain nor lie in a closure
// module. The root module "." holds every directory
// except the other Go modules: a package.json directory below it can hold
// its Go packages, so only roots with their own go.mod are foreign to it.
func (in *Inputs) Foreign(closure []string) []string {
	var out []string
	for _, r := range in.roots {
		overlap := false
		for _, c := range closure {
			if r == c || strings.HasPrefix(r, c+"/") || strings.HasPrefix(c, r+"/") || (c == "." && !in.goRoots[r]) {
				overlap = true
				break
			}
		}
		if !overlap {
			out = append(out, r)
		}
	}
	return out
}

func (in *Inputs) closureKey(closure []string) string {
	foreign := in.Foreign(closure)
	excluded := func(p string) bool {
		for _, r := range foreign {
			if p == r || strings.HasPrefix(p, r+"/") {
				return true
			}
		}
		return GoNeverReads(p)
	}
	// partial: directories holding something the step does not read; they
	// are listed entry by entry, every other directory by its tree hash.
	partial := map[string]bool{"": true}
	for _, e := range in.leaves {
		if excluded(e.path) {
			for d := path.Dir(e.path); d != "."; d = path.Dir(d) {
				partial[d] = true
			}
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "go-module-closure\nclosure %s\nforeign %s\n", strings.Join(closure, ","), strings.Join(foreign, ","))
	for _, e := range in.all {
		parent := path.Dir(e.path)
		if parent == "." {
			parent = ""
		}
		if !partial[parent] || (e.typ == "tree" && partial[e.path]) || excluded(e.path) {
			continue
		}
		fmt.Fprintf(&b, "%s %s %s %s\n", e.mode, e.typ, e.hash, e.path)
	}
	return digest(b.String())
}

// GoNeverReads: CI workflows and
// top-level Python tests, which no Go build, test or module test script reads.
func GoNeverReads(p string) bool {
	if strings.HasPrefix(p, ".forgejo/") || strings.HasPrefix(p, ".github/") || p == ".forgejo" || p == ".github" {
		return true
	}
	return strings.HasPrefix(p, "tests/") && strings.Count(p, "/") == 1 && strings.HasSuffix(p, ".py")
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
