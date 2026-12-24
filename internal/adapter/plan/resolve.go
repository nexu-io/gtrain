package plan

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/policy"
)

// Build returns the plan of the checkout at dir for the files a subject
// changes: Detect, Merge with pol, Resolve.
func Build(dir string, files []string, level string, pol *policy.Policy) ([]Step, error) {
	return BuildAt(dir, dir, files, level, pol)
}

// BuildAt is Build for files at dir whose repository is at gitDir: an
// exported commit has no .git, so its `ref` conditions are evaluated in the
// repository it came from, as `check` evaluates them in its checkout.
func BuildAt(dir, gitDir string, files []string, level string, pol *policy.Policy) ([]Step, error) {
	detected, err := Detect(dir, files, level)
	if err != nil {
		return nil, err
	}
	merged, err := Merge(detected, pol, level)
	if err != nil {
		return nil, err
	}
	return ResolveAt(merged, dir, gitDir, files)
}

// Resolve keeps the steps whose conditions hold for files and the checkout
// at dir — paths (a changed file matches) and every `when` entry — expands
// packages steps over the changed packages, clears the evaluated
// conditions and recomputes DefHash. A resolved plan resolves to itself.
func Resolve(steps []Step, dir string, files []string) ([]Step, error) {
	return ResolveAt(steps, dir, dir, files)
}

// ResolveAt is Resolve with the `ref` conditions evaluated in the
// repository at gitDir (see BuildAt).
func ResolveAt(steps []Step, dir, gitDir string, files []string) ([]Step, error) {
	var out []Step
	for _, s := range steps {
		if len(s.Paths) > 0 && !policy.AnyFileMatches(s.Paths, files) {
			continue
		}
		ok := true
		for _, c := range s.When {
			holds, err := evaluate(c, dir, gitDir, files)
			if err != nil {
				return nil, fmt.Errorf("step %q: %w", s.Name, err)
			}
			if !holds {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if s.Packages != nil {
			pkgs := changedPackages(*s.Packages, files)
			if len(pkgs) == 0 {
				continue
			}
			s.Name, s.Run = substitute(s.Name, pkgs), substitute(s.Run, pkgs)
		}
		s.When, s.Packages = nil, nil
		s.DefHash = s.Hash()
		out = append(out, s)
	}
	return out, nil
}

func evaluate(c policy.Condition, dir, gitDir string, files []string) (bool, error) {
	switch {
	case c.Not != nil:
		holds, err := evaluate(*c.Not, dir, gitDir, files)
		return !holds, err
	case len(c.Changed) > 0:
		return policy.AnyFileMatches(c.Changed, files), nil
	case c.Exists != "":
		_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(c.Exists)))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	case c.Ref != "":
		return gitx.New(gitDir, nil).Verify(c.Ref), nil
	case c.File != "":
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(c.File)))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, want := range c.Contains {
			if !strings.Contains(string(data), want) {
				return false, nil
			}
		}
		return true, nil
	}
	return false, fmt.Errorf("empty when entry")
}

// changedPackages returns "./<dir>" ("." at the root) of every changed file below p.Dir
// matching p.Match, deleted files included, sorted.
func changedPackages(p policy.Packages, files []string) []string {
	root := path.Clean(p.Dir)
	set := map[string]bool{}
	for _, f := range files {
		rel, ok := strings.CutPrefix(f, root+"/")
		if root == "." {
			rel, ok = f, true
		}
		if !ok || !policy.Match(p.Match, rel) {
			continue
		}
		if d := path.Dir(rel); d != "." {
			set["./"+d] = true
		} else {
			set["."] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var placeholderRE = regexp.MustCompile(`\{packages\}|\{n\}`)

func substitute(s string, pkgs []string) string {
	return placeholderRE.ReplaceAllStringFunc(s, func(p string) string {
		if p == policy.PlaceholderCount {
			return strconv.Itoa(len(pkgs))
		}
		return strings.Join(pkgs, " ")
	})
}
