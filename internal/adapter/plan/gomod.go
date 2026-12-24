package plan

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/gitx"
)

// Go module helpers shared by detection and the go-module-closure reuse key.

var (
	cdRE      = regexp.MustCompile(`^cd (\S+) && `)
	replaceRE = regexp.MustCompile(`=>\s*(\.{1,2}/\S+)`)
)

// CdDir returns the directory of a `cd <dir> && …` command, cleaned, or "".
func CdDir(run string) string {
	m := cdRE.FindStringSubmatch(run)
	if m == nil {
		return ""
	}
	return path.Clean(m[1])
}

// StepModules returns the Go modules a go-module-closure step builds:
// Modules when set, else the `cd <dir> && ` of Run, else the root module.
func StepModules(s Step) []string {
	if len(s.Modules) > 0 {
		out := make([]string, len(s.Modules))
		for i, m := range s.Modules {
			out[i] = path.Clean(m)
		}
		return out
	}
	if d := CdDir(s.Run); d != "" {
		return []string{d}
	}
	return []string{"."}
}

// Closure returns the module directories a step compiles: the seeds and,
// transitively, the local `replace` targets of their go.mod files in the
// checkout at dir. When a seed is a module of the root go.work, every
// module it uses and every local target it replaces with is added too: Go
// resolves the workspace modules from their directories. ok is false when
// the first seed has no go.mod, a replace or use leaves the repository, or
// the root go.work cannot be read; in that case the step cannot be reused.
func Closure(dir string, seeds []string) ([]string, bool, error) {
	if len(seeds) == 0 {
		return nil, false, nil
	}
	if !isFile(filepath.Join(dir, filepath.FromSlash(seeds[0]), "go.mod")) {
		return nil, false, nil
	}
	work, workOK, err := readGoWork(dir)
	if err != nil || !workOK {
		return nil, false, err
	}
	closure := map[string]bool{}
	todo := []string{}
	add := func(d string) {
		if !closure[d] {
			closure[d] = true
			todo = append(todo, d)
		}
	}
	member := false
	for _, s := range seeds {
		s = path.Clean(s)
		add(s)
		if work != nil && slices.Contains(work.use, s) {
			member = true
		}
	}
	if member {
		for _, d := range work.use {
			add(d)
		}
		for _, d := range work.replace {
			add(d)
		}
	}
	for len(todo) > 0 {
		d := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(d), "go.mod"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		for _, m := range replaceRE.FindAllStringSubmatch(string(data), -1) {
			rel := path.Clean(path.Join(d, m[1]))
			if strings.HasPrefix(rel, "..") {
				return nil, false, nil
			}
			add(rel)
		}
	}
	out := make([]string, 0, len(closure))
	for d := range closure {
		out = append(out, d)
	}
	sort.Strings(out)
	return out, true, nil
}

// goWork is the root go.work of a checkout: the directories it uses and
// the local targets of its replace directives, relative to the root.
type goWork struct {
	use, replace []string
}

// GoWorkFiles are the root files that configure a Go workspace.
var GoWorkFiles = []string{"go.work", "go.work.sum"}

// readGoWork reads <dir>/go.work. It returns nil, true without one, and
// ok false when the file cannot be parsed or names a directory outside
// the repository.
func readGoWork(dir string) (*goWork, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "go.work"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	w := &goWork{}
	inside := func(d string) (string, bool) {
		if len(d) >= 2 && (d[0] == '"' || d[0] == '`') && d[len(d)-1] == d[0] {
			d = d[1 : len(d)-1]
		}
		if d == "" || strings.ContainsAny(d, "\"`") || path.IsAbs(d) {
			return "", false
		}
		c := path.Clean(d)
		return c, c != ".." && !strings.HasPrefix(c, "../")
	}
	block := false
	for _, line := range strings.Split(string(data), "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(strings.NewReplacer("(", " ( ", ")", " ) ").Replace(line))
		var d string
		switch {
		case len(f) == 0:
			continue
		case block && f[0] == ")":
			block = false
			continue
		case block:
			d = f[0]
		case f[0] == "use" && len(f) == 2 && f[1] == "(":
			block = true
			continue
		case f[0] == "use" && len(f) == 2:
			d = f[1]
		case f[0] == "use":
			return nil, false, nil
		default:
			continue
		}
		c, ok := inside(d)
		if !ok {
			return nil, false, nil
		}
		w.use = append(w.use, c)
	}
	if block {
		return nil, false, nil
	}
	for _, m := range replaceRE.FindAllStringSubmatch(string(data), -1) {
		c, ok := inside(m[1])
		if !ok {
			return nil, false, nil
		}
		w.replace = append(w.replace, c)
	}
	return w, true, nil
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// goModules lists the directories of the go.mod files tracked in the
// checkout at dir ("." for the root), skipping those Go itself ignores
// (testdata, vendor, and directories starting with "." or "_"). A
// directory that is not a git checkout (the judge's export of a commit,
// which holds exactly its tracked files) is walked instead.
func goModules(dir string, changed []string) ([]string, error) {
	var listed []string
	if exists(filepath.Join(dir, ".git")) {
		out, err := gitx.New(dir, nil).Run("ls-files", "-z", "--", "*go.mod")
		if err != nil {
			return nil, err
		}
		listed = strings.Split(out, "\x00")
		// A local iteration plan also supplies untracked paths.
		listed = append(listed, changed...)
	} else {
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && d.Name() == "go.mod" {
				rel, err := filepath.Rel(dir, p)
				if err != nil {
					return err
				}
				listed = append(listed, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var mods []string
	for _, f := range listed {
		if f == "" || path.Base(f) != "go.mod" || !filepath.IsLocal(f) {
			continue
		}
		d := path.Dir(f)
		if ignoredByGo(d) || !isFile(filepath.Join(dir, filepath.FromSlash(f))) {
			continue
		}
		mods = append(mods, d)
	}
	sort.Strings(mods)
	return slices.Compact(mods), nil
}

func ignoredByGo(d string) bool {
	if d == "." {
		return false
	}
	for _, seg := range strings.Split(d, "/") {
		if seg == "testdata" || seg == "vendor" || strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "_") {
			return true
		}
	}
	return false
}

// under reports whether p is dir or lies below it ("." holds everything).
func under(p, dir string) bool {
	return dir == "." || p == dir || strings.HasPrefix(p, dir+"/")
}

// owningModule returns the deepest module of mods that holds file, or "".
func owningModule(file string, mods []string) string {
	best, depth := "", -1
	for _, m := range mods {
		d := len(m)
		if m == "." {
			d = 0
		}
		if under(file, m) && d > depth {
			best, depth = m, d
		}
	}
	return best
}
