package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/checkrun"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/review"
)

func init() {
	register(Command{Name: "try", Group: GroupGate, ReadOnly: true,
		Summary: "run local iteration checks without recording gate evidence",
		Spec: Spec{RequireSeparator: true, Flags: []Flag{
			{Name: "level", Kind: Value, Default: plan.LevelQuick, Choices: []string{plan.LevelQuick, plan.LevelUnit}},
			{Name: "only", Kind: Value, Metavar: "GLOB", Help: "run only matching step names"},
			{Name: "fresh", Kind: Bool, Help: "ignore previous draft receipts"},
			{Name: "base", Kind: Value, Metavar: "REV", Help: "what this checkout forks from (default: the unit's fork point, else the merge base with the remote's default branch)"},
		}, Positionals: []Positional{{Name: "args", Nargs: Any, Help: "arguments after -- appended to each selected command"}}},
		NoNotes: func(*Args) bool { return true }, Run: runTry})
}

// tryKeep is how long draft receipts and try logs are kept.
const tryKeep = 7 * 24 * time.Hour

// tryBaseRef is the branch an unregistered checkout is taken to fork from:
// the remote's default branch, else its main or master, else a local main or
// master. "" when none exists: HEAD itself is never the answer, it would
// hide every committed change.
func tryBaseRef(g *gitx.Git, remote string) string {
	if ref, _ := g.SymbolicRef("refs/remotes/" + remote + "/HEAD"); ref != "" && g.Verify(ref) {
		return ref
	}
	for _, ref := range []string{remote + "/main", remote + "/master", "main", "master"} {
		if g.Verify(ref) {
			return ref
		}
	}
	return ""
}

// tryUncacheable says why the tree git computes for this checkout does not
// stand for the files the steps read, or "". The content hash comes from
// `git add`, which applies the checkout's conversions: a file whose line
// endings git rewrites, or one behind a filter, hashes the same as a file
// with other bytes. Such a run still checks, but reuses and keeps nothing.
//
// conv names the conversion setup (attributes files, core.autocrlf, core.eol)
// when there is one, "" otherwise. Where every file has the line endings its
// setup checks out, the tree and the setup together fix the bytes; the tree
// alone does not, so drafts of different setups are kept apart.
func tryUncacheable(g *gitx.Git, home string) (why, conv string, err error) {
	autocrlf, configured, err := g.ConfigGet("core.autocrlf")
	if err != nil {
		return "", "", err
	}
	autocrlf = strings.ToLower(autocrlf)
	if configured && autocrlf != "input" {
		autocrlf, err = g.Out("config", "--bool", "--get", "core.autocrlf")
		if err != nil {
			return "", "", err
		}
	}
	eol, _, _ := g.ConfigGet("core.eol")
	eol = strings.ToLower(eol)
	native := "lf"
	if autocrlf == "true" || eol == "crlf" {
		native = "crlf"
	}
	listed, err := g.Run("ls-files", "-co", "--exclude-standard", "-z", "--", ".gitattributes", ":(glob)**/.gitattributes")
	if err != nil {
		return "", "", err
	}
	sum := sha256.New()
	fmt.Fprintf(sum, "autocrlf=%s eol=%s\n", autocrlf, eol)
	var files []string
	for _, f := range strings.Split(listed, "\x00") {
		if f != "" {
			files = append(files, filepath.Join(g.Dir, f))
		}
	}
	if p, err := g.GitPath("info/attributes"); err == nil {
		files = append(files, p)
	}
	if p, ok, _ := g.ConfigGet("core.attributesFile"); ok {
		files = append(files, p)
	} else if home != "" {
		files = append(files, filepath.Join(home, ".config", "git", "attributes"))
	}
	any := false
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		any = true
		fmt.Fprintf(sum, "%s %d\n%s\n", f, len(data), data)
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 || strings.HasPrefix(fields[0], "#") {
				continue
			}
			for _, a := range fields[1:] {
				if a == "ident" || strings.HasPrefix(a, "working-tree-encoding=") || (strings.HasPrefix(a, "filter=") && a != "filter=lfs") {
					return fmt.Sprintf("%s sets %s, so git does not hash the files as they are", f, a), "", nil
				}
			}
		}
	}
	if !any && autocrlf != "true" && autocrlf != "input" {
		return "", "", nil
	}
	conv = hex.EncodeToString(sum.Sum(nil))[:16]
	out, err := g.Run("ls-files", "--eol", "-c", "-o", "--exclude-standard", "-z")
	if err != nil {
		return "", "", err
	}
	for _, rec := range strings.Split(out, "\x00") {
		info, file, ok := strings.Cut(rec, "\t")
		f := strings.Fields(info)
		if !ok || len(f) < 3 {
			continue
		}
		w := strings.TrimPrefix(f[1], "w/")
		if w != "lf" && w != "crlf" && w != "mixed" {
			continue // no line endings, or content git takes for binary
		}
		attrs := append([]string{strings.TrimPrefix(f[2], "attr/")}, f[3:]...)
		text, want := autocrlf == "true" || autocrlf == "input", native
		for _, a := range attrs {
			switch {
			case a == "text" || a == "text=auto":
				text = true
			case a == "eol=lf" || a == "eol=crlf":
				text, want = true, strings.TrimPrefix(a, "eol=")
			}
		}
		if slices.Contains(attrs, "-text") {
			text = false
		}
		if text && w != want {
			return fmt.Sprintf("git rewrites the line endings of %s (%s in the checkout, %s expected)", file, w, want), conv, nil
		}
	}
	return "", conv, nil
}

// tryDirtySubmodules lists the submodules with modified or untracked files.
func tryDirtySubmodules(g *gitx.Git) ([]string, error) {
	modes, err := g.Run("ls-files", "--format=%(objectmode)")
	if err != nil {
		return nil, err
	}
	if !strings.Contains(modes, "160000\n") {
		return nil, nil
	}
	out, err := g.Run("status", "--porcelain=v2", "-z", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	var dirty []string
	recs := strings.Split(out, "\x00")
	for i := 0; i < len(recs); i++ {
		n := 0
		switch {
		case strings.HasPrefix(recs[i], "1 "):
			n = 9
		case strings.HasPrefix(recs[i], "2 "):
			n = 10
		default:
			continue
		}
		f := strings.SplitN(recs[i], " ", n)
		if n == 10 {
			i++ // the path it was renamed from follows as a record of its own
		}
		if len(f) == n && len(f[2]) == 4 && f[2][0] == 'S' && (f[2][2] == 'M' || f[2][3] == 'U') {
			dirty = append(dirty, f[n-1])
		}
	}
	return dirty, nil
}

// trySnapshot includes the checkout state that the Git tree alone cannot distinguish.
type trySnapshot struct {
	tree, uncached, conv string
	dirtySubs            []string
}

func snapshotTry(g *gitx.Git, home string) (s trySnapshot, err error) {
	if s.tree, err = checkrun.WorktreeTree(g); err != nil {
		return s, err
	}
	if s.dirtySubs, err = tryDirtySubmodules(g); err != nil {
		return s, err
	}
	if len(s.dirtySubs) > 0 {
		s.uncached = "submodule " + s.dirtySubs[0] + " has uncommitted files, which the snapshot does not hold"
		return s, nil
	}
	s.uncached, s.conv, err = tryUncacheable(g, home)
	return s, err
}

// pruneDrafts removes, at most once a day, the files under dirs last written
// more than tryKeep before now and the directories that leaves empty. Drafts
// are a cache: a lost one only makes a step run again, and an index entry
// whose receipt is gone is skipped by the lookup. Errors are ignored for the
// same reason. The first dir holds the stamp of the last pruning.
func pruneDrafts(now time.Time, dirs ...string) {
	stamp := filepath.Join(dirs[0], ".pruned")
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < 24*time.Hour {
		return
	}
	if err := os.MkdirAll(dirs[0], 0o755); err != nil {
		return
	}
	if err := os.WriteFile(stamp, nil, 0o644); err != nil {
		return
	}
	_ = os.Chtimes(stamp, now, now)
	cutoff := now.Add(-tryKeep)
	for _, root := range dirs {
		var sub []string
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != root {
					sub = append(sub, p)
				}
				return nil
			}
			if fi, err := d.Info(); err == nil && fi.ModTime().Before(cutoff) {
				_ = os.Remove(p)
			}
			return nil
		})
		for i := len(sub) - 1; i >= 0; i-- {
			_ = os.Remove(sub[i]) // fails, as it should, when not empty
		}
	}
}

type tryStep struct {
	Name    string  `json:"name"`
	Status  string  `json:"status"`
	Elapsed float64 `json:"elapsed"`
	Code    int     `json:"code"`
}

type tryResult struct {
	Level   string    `json:"level"`
	Content string    `json:"content"`
	OK      bool      `json:"ok"`
	Steps   []tryStep `json:"steps"`
	Log     string    `json:"log"`
	Excerpt string    `json:"excerpt,omitempty"`
	// Uncached says why this run left no draft receipts.
	Uncached string `json:"uncached,omitempty"`
}

func runTry(c *Ctx) error {
	dir := c.Repo.Top
	g := c.GitAt(dir)
	st, err := c.State()
	if err != nil {
		return err
	}
	head, err := g.RevParse("HEAD")
	if err != nil {
		return err
	}
	pol, err := checkPolicy(c, dir)
	if err != nil {
		return err
	}
	base := ""
	subject := model.UnitSubject(filepath.Base(dir))
	unit := c.UnitHere(st)
	if unit != nil {
		base, subject = unit.ForkPoint, model.UnitSubject(unit.Name)
	}
	if c.Args.Has("base") {
		base = ""
	}
	if base == "" {
		ref := c.Args.String("base")
		if ref == "" {
			if ref = tryBaseRef(g, pol.Forge.Remote); ref == "" {
				r := pol.Forge.Remote
				return Failf("cannot tell what this checkout forks from (no %s/HEAD, %s/main, %s/master, main or master); name it with --base REV", r, r, r)
			}
		} else if !g.Verify(ref) {
			return Failf("--base %s does not resolve to a commit", ref)
		}
		if base, err = g.MergeBase("HEAD", ref); err != nil {
			return Failf("no merge base of HEAD and %s: %v", ref, err)
		}
	}
	initial, err := snapshotTry(g, c.Home)
	if err != nil {
		return err
	}
	content := initial.tree
	// Union committed, staged, and working-tree changes, including untracked
	// files in the snapshot. Do not lose a path when a dirty edit reverts HEAD.
	changed := map[string]bool{}
	for _, args := range [][]string{
		{"diff", "--name-only", "--no-renames", "-z", base, head},
		{"diff", "--name-only", "--no-renames", "-z", head, content},
		{"diff", "--cached", "--name-only", "--no-renames", "-z", head},
	} {
		raw, err := g.Run(args...)
		if err != nil {
			return err
		}
		for _, f := range strings.Split(raw, "\x00") {
			if f != "" {
				changed[f] = true
			}
		}
	}
	// A submodule's uncommitted files are not in the snapshot, which holds the
	// commit it is at: plan for its path, and keep nothing of such a run.
	for _, p := range initial.dirtySubs {
		changed[p] = true
	}
	files := make([]string, 0, len(changed))
	for f := range changed {
		files = append(files, f)
	}
	sort.Strings(files)
	level := c.Args.String("level")
	steps, err := checkPlan(c, pol, dir, files, level, "")
	if err != nil {
		return err
	}
	if level == plan.LevelUnit && unit != nil {
		// The unit gate also runs the repros of its fixed blockers.
		regressions, _ := review.Regressions(st, unit.Name)
		for i := range regressions {
			regressions[i].Advisory = false // every local failure counts, including an unproved repro
		}
		steps = append(steps, regressions...)
	}
	only := c.Args.String("only")
	if c.Args.Has("only") {
		if _, err := path.Match(only, ""); err != nil {
			return usagef("invalid --only glob: %v", err)
		}
	}
	passthrough := c.Args.Strings("args")
	selected := steps[:0]
	for _, s := range steps {
		if c.Args.Has("only") {
			match, err := path.Match(only, s.Name)
			if err != nil {
				return usagef("invalid --only glob: %v", err)
			}
			if !match {
				continue
			}
		}
		for _, arg := range passthrough {
			s.Run += " '" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
		}
		s.DefHash = s.Hash()
		selected = append(selected, s)
	}
	if c.Args.Has("only") && len(selected) == 0 {
		return Failf("no steps match --only %q", only)
	}
	env := checkEnvWithBase(c, base)
	env.Out = io.Discard
	// Drafts live beside the ledger, never in it: their own receipt store and
	// their own logs, so no gate reads them and `land` does not account for them.
	drafts := filepath.Join(c.Repo.Common, "train", "draft-receipts")
	env.LogsDir = filepath.Join(c.Repo.Common, "train", "draft-logs")
	pruneDrafts(c.Now(), drafts, env.LogsDir)
	uncached, conv := initial.uncached, initial.conv
	if len(passthrough) > 0 {
		uncached = "arguments after -- change the commands"
	}
	// Older drafts could record a pass on transient content under the starting tree.
	drafts = filepath.Join(drafts, "v2")
	if conv != "" {
		// One store per conversion setup: under another one the same tree
		// stands for other files.
		drafts = filepath.Join(drafts, "conv-"+conv)
	}
	env.Receipts = &ledger.Receipts{Dir: drafts}
	run := checkrun.Run{Label: "try", Dir: dir, Git: g, Steps: selected, Subject: subject, Level: level, Commit: head, Content: content, AllowDirty: uncached != "", Reuse: !c.Args.Bool("fresh"), KeepGoing: true}
	if uncached == "" {
		run.ContentMatches = func() bool {
			now, err := snapshotTry(g, c.Home)
			if err != nil || now.tree != content || now.uncached != "" || now.conv != conv {
				uncached = "files changed while the checks ran"
				return false
			}
			return true
		}
	}
	res, err := checkrun.Execute(env, run)
	if err != nil {
		return err
	}
	out := checkOut(c)
	j := tryResult{Level: level, Content: content, OK: res.OK, Log: res.Log, Excerpt: res.Excerpt, Uncached: uncached, Steps: []tryStep{}}
	passed, reused, failed := 0, 0, 0
	for _, s := range res.Steps {
		status := "FAIL"
		switch s.Status {
		case model.StepOK:
			status = "PASS"
			passed++
		case model.StepReused:
			status = "REUSED"
			reused++
		default:
			failed++
		}
		fmt.Fprintf(out, "%s %.1fs %s\n", status, s.Elapsed, s.Step.Name)
		j.Steps = append(j.Steps, tryStep{s.Step.Name, status, s.Elapsed, s.Code})
	}
	if !res.OK {
		fmt.Fprintf(out, "%s\nLog: %s\n", res.Excerpt, res.Log)
	}
	if uncached != "" {
		fmt.Fprintf(out, "Not cached: %s\n", uncached)
	}
	fmt.Fprintf(out, "Summary: %d passed, %d reused, %d failed\n", passed, reused, failed)
	if c.JSON {
		if err := c.PrintJSON(j); err != nil {
			return err
		}
	}
	if !res.OK {
		return Exit(model.ExitFail)
	}
	return nil
}
