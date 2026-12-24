package review

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/rules"
)

// ParseVerdict: the verdict is an exact
// "VERDICT: PASS|BLOCK" among the last 8 non-empty lines (decoration
// stripped), else incomplete; the summary is the first line that is not a
// verdict, cut to 200 characters.
func ParseVerdict(text string) (verdict, summary string) {
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	verdict = model.VerdictIncomplete
	tail := lines
	if len(tail) > 8 {
		tail = tail[len(tail)-8:]
	}
	for i := len(tail) - 1; i >= 0; i-- {
		switch strings.ToUpper(strings.Trim(tail[i], "*`# ")) {
		case "VERDICT: PASS":
			verdict = model.VerdictPass
		case "VERDICT: BLOCK":
			verdict = model.VerdictBlock
		default:
			continue
		}
		break
	}
	summary = "Review completed"
	for _, l := range lines {
		if !strings.HasPrefix(strings.ToUpper(l), "VERDICT:") {
			summary = l
			break
		}
	}
	if utf8.RuneCountInString(summary) > 200 {
		summary = string([]rune(summary)[:200])
	}
	return verdict, summary
}

// findingRe is the finding pattern; the third group holds the title and,
// in the new format, the blocker fields.
var findingRe = regexp.MustCompile("(?m)^\\W*FINDING:\\s*(P[0-3])\\s*\\|\\s*([^|\\n]+?)\\s*\\|\\s*([^\\n]+?)[\\s*`]*$")

// fieldRe finds the start of a "| key=" blocker field.
var fieldRe = regexp.MustCompile(`(?i)\|\s*(category|trigger|repro|real[-_ ]?path|introduced)\s*=`)

var priorRe = regexp.MustCompile("(?mi)^\\W*PRIOR:\\s*([A-Za-z0-9_-]+)\\s*\\|\\s*(fixed|refuted|open|unresolved)\\b[^|\\n]*(?:\\|\\s*([^\\n]*?))?[\\s*`]*$")

func trimValue(s string) string { return strings.Trim(strings.TrimSpace(s), "`") }

// NormCategory maps spellings such as "Data loss" to the policy tags.
func NormCategory(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer("_", "-", " ", "-").Replace(s)
	if s == "dataloss" {
		return model.CategoryDataLoss
	}
	return s
}

// ParseFindings reads the FINDING lines. Legacy three-field lines parse
// as before (they lack the blocker fields, so the rule makes them
// suggestions); the new format adds category, trigger, repro and
// real-path after the title. Findings are deduplicated by (P, where),
// keeping the one that blocks under tags and the head budget (limited),
// and sorted by P.
func ParseFindings(text string, tags []string, limited bool) []model.FindingItem {
	return parseFindings(text, tags, limited, false)
}

// ParseL2Findings reads the FINDING lines of an L2 report. One place of a
// train may hold several defects between units, so only reports of one
// place and category are duplicates: a crash is not lost behind a purpose
// finding at its line.
func ParseL2Findings(text string, tags []string, limited bool) []model.FindingItem {
	return parseFindings(text, tags, limited, true)
}

func parseFindings(text string, tags []string, limited, byCategory bool) []model.FindingItem {
	seen := map[[3]string]int{}
	var out []model.FindingItem
	for _, m := range findingRe.FindAllStringSubmatch(text, -1) {
		f := parseFinding(m[1], m[2], m[3])
		key := [3]string{f.P, f.Where}
		if byCategory {
			key[2] = strings.ToLower(f.Category)
		}
		if i, dup := seen[key]; dup {
			// Two reviewers may report one place; keep the report that
			// blocks under the policy, so a suggestion never hides a blocker.
			if rank(f, tags, limited) > rank(out[i], tags, limited) {
				out[i] = f
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].P < out[j].P })
	return out
}

// rank orders duplicate reports of one place: a blocker under the policy
// (including the spent head budget) first, then a report with complete
// blocker evidence, then the rest.
func rank(f model.FindingItem, tags []string, limited bool) int {
	switch {
	case rules.Classify(f, tags, limited) == model.FindingBlocker:
		return 2
	case rules.HasBlockerEvidence(f, tags):
		return 1
	}
	return 0
}

// ParseFinding parses one finding given on the command line: the text of
// a FINDING line with or without the "FINDING:" prefix.
func ParseFinding(text string) (model.FindingItem, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(strings.ToUpper(text), "FINDING:") {
		text = "FINDING: " + text
	}
	fs := ParseFindings(text, nil, false)
	if len(fs) != 1 {
		return model.FindingItem{}, false
	}
	return fs[0], true
}

func parseFinding(p, where, rest string) model.FindingItem {
	f := model.FindingItem{P: p, Where: strings.Trim(where, "`* ")}
	idx := lineFields(rest, fieldRe.FindAllStringSubmatchIndex(rest, -1))
	if len(idx) == 0 {
		f.Title = strings.TrimSpace(rest)
	} else {
		f.Title = strings.TrimSpace(rest[:idx[0][0]])
	}
	for i, ix := range idx {
		end := len(rest)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		val := trimValue(rest[ix[1]:end])
		switch key := fieldKey(rest, ix); {
		case key == "category":
			f.Category = NormCategory(val)
		case key == "trigger":
			f.Trigger = val
		case key == "repro":
			f.Repro = val
		case key == "introduced":
			switch strings.ToLower(strings.NewReplacer("-", "_", " ", "_").Replace(val)) {
			case "pre_existing", "preexisting", "existing":
				f.Introduced = "pre_existing"
			case "new":
				f.Introduced = "new"
			}
		default: // real-path
			switch strings.ToLower(val) {
			case "yes", "y", "true", "1":
				f.RealPath = true
			}
		}
	}
	if file, line, ok := rules.ParseWhere(f.Where); ok {
		f.File, f.Line = file, line
	}
	return f
}

// fieldKey is the name of the field a fieldRe match starts: category,
// trigger, repro, introduced or real-path.
func fieldKey(rest string, ix []int) string {
	switch key := strings.ToLower(rest[ix[2]:ix[3]]); key {
	case "category", "trigger", "repro", "introduced":
		return key
	}
	return "real-path"
}

// lineFields leaves out the "| key=" marks that are text of the repro's
// command and not fields of the line: a repro may search or edit a fixture
// that holds a FINDING line of its own, and its last "repro=" would
// otherwise replace the command. A line gives each field once, so after
// the first repro its own fields are among the marks at its end whose
// names it has not used yet. They start at the first of those marks that
// the command does not hold in a quote or a command substitution; when no
// mark and not the end of the line is outside one (an apostrophe in a
// note), at the first of them. Text outside quotes that reads as a field
// of the line cannot be told from one.
func lineFields(rest string, idx [][]int) [][]int {
	used := map[string]bool{}
	repro := -1
	for i, ix := range idx {
		key := fieldKey(rest, ix)
		used[key] = true
		if key == "repro" {
			repro = i
			break
		}
	}
	if repro < 0 {
		return idx
	}
	after := idx[repro+1:]
	unused := len(after)
	for i := len(after) - 1; i >= 0; i-- {
		key := fieldKey(rest, after[i])
		if used[key] {
			break
		}
		used[key] = true
		unused = i
	}
	held, heldAtEnd := heldOpen(rest[idx[repro][1]:], after, idx[repro][1])
	own := unused
	for own < len(after) && held[own] {
		own++
	}
	if own == len(after) && heldAtEnd {
		own = unused
	}
	return append(idx[:repro+1:repro+1], after[own:]...)
}

// heldOpen reports, for each mark (starting at byte mark[0]-base of cmd, in
// order) and for the end of cmd, whether the shell text before it leaves
// something open: '...', "...", backticks (a command substitution, or
// Markdown around the command) or $(...), which quotes afresh inside and
// may hold (...) of its own. A backslash takes the next character outside
// single quotes. An apostrophe between two letters is prose ("doesn't" in
// a note or a comment), not a quote.
func heldOpen(cmd string, marks [][]int, base int) (at []bool, end bool) {
	at = make([]bool, len(marks))
	var quote byte    // the quote open in the innermost $(...), 0 for none
	var around []byte // the quote open around each $(...) entered; '(' for a (...) inside one
	letter := func(i int) bool { return i >= 0 && i < len(cmd) && unicode.IsLetter(rune(cmd[i])) }
	n := 0
	for i := 0; i < len(cmd); i++ {
		for n < len(marks) && marks[n][0]-base <= i {
			at[n] = quote != 0 || len(around) > 0
			n++
		}
		switch c := cmd[i]; {
		case c == '\\' && quote != '\'':
			i++
		case c == '$' && (quote == 0 || quote == '"') && strings.HasPrefix(cmd[i+1:], "("):
			around, quote = append(around, quote), 0
			i++
		case c == '(' && quote == 0 && len(around) > 0:
			around = append(around, '(')
		case c == ')' && quote == 0 && len(around) > 0:
			if was := around[len(around)-1]; was != '(' {
				quote = was
			}
			around = around[:len(around)-1]
		case c == '\'' && quote == 0 && letter(i-1) && letter(i+1):
		case quote == 0 && (c == '\'' || c == '"' || c == '`'):
			quote = c
		case c == quote:
			quote = 0
		}
	}
	return at, quote != 0 || len(around) > 0
}

// ParsePrior reads the PRIOR lines; labels maps the ids the prompt gave
// the open blockers (B1, B2, ...) to their finding ids. Unknown ids are
// ignored; "unresolved" means open; one mark per finding.
func ParsePrior(text string, labels map[string]string) []model.PriorMark {
	var out []model.PriorMark
	at := map[string]int{}
	for _, m := range priorRe.FindAllStringSubmatch(text, -1) {
		id, ok := labels[strings.ToUpper(m[1])]
		if !ok {
			continue
		}
		status := strings.ToLower(m[2])
		if status == "unresolved" {
			status = model.PriorOpen
		}
		mark := model.PriorMark{Finding: id, Status: status, Evidence: strings.TrimSpace(m[3])}
		// Reviewers of a dual review may disagree: open wins, then fixed
		// (which keeps the regression check), then refuted.
		if i, dup := at[id]; dup {
			if priorRank[status] > priorRank[out[i].Status] {
				out[i] = mark
			}
			continue
		}
		at[id] = len(out)
		out = append(out, mark)
	}
	return out
}

var priorRank = map[string]int{model.PriorOpen: 2, model.PriorFixed: 1, model.PriorRefuted: 0}

// LegacyFindings is the {p, where, title} shape review_history keeps.
func LegacyFindings(items []model.FindingItem) []model.ReviewFinding {
	out := []model.ReviewFinding{}
	for _, f := range items {
		out = append(out, model.ReviewFinding{P: f.P, Where: f.Where, Title: f.Title})
	}
	return out
}
