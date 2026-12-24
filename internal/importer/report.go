package importer

import (
	"os"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	reviewparse "github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/rules"
)

// report is what an L1 report file says about its review.
type report struct {
	items    []model.FindingItem
	verdict  string
	summary  string
	reviewer string
	recorded bool // written by `review --record`
}

func readReport(path string) (report, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return report{}, err
	}
	text := strings.ToValidUTF8(string(b), "�")
	r := parseReport(text)
	if r.verdict == model.VerdictBlock {
		tags := policy.Default().Review.BlockerTags
		for _, f := range reviewparse.ParseFindings(text, tags, false) {
			if rules.HasBlockerEvidence(f, tags) {
				r.items = append(r.items, f)
			}
		}
	}
	return r, nil
}

// parseReport: the verdict is
// the last "VERDICT: PASS|BLOCK" among the last 8 non-empty lines (ignoring
// surrounding *, `, # and spaces), anything else is incomplete; the summary
// is the first other line, at most 200 characters. It also reads the
// reviewer from a `--record` report ("Reviewer: …") or the "# Review by …"
// headings of a dual review.
func parseReport(text string) report {
	var lines []string
	for _, ln := range pySplitLines(strings.TrimSpace(text)) {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	r := report{verdict: "incomplete", summary: "Review completed"}
	tail := lines
	if len(tail) > 8 {
		tail = tail[len(tail)-8:]
	}
	for i := len(tail) - 1; i >= 0; i-- {
		switch strings.ToUpper(strings.Trim(tail[i], "*`# ")) {
		case "VERDICT: PASS":
			r.verdict = "pass"
		case "VERDICT: BLOCK":
			r.verdict = "block"
		default:
			continue
		}
		break
	}
	for _, ln := range lines {
		if !strings.HasPrefix(strings.ToUpper(ln), "VERDICT:") {
			r.summary = truncRunes(ln, 200)
			break
		}
	}
	var dual []string
	for _, ln := range lines {
		switch {
		case strings.HasPrefix(ln, "# L1 Review Round "):
			r.recorded = true
		case r.recorded && strings.HasPrefix(ln, "Reviewer: "):
			r.reviewer = strings.TrimSpace(strings.TrimPrefix(ln, "Reviewer: "))
		case r.recorded && strings.HasPrefix(ln, "Summary: "):
			r.summary = truncRunes(strings.TrimSpace(strings.TrimPrefix(ln, "Summary: ")), 200)
		case strings.HasPrefix(ln, "# Review by "):
			dual = append(dual, strings.TrimSpace(strings.TrimPrefix(ln, "# Review by ")))
		}
	}
	if r.reviewer == "" && len(dual) > 0 {
		r.reviewer = strings.Join(dual, " + ")
	}
	return r
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// pySplitLines splits like Python's str.splitlines.
func pySplitLines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\r':
			out = append(out, string(rs[start:i]))
			if i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', ' ', ' ':
			out = append(out, string(rs[start:i]))
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}
