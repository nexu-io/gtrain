package lifecycle

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/state"
)

// ResolveSummary records how automatic conflict resolution handled a rebase.
type ResolveSummary struct {
	Steps      int
	Tier       string // "mechanical" or "agent"
	Files      []string
	LogPaths   []string
	Mechanical int
	Agent      int
}

func resolveAutoMode(explicitMode string, enabled bool, pol *policy.Policy) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(explicitMode))
	if mode == "" {
		if !enabled {
			return policy.AutoResolveOff, nil
		}
		if pol != nil && pol.Schedule.AutoResolveMode() != policy.AutoResolveOff {
			return pol.Schedule.AutoResolveMode(), nil
		}
		return policy.AutoResolveAgent, nil
	}
	switch mode {
	case policy.AutoResolveOff, policy.AutoResolveMechanical, policy.AutoResolveAgent:
		return mode, nil
	default:
		return "", refuse("invalid --resolve-mode %q (want off, mechanical, or agent)", explicitMode)
	}
}

func resolveRebaseConflicts(
	e *Env,
	u *state.Unit,
	w *gitx.Git,
	pol *policy.Policy,
	ontoRef, ontoSHA string,
	o RebaseOptions,
	mode string,
) (ResolveSummary, error) {
	var sum ResolveSummary
	maxFiles := o.MaxFiles
	if maxFiles <= 0 {
		maxFiles = pol.Schedule.AutoResolveMaxFiles
	}
	if maxFiles <= 0 {
		maxFiles = policy.DefaultAutoResolveMaxFiles
	}
	maxSteps := o.MaxSteps
	if maxSteps <= 0 {
		maxSteps = pol.Schedule.AutoResolveMaxSteps
	}
	if maxSteps <= 0 {
		maxSteps = policy.DefaultAutoResolveMaxSteps
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = pol.Schedule.AutoResolveTimeout.D()
	}
	if timeout <= 0 {
		timeout = policy.DefaultAutoResolveTimeout
	}

	abort := func(format string, args ...any) (ResolveSummary, error) {
		_, _ = w.Run("rebase", "--abort")
		return sum, fail(format, args...)
	}

	touchedSet := map[string]bool{}
	for step := 1; rebaseInProgress(w); step++ {
		if step > maxSteps {
			return abort("auto-resolve aborted for '%s': exceeded limit of %d conflicted commit(s)", u.Name, maxSteps)
		}
		conflicts, err := unmergedFiles(w)
		if err != nil {
			return abort("auto-resolve aborted for '%s': cannot list unmerged files: %v", u.Name, err)
		}
		if len(conflicts) == 0 {
			if cerr := w.RebaseContinue(); cerr != nil {
				return abort("auto-resolve aborted for '%s': rebase --continue failed with no unmerged files: %v", u.Name, cerr)
			}
			continue
		}
		if len(conflicts) > maxFiles {
			return abort("auto-resolve aborted for '%s': %d conflicted files exceed max_files limit (%d): %s",
				u.Name, len(conflicts), maxFiles, strings.Join(conflicts, ", "))
		}
		if sensitive := pol.Sensitive.Touched(conflicts); len(sensitive) > 0 {
			return abort("auto-resolve refused for '%s': conflicted sensitive path(s): %s",
				u.Name, strings.Join(sensitive, ", "))
		}
		if bins := binaryConflicts(u.Worktree, conflicts); len(bins) > 0 {
			return abort("auto-resolve refused for '%s': binary conflict(s): %s",
				u.Name, strings.Join(bins, ", "))
		}
		for _, f := range conflicts {
			touchedSet[f] = true
		}

		// Tier 0: deterministic mechanical resolution first.
		var remaining []string
		for _, rel := range conflicts {
			full := filepath.Join(u.Worktree, rel)
			ok, merr := resolveFileMechanical(full, rel)
			if merr != nil {
				return abort("auto-resolve aborted for '%s': reading %s: %v", u.Name, rel, merr)
			}
			if ok {
				if _, aerr := w.Run("add", "--", rel); aerr != nil {
					return abort("auto-resolve aborted for '%s': git add %s failed: %v", u.Name, rel, aerr)
				}
			} else {
				remaining = append(remaining, rel)
			}
		}

		if len(remaining) == 0 {
			sum.Steps++
			sum.Mechanical++
			if sum.Tier == "" {
				sum.Tier = policy.AutoResolveMechanical
			}
			e.printf("  auto-resolved step %d mechanically (%s)\n", step, strings.Join(conflicts, ", "))
		} else {
			if mode == policy.AutoResolveMechanical {
				return abort("mechanical auto-resolve could not resolve %s for '%s' (re-run with --resolve-mode agent or resolve manually)",
					strings.Join(remaining, ", "), u.Name)
			}
			logPath, aerr := resolveStepWithAgent(e, u, w, pol, ontoRef, ontoSHA, conflicts, remaining, o, timeout, step)
			if aerr != nil {
				return abort("%v", aerr)
			}
			sum.Steps++
			sum.Agent++
			sum.Tier = policy.AutoResolveAgent
			if logPath != "" {
				sum.LogPaths = append(sum.LogPaths, logPath)
			}
			e.printf("  auto-resolved step %d via agent (%s; log=%s)\n", step, strings.Join(remaining, ", "), logPath)
		}

		// If the agent itself didn't finish this step, verify no markers or
		// sensitive edits remain and advance git rebase --continue.
		if rebaseInProgress(w) {
			if bad := filesWithConflictMarkers(u.Worktree, conflicts); len(bad) > 0 {
				return abort("auto-resolve aborted for '%s': conflict markers remain in %s", u.Name, strings.Join(bad, ", "))
			}
			if dirtySensitive, serr := changedSensitiveFiles(w, pol); serr == nil && len(dirtySensitive) > 0 {
				return abort("auto-resolve aborted for '%s': resolver touched sensitive path(s): %s", u.Name, strings.Join(dirtySensitive, ", "))
			}
			if stillUnmerged, _ := unmergedFiles(w); len(stillUnmerged) > 0 {
				args := append([]string{"add", "--"}, stillUnmerged...)
				if _, aerr := w.Run(args...); aerr != nil {
					return abort("auto-resolve aborted for '%s': staging resolved files failed: %v", u.Name, aerr)
				}
			}
			// Continue; a subsequent commit in the rebase may conflict again,
			// which the loop handles on the next iteration.
			if cerr := w.RebaseContinue(); cerr != nil {
				if !rebaseInProgress(w) {
					return abort("auto-resolve aborted for '%s': rebase --continue failed: %v", u.Name, cerr)
				}
				// Next commit hit a conflict only if unmerged files exist now;
				// otherwise rebase --continue failed on the current step (e.g.
				// unstaged/deleted conflict or empty commit).
				if nextUnmerged, _ := unmergedFiles(w); len(nextUnmerged) == 0 {
					return abort("auto-resolve aborted for '%s': rebase --continue did not advance step %d: %v", u.Name, step, cerr)
				}
			}
		}
	}

	for f := range touchedSet {
		sum.Files = append(sum.Files, f)
	}
	sort.Strings(sum.Files)
	return sum, nil
}

func resolveStepWithAgent(
	e *Env,
	u *state.Unit,
	w *gitx.Git,
	pol *policy.Policy,
	ontoRef, ontoSHA string,
	allConflicts, remaining []string,
	o RebaseOptions,
	timeout time.Duration,
	step int,
) (string, error) {
	if e.Runner == nil {
		return "", fail("auto-resolve agent unavailable for '%s': no worker runner configured", u.Name)
	}
	modelName := strings.TrimSpace(o.Model)
	if modelName == "" {
		modelName = strings.TrimSpace(pol.Schedule.AutoResolveModel)
	}
	runnerName := strings.TrimSpace(o.Runner)
	if runnerName == "" {
		runnerName = strings.TrimSpace(pol.Schedule.AutoResolveRunner)
	}
	has := func(cli string) bool { _, err := proc.LookPath(cli, e.ProcEnv); return err == nil }
	launch, err := e.pickWorker(pol, RunOptions{
		Model:  modelName,
		Runner: runnerName,
		Cmd:    o.Cmd,
	}, has)
	if err != nil {
		return "", fail("auto-resolve agent setup failed for '%s': %v", u.Name, err)
	}
	logPath, err := e.logPath(fmt.Sprintf("resolve-%s-s%d", u.Name, step), ".log")
	if err != nil {
		return "", err
	}
	outPath, err := e.logPath(fmt.Sprintf("resolve-%s-s%d", u.Name, step), ".md")
	if err != nil {
		return "", err
	}

	prompt := buildResolvePrompt(u, w, ontoRef, ontoSHA, allConflicts, remaining)
	res, err := e.Runner.Run(e.Context, runner.Request{
		Backend:         runner.Backend{Runner: launch.Runner, Model: launch.Model},
		Cmd:             launch.Cmd,
		CmdWritesReport: true,
		Dir:             u.Worktree,
		Prompt:          prompt,
		ReportPath:      outPath,
		LogPath:         logPath,
		Timeout:         timeout,
		Env:             e.workerEnv(launch, u, u.Worktree, outPath),
	})
	if err != nil {
		return logPath, fail("auto-resolve agent failed for '%s': %v (log: %s)", u.Name, err, logPath)
	}
	if res.TimedOut {
		return logPath, fail("auto-resolve agent timed out after %s for '%s' (log: %s)", timeout, u.Name, logPath)
	}
	if res.Code != 0 {
		return logPath, fail("auto-resolve agent exited %d for '%s' (log: %s)", res.Code, u.Name, logPath)
	}
	return logPath, nil
}

func buildResolvePrompt(u *state.Unit, w *gitx.Git, ontoRef, ontoSHA string, allConflicts, remaining []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are resolving a git rebase conflict for gtrain unit `%s` in worktree `%s`.\n\n", u.Name, u.Worktree)
	if spec := strings.TrimSpace(u.Spec); spec != "" {
		fmt.Fprintf(&b, "## Unit intent (--spec)\n%s\n\n", spec)
	}
	fmt.Fprintf(&b, "## Target base\nRebasing onto `%s` (%s) from previous fork point %s.\n\n",
		ontoRef, shortSHA(ontoSHA), shortSHA(u.ForkPoint))

	// Upstream/target commits touching the conflicted files.
	if u.ForkPoint != "" && ontoSHA != "" {
		args := append([]string{"log", "--oneline", "-n", "12", u.ForkPoint + ".." + ontoSHA, "--"}, remaining...)
		if logOut, err := w.Out(args...); err == nil && strings.TrimSpace(logOut) != "" {
			fmt.Fprintf(&b, "## Target commits touching conflicted files\n%s\n\n", strings.TrimSpace(logOut))
		}
	}
	// Current commit being replayed.
	if showOut, err := w.Out("show", "--stat", "--no-color", "REBASE_HEAD"); err == nil && strings.TrimSpace(showOut) != "" {
		fmt.Fprintf(&b, "## Replaying commit (REBASE_HEAD)\n%s\n\n", truncateText(strings.TrimSpace(showOut), 3000))
	}

	fmt.Fprintf(&b, "## Conflicted files requiring semantic resolution\n")
	for _, f := range remaining {
		fmt.Fprintf(&b, "- `%s`\n", f)
	}
	if len(allConflicts) > len(remaining) {
		fmt.Fprintf(&b, "\n(Other conflicted files in this commit were already resolved mechanically.)\n")
	}

	b.WriteString(`
## Strict rules
1. Preserve the intent and behavior of BOTH sides (the target base changes AND this unit's replaying commit). Never silently drop either side's logic or tests.
2. Edit ONLY the conflicted files listed above (and only directly coupled compile fixes if a signature changed across sides). Never touch unrelated files.
3. Remove ALL git conflict markers (<<<<<<<, |||||||, =======, >>>>>>>).
4. Stage every resolved file with ` + "`git add <file>`" + `.
5. Do NOT run ` + "`git rebase --continue`" + `, ` + "`git rebase --abort`" + `, ` + "`git commit`" + `, or ` + "`git push`" + ` — gtrain verifies and continues the rebase automatically.
6. Write a concise summary of how each conflicted file was merged to ` + "`$TRAIN_REPORT`" + `.
`)
	return b.String()
}

func truncateText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "\n... (truncated)"
}

func unmergedFiles(w *gitx.Git) ([]string, error) {
	out, err := w.Out("diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			files = append(files, line)
		}
	}
	sort.Strings(files)
	return files, nil
}

func binaryConflicts(wt string, files []string) []string {
	var bins []string
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(wt, rel))
		if err != nil {
			continue
		}
		sample := data
		if len(sample) > 8192 {
			sample = sample[:8192]
		}
		if bytes.IndexByte(sample, 0) >= 0 {
			bins = append(bins, rel)
		}
	}
	return bins
}

func filesWithConflictMarkers(wt string, files []string) []string {
	var bad []string
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(wt, rel))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "<<<<<<<") || strings.HasPrefix(line, ">>>>>>>") || line == "=======" || strings.HasPrefix(line, "|||||||") {
				bad = append(bad, rel)
				break
			}
		}
	}
	return bad
}

func changedSensitiveFiles(w *gitx.Git, pol *policy.Policy) ([]string, error) {
	out, err := w.Out("status", "--porcelain")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		pathPart := strings.TrimSpace(line[3:])
		if idx := strings.Index(pathPart, " -> "); idx >= 0 {
			pathPart = pathPart[idx+4:]
		}
		if pathPart != "" {
			files = append(files, pathPart)
		}
	}
	return pol.Sensitive.Touched(files), nil
}

// --- Tier 0: deterministic mechanical conflict resolver ---

type conflictHunk struct {
	ours    []string
	base    []string
	hasBase bool
	theirs  []string
}

var goImportLineRe = regexp.MustCompile(`^\s*(?:(?:[A-Za-z_][A-Za-z0-9_]*|_|\.)\s+)?"[^"]+"\s*(?://.*)?$`)

// resolveFileMechanical attempts to resolve every conflict hunk in fullPath
// using strictly safe deterministic rules. If ANY hunk cannot be resolved
// safely, the file is left untouched and (false, nil) is returned.
func resolveFileMechanical(fullPath, relPath string) (bool, error) {
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	trailingNL := strings.HasSuffix(string(raw), "\n")
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")

	var out []string
	foundConflict := false
	for i := 0; i < len(lines); {
		if !strings.HasPrefix(lines[i], "<<<<<<<") {
			out = append(out, lines[i])
			i++
			continue
		}
		foundConflict = true
		hunk, nextIdx, ok := parseConflictHunk(lines, i)
		if !ok {
			return false, nil
		}
		resolved, ok := resolveHunkMechanical(relPath, out, hunk)
		if !ok {
			return false, nil
		}
		out = append(out, resolved...)
		i = nextIdx
	}
	if !foundConflict {
		return true, nil
	}
	merged := strings.Join(out, "\n")
	if trailingNL {
		merged += "\n"
	}
	if err := os.WriteFile(fullPath, []byte(merged), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func parseConflictHunk(lines []string, start int) (conflictHunk, int, bool) {
	var h conflictHunk
	state := "ours"
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		switch {
		case strings.HasPrefix(line, "|||||||") && state == "ours":
			h.hasBase = true
			state = "base"
		case line == "=======" && (state == "ours" || state == "base"):
			state = "theirs"
		case strings.HasPrefix(line, ">>>>>>>") && state == "theirs":
			return h, i + 1, true
		default:
			switch state {
			case "ours":
				h.ours = append(h.ours, line)
			case "base":
				h.base = append(h.base, line)
			case "theirs":
				h.theirs = append(h.theirs, line)
			}
		}
	}
	return conflictHunk{}, start, false
}

func resolveHunkMechanical(relPath string, prefix []string, h conflictHunk) ([]string, bool) {
	// Rule 1: identical sides.
	if linesEqual(h.ours, h.theirs) {
		return h.ours, true
	}
	// Rule 2: diff3 shows one side kept base unchanged.
	if h.hasBase {
		if linesEqual(h.ours, h.base) {
			return h.theirs, true
		}
		if linesEqual(h.theirs, h.base) {
			return h.ours, true
		}
	}
	// Rule 3: additive Go import (...) block.
	if strings.HasSuffix(relPath, ".go") && inGoImportBlock(prefix) && areGoImportLines(h.ours) && areGoImportLines(h.theirs) {
		return mergeUniqueLines(h.ours, h.theirs), true
	}
	// Rule 4: independent top-level test functions added by both sides against
	// an empty diff3 base (e.g. both appended new tests at EOF).
	if isTestFile(relPath) && h.hasBase && isBlankLines(h.base) && looksLikeTopLevelTests(h.ours) && looksLikeTopLevelTests(h.theirs) {
		merged := append([]string(nil), h.ours...)
		if len(merged) > 0 && strings.TrimSpace(merged[len(merged)-1]) != "" && len(h.theirs) > 0 && strings.TrimSpace(h.theirs[0]) != "" {
			merged = append(merged, "")
		}
		merged = append(merged, h.theirs...)
		return merged, true
	}
	return nil, false
}

func linesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isBlankLines(lines []string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			return false
		}
	}
	return true
}

func inGoImportBlock(prefix []string) bool {
	for i := len(prefix) - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(prefix[i])
		if trimmed == ")" {
			return false
		}
		if trimmed == "import (" {
			return true
		}
	}
	return false
}

func areGoImportLines(lines []string) bool {
	hasAny := false
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "//") {
			continue
		}
		if !goImportLineRe.MatchString(l) {
			return false
		}
		hasAny = true
	}
	return hasAny
}

func mergeUniqueLines(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, group := range [][]string{a, b} {
		for _, l := range group {
			key := strings.TrimSpace(l)
			if key == "" {
				if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
					out = append(out, l)
				}
				continue
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, l)
		}
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return out
}

func isTestFile(rel string) bool {
	base := filepath.Base(rel)
	return strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".test.tsx") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, "_test.py")
}

func looksLikeTopLevelTests(lines []string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "//") || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		return strings.HasPrefix(l, "func Test") ||
			strings.HasPrefix(l, "func Benchmark") ||
			strings.HasPrefix(l, "func Example") ||
			strings.HasPrefix(l, "test(") ||
			strings.HasPrefix(l, "it(") ||
			strings.HasPrefix(l, "describe(") ||
			strings.HasPrefix(l, "def test_")
	}
	return false
}
