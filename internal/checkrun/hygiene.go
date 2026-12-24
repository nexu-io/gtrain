package checkrun

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/nexu-io/gtrain/internal/gitx"
)

// aiTools names AI coding tools and their vendors as they appear in
// attribution lines ("Co-Authored-By: Claude …", "noreply@openai.com").
const aiTools = `\b(claude|anthropic|codex|openai|chatgpt|gpt-?\d|copilot|gemini|cursor|aider|devin|windsurf|opencode)\b`

var (
	// footerRE is the pattern for prohibited generated commit footers.
	footerRE = regexp.MustCompile(`(?i)(generated (with|by) ` + aiTools + `|co-authored-by:[^\n]*` + aiTools + `|🤖\s*generated)`)
	// coAuthorRE: no Co-Authored-By trailer at all (repository rule).
	coAuthorRE = regexp.MustCompile(`(?im)^\s*co-authored-by:`)
)

// latinOnly reports a subject whose letters are all Latin script.
func latinOnly(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
			return false
		}
	}
	return true
}

// Short is a compact commit ID: the first 10 characters, "-" for none.
func Short(sha string) string {
	if sha == "" {
		return "-"
	}
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// Hygiene checks commits in base..head:
// linear history, English subjects (Latin script only), no AI attribution
// and no Co-Authored-By trailer.
// It returns one message per problem; unit check and board refuse on any.
func Hygiene(g *gitx.Git, base, head string) ([]string, error) {
	var issues []string
	merges, err := g.RevList("--merges", base+".."+head)
	if err != nil {
		return nil, err
	}
	if len(merges) > 0 {
		var sample []string
		for _, m := range merges[:min(3, len(merges))] {
			sample = append(sample, Short(m))
		}
		issues = append(issues, fmt.Sprintf("merge commit(s) in %s..%s (%s); linearize onto %s (e.g. `git rebase %s`) before check/board",
			Short(base), Short(head), strings.Join(sample, ", "), Short(base), Short(base)))
	}
	out, err := g.Run("log", "--no-merges", "--format=%H%x1f%s%x1f%B%x1e", base+".."+head)
	if err != nil {
		return nil, err
	}
	var records []string
	for _, r := range strings.Split(out, "\x1e") {
		if r = strings.TrimSpace(r); r != "" {
			records = append(records, r)
		}
	}
	if len(records) == 0 && len(merges) == 0 {
		return append(issues, "no commits ahead of "+base), nil
	}
	for _, rec := range records {
		parts := strings.SplitN(rec, "\x1f", 3)
		if len(parts) < 3 {
			continue
		}
		sha, subj, body := parts[0], parts[1], parts[2]
		if !latinOnly(subj) {
			issues = append(issues, fmt.Sprintf("%s: commit subject must be in English ('%s')", Short(sha), subj))
		}
		switch {
		case footerRE.MatchString(body):
			issues = append(issues, fmt.Sprintf("%s: commit message contains forbidden 'Generated with...' text", Short(sha)))
		case coAuthorRE.MatchString(body):
			issues = append(issues, fmt.Sprintf("%s: commit message contains a forbidden Co-Authored-By trailer", Short(sha)))
		}
	}
	return issues, nil
}
