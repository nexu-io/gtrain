package review

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/rules"
)

// Diff triage tiers.
const (
	TierSmall  = "S"
	TierMedium = "M"
	TierLarge  = "L"
)

// Triage summarizes a unit's net diff (fork..head) after excluding mechanical
// files: its review tier (S/M/L), normalized per-file net-patch hashes, and an
// overall PatchFingerprint that stays identical across a clean rebase.
type Triage struct {
	Tier             string
	Files            []string
	Excluded         []string
	ChangedLines     int
	PatchFingerprint string
	FileHashes       map[string]string
}

var mechanicalBasenames = map[string]bool{
	"bun.lock":          true,
	"bun.lockb":         true,
	"pnpm-lock.yaml":    true,
	"package-lock.json": true,
	"yarn.lock":         true,
	"go.sum":            true,
	"cargo.lock":        true,
	"poetry.lock":       true,
	"uv.lock":           true,
	"schema.d.ts":       true,
}

var mechanicalExts = map[string]bool{
	".png":   true,
	".jpg":   true,
	".jpeg":  true,
	".gif":   true,
	".webp":  true,
	".ico":   true,
	".svg":   true,
	".woff":  true,
	".woff2": true,
	".ttf":   true,
	".eot":   true,
	".pdf":   true,
}

// IsMechanicalPath reports whether p is a lockfile, generated artifact, or
// binary asset that should not consume reviewer attention or raise blockers.
func IsMechanicalPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	base := strings.ToLower(path.Base(p))
	if mechanicalBasenames[base] {
		return true
	}
	if strings.HasSuffix(base, ".pb.go") || strings.HasSuffix(base, "_gen.go") ||
		strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".min.css") {
		return true
	}
	return mechanicalExts[strings.ToLower(path.Ext(base))]
}

// IsLowRiskPath reports whether p is documentation or test code.
func IsLowRiskPath(p string) bool {
	low := strings.ToLower(strings.TrimSpace(p))
	base := path.Base(low)
	if strings.HasSuffix(low, ".md") || strings.HasPrefix(low, "docs/") || strings.Contains(low, "/docs/") {
		return true
	}
	if strings.HasSuffix(base, "_test.go") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") ||
		strings.HasPrefix(low, "tests/") || strings.Contains(low, "/e2e/") {
		return true
	}
	return false
}

// AnalyzeDiff inspects fork..head to exclude mechanical files, compute the
// normalized net-patch fingerprint, and assign the S/M/L triage tier.
func AnalyzeDiff(g *gitx.Git, fork, head string, dualRisk bool) Triage {
	out := Triage{Tier: TierMedium, FileHashes: map[string]string{}}
	if g == nil || fork == "" || head == "" {
		return out
	}
	numstat, err := g.Run("diff", "--numstat", "--find-renames", fork+".."+head)
	if err != nil {
		return out
	}
	allLowRisk := true
	for _, line := range strings.Split(strings.TrimSpace(numstat), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		file := unquoteRename(parts[2])
		if IsMechanicalPath(file) {
			out.Excluded = append(out.Excluded, file)
			continue
		}
		out.Files = append(out.Files, file)
		if !IsLowRiskPath(file) {
			allLowRisk = false
		}
		if a, err := strconv.Atoi(parts[0]); err == nil {
			out.ChangedLines += a
		}
		if d, err := strconv.Atoi(parts[1]); err == nil {
			out.ChangedLines += d
		}
	}
	sort.Strings(out.Files)
	sort.Strings(out.Excluded)

	// Also exclude generated files carrying a "Code generated ... DO NOT EDIT" header.
	if len(out.Files) > 0 {
		if gen := generatedFilesAt(g, head, out.Files); len(gen) > 0 {
			var kept []string
			for _, f := range out.Files {
				if gen[f] {
					out.Excluded = append(out.Excluded, f)
				} else {
					kept = append(kept, f)
				}
			}
			out.Files = kept
			sort.Strings(out.Excluded)
			allLowRisk = true
			for _, f := range out.Files {
				if !IsLowRiskPath(f) {
					allLowRisk = false
					break
				}
			}
		}
	}

	if len(out.Files) > 0 {
		out.FileHashes = filePatchHashes(g, fork, head, out.Files)
		out.PatchFingerprint = combineHashes(out.Files, out.FileHashes)
	}

	switch {
	case dualRisk || out.ChangedLines > 300:
		out.Tier = TierLarge
	case !dualRisk && (allLowRisk || out.ChangedLines <= 60):
		out.Tier = TierSmall
	default:
		out.Tier = TierMedium
	}
	return out
}

// UnchangedFiles returns the sorted subset of files whose normalized net patch
// hash in cur matches fork..prevSHA.
func UnchangedFiles(g *gitx.Git, fork, prevSHA string, cur map[string]string) []string {
	if g == nil || fork == "" || prevSHA == "" || len(cur) == 0 {
		return nil
	}
	files := make([]string, 0, len(cur))
	for f := range cur {
		files = append(files, f)
	}
	sort.Strings(files)
	prev := filePatchHashes(g, fork, prevSHA, files)
	var unchanged []string
	for _, f := range files {
		if h, ok := prev[f]; ok && h != "" && h == cur[f] {
			unchanged = append(unchanged, f)
		}
	}
	return unchanged
}

func filePatchHashes(g *gitx.Git, from, to string, files []string) map[string]string {
	out := make(map[string]string, len(files))
	for _, f := range files {
		raw, err := g.Run("diff", "--no-ext-diff", "--no-color", "-U0", from+".."+to, "--", f)
		if err != nil {
			continue
		}
		norm := normalizePatch(raw)
		sum := sha256.Sum256([]byte(norm))
		out[f] = hex.EncodeToString(sum[:16])
	}
	return out
}

// normalizePatch keeps only added/removed content lines (dropping git index
// hashes and @@ line-number hunk headers) so a clean rebase onto a moved base
// keeps the exact same fingerprint.
func normalizePatch(raw string) string {
	var b strings.Builder
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "diff --git ") ||
			strings.HasPrefix(line, "index ") ||
			strings.HasPrefix(line, "--- ") ||
			strings.HasPrefix(line, "+++ ") ||
			strings.HasPrefix(line, "@@ ") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func combineHashes(files []string, hashes map[string]string) string {
	h := sha256.New()
	for _, f := range files {
		h.Write([]byte(f))
		h.Write([]byte{0})
		h.Write([]byte(hashes[f]))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// unquoteRename turns git's "{a => b}" or "a => b" numstat path into its new path.
func unquoteRename(p string) string {
	p = strings.TrimSpace(p)
	if i := strings.Index(p, "{"); i >= 0 {
		if j := strings.Index(p[i:], "}"); j >= 0 {
			inner := p[i+1 : i+j]
			if _, after, ok := strings.Cut(inner, " => "); ok {
				return strings.ReplaceAll(p[:i]+after+p[i+j+1:], "//", "/")
			}
		}
	}
	if _, after, ok := strings.Cut(p, " => "); ok {
		return strings.TrimSpace(after)
	}
	return p
}

var subshellCmdRe = regexp.MustCompile(`\$\(\s*([A-Za-z0-9_./-]+)`)

// reproCommands extracts the leading command word plus any top-level $(cmd ...)
// subshell command names from a repro command string.
func reproCommands(repro string) []string {
	var words []string
	if w := firstWord(repro); w != "" {
		words = append(words, w)
	}
	for _, m := range subshellCmdRe.FindAllStringSubmatch(repro, -1) {
		if w := m[1]; w != "" && w != "(" && !assignRe.MatchString(w) {
			words = append(words, w)
		}
	}
	return words
}

// SanitizeUnrunnableRepros checks every blocking finding's repro command
// against the shell's known commands (including $(cmd ...) helpers). Findings
// whose repro invokes a hallucinated/unknown command have Repro cleared so
// rules.Classify demotes them to non-blocking suggestions instead of stalling
// boarding on unrunnable repros.
func SanitizeUnrunnableRepros(items []model.FindingItem, tags []string, limited bool) []string {
	return sanitizeRepros(items, tags, limited, knownCommands)
}

func sanitizeRepros(items []model.FindingItem, tags []string, limited bool, known func([]string) map[string]bool) []string {
	var ask []string
	for _, it := range items {
		if rules.Classify(it, tags, limited) != model.FindingBlocker {
			continue
		}
		ask = append(ask, reproCommands(it.Repro)...)
	}
	if len(ask) == 0 {
		return nil
	}
	found := known(ask)
	if found == nil {
		return nil // fail-open when the shell cannot be queried
	}
	var demoted []string
	for i := range items {
		if rules.Classify(items[i], tags, limited) != model.FindingBlocker {
			continue
		}
		cmds := reproCommands(items[i].Repro)
		bad := ""
		for _, w := range cmds {
			if !found[w] {
				bad = w
				break
			}
		}
		if bad != "" {
			demoted = append(demoted, items[i].Where+" ("+bad+" not found): "+items[i].Title)
			items[i].Repro = ""
		}
	}
	return demoted
}

// generatedFilesAt returns the subset of files at ref whose content contains a
// standard "Code generated ... DO NOT EDIT" marker.
func generatedFilesAt(g *gitx.Git, ref string, files []string) map[string]bool {
	args := append([]string{"grep", "-l", "-E", `Code generated.*DO NOT EDIT`, ref, "--"}, files...)
	raw, err := g.Run(args...)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	out := map[string]bool{}
	prefix := ref + ":"
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		f := strings.TrimPrefix(strings.TrimSpace(line), prefix)
		if f != "" {
			out[f] = true
		}
	}
	return out
}

// DiffExcludeArgs returns git pathspec arguments that exclude mechanical files
// from `git diff` commands in prompts (empty when excluded is empty).
func DiffExcludeArgs(excluded []string) string {
	if len(excluded) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(" -- .")
	for _, f := range excluded {
		safe := strings.ReplaceAll(f, "'", `'\''`)
		b.WriteString(" ':(exclude)")
		b.WriteString(safe)
		b.WriteString("'")
	}
	return b.String()
}

// DemoteUntouchedFiles marks non-purpose blockers targeting files that were
// not modified in fork..head as introduced=pre_existing so they do not block.
func DemoteUntouchedFiles(items []model.FindingItem, tags []string, limited bool, touchedFiles []string) []string {
	if len(touchedFiles) == 0 {
		return nil
	}
	touched := make(map[string]bool, len(touchedFiles))
	for _, f := range touchedFiles {
		touched[f] = true
	}
	var demoted []string
	for i := range items {
		if rules.Classify(items[i], tags, limited) != model.FindingBlocker {
			continue
		}
		// category=purpose may legitimately point to a file the unit forgot to update.
		if items[i].Category == model.CategoryPurpose || items[i].File == "" {
			continue
		}
		if !touched[items[i].File] {
			items[i].Introduced = "pre_existing"
			demoted = append(demoted, items[i].Where+" (untouched file): "+items[i].Title)
		}
	}
	return demoted
}
