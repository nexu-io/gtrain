package delivery

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/state"
)

var cjk = regexp.MustCompile(`[\x{3400}-\x{4dbf}\x{4e00}-\x{9fff}\x{f900}-\x{faff}]`)

// HasCJK reports CJK characters (PR titles must be English).
func HasCJK(s string) bool { return cjk.MatchString(s) }

// Title is the default PR title: the only unit's
// summary, else "chore(<first 3 scopes>): integrate <short> (<n> units)".
func Title(t *state.Train, scopes *policy.Scopes) string {
	if len(t.Units) == 1 {
		return t.Units[0].Summary
	}
	set := map[string]bool{}
	for _, u := range t.Units {
		for _, s := range scopes.Infer(u.Files) {
			if s != "docs" && s != "tools" {
				set[s] = true
			}
		}
	}
	var list []string
	for s := range set {
		list = append(list, s)
	}
	sort.Strings(list)
	tag := "train"
	if len(list) > 0 {
		tag = strings.Join(list[:min(3, len(list))], ",")
	}
	return fmt.Sprintf("chore(%s): integrate %s (%d units)", tag, t.Short(), len(t.Units))
}

// Followups are the open follow-up findings (blockers demoted after a
// review budget) of the units on t, in train order, then those of t's own
// L2 reviews.
func Followups(st *state.State, t *state.Train) []*state.Finding {
	order := map[string]int{"": len(t.Units)} // "": the train's own
	for i, u := range t.Units {
		order[u.Name] = i
	}
	var out []*state.Finding
	for _, f := range st.Findings {
		if _, on := order[f.Unit]; on && (f.Unit != "" || f.Train == t.Branch) && f.Class == model.FindingFollowup && f.Status != "resolved" {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if order[a.Unit] != order[b.Unit] {
			return order[a.Unit] < order[b.Unit]
		}
		if a.RaisedAt != b.RaisedAt {
			return a.RaisedAt < b.RaisedAt
		}
		return a.ID < b.ID
	})
	return out
}

// Overrides are the override.recorded events on t, its contract and the
// units on it, in log order.
func Overrides(st *state.State, t *state.Train) []state.Override {
	var out []state.Override
	for _, o := range st.Overrides {
		switch o.Subject.Kind {
		case model.KindTrain, model.KindContract:
			if o.Subject.Name == t.Branch {
				out = append(out, o)
			}
		case model.KindUnit:
			if t.HasUnit(o.Subject.Name) {
				out = append(out, o)
			}
		}
	}
	return out
}

// Body is what the PR description is made of.
type Body struct {
	Train     *state.Train
	Tip       string // train head
	Content   string // git tree of Tip (enables tree-bound check evidence across restacks)
	Prog      string
	Surface   review.Surface // the L2 coupling surface (review.ComputeSurface)
	Followups []*state.Finding
	Overrides []state.Override
	// L2 is the coupling evidence of Tip under the review rules (L2At): open
	// blockers decide, not the reviewer's verdict, and a review of other
	// content is no evidence. "" shows the recorded verdict as it is.
	L2 model.Result
}

// L2At is the L2 evidence of t at tip, whose tree is content: UNKNOWN when
// the last review is of other content, else state.L2Status.
func L2At(st *state.State, t *state.Train, content, tip string) model.Result {
	if !t.Coupling.BoundTo(content, tip) {
		return model.UNKNOWN
	}
	return st.L2Status(t)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// Render describes the train and adds what the gates know:
// the train check line says whether it passed on this head, a unit boarded
// past its gate says so, and the follow-up findings and every override are
// listed.
func (b Body) Render() string {
	t := b.Train
	lines := []string{
		"## Summary",
		"",
		fmt.Sprintf("Release train `%s` integrating **%d** independently reviewed unit(s) onto `%s`.", t.Branch, len(t.Units), strings.TrimPrefix(t.Base, "origin/")),
	}
	if ws, ok1 := t.WindowStartTime(); ok1 {
		if we, ok2 := t.SealTime(); ok2 {
			note := fmt.Sprintf("Scheduled window: `%s`–`%s`", ws.Local().Format("2006-01-02 15:04"), we.Local().Format("15:04 MST"))
			if t.SealReason != "" {
				note += fmt.Sprintf(" (sealed by `%s`)", t.SealReason)
			}
			lines = append(lines, "", note+".")
		}
	}
	if s := t.Sync; s != nil {
		resolved := map[string]bool{}
		for _, r := range s.Resolved {
			resolved[r] = true
		}
		lines = append(lines, "", fmt.Sprintf("It sits on upstream sync merge `%s` (upstream snapshot `%s`, %d conflict(s) resolved by hand; see `git show --remerge-diff %s`).",
			Short(s.MergeSHA), Short(s.VendorSHA), len(resolved), Short(s.MergeSHA)))
	}
	lines = append(lines, "", "## Boarded Units & L1 Review Provenance", "", "| Unit | Commit(s) | Summary | L1 Review |", "| --- | --- | --- | --- |")
	for _, u := range t.Units {
		var shas []string
		for _, s := range u.TrainSHAs {
			shas = append(shas, "`"+Short(s)+"`")
		}
		rounds := u.ReviewRounds
		if rounds == 0 {
			rounds = 1
		}
		reviewer := u.Reviewer
		if reviewer == "" {
			reviewer = "L1"
		}
		verdict := "PASS"
		if u.Override != "" {
			verdict = "OVERRIDDEN"
		}
		lines = append(lines, fmt.Sprintf("| `%s` | %s | %s | %s (r%d `%s` via %s) |", u.Name, strings.Join(shas, ", "), u.Summary, verdict, rounds, Short(u.ReviewSHA), reviewer))
	}

	gate := fmt.Sprintf("PASSED on `%s`", Short(t.CheckedSHA))
	switch {
	case t.CheckedSHA == "":
		gate = fmt.Sprintf("NOT RUN on `%s`", Short(b.Tip))
	case !t.CheckBoundTo(b.Content, b.Tip):
		gate = fmt.Sprintf("NOT PASSED on `%s` (last pass `%s`)", Short(b.Tip), Short(t.CheckedSHA))
	case t.CheckedSHA != b.Tip:
		gate = fmt.Sprintf("PASSED on `%s` (identical tree at `%s`)", Short(t.CheckedSHA), Short(b.Tip))
	}
	coupling := strings.ToUpper(t.Coupling.Verdict)
	switch {
	case b.L2 == model.PASS && t.Coupling.Verdict == model.VerdictBlock:
		coupling = "PASS (no blocker open; the rest are follow-ups)"
	case b.L2 == model.PASS:
		coupling = "PASS"
	case b.L2 == model.FAIL:
		coupling = "BLOCK"
	case b.L2 == model.UNKNOWN && coupling != "":
		coupling = fmt.Sprintf("PENDING on `%s` (last review: %s at `%s`)", Short(b.Tip), coupling, Short(t.Coupling.SHA))
	case coupling == "":
		coupling = "PENDING"
	}
	summary := t.Coupling.Summary
	if summary == "" {
		summary = "-"
	}
	contracts := strings.Join(b.Surface.Chokepoints, ",")
	if contracts == "" {
		contracts = "none"
	}
	lines = append(lines,
		"",
		"## Verification & Coupling",
		"",
		fmt.Sprintf("- **Train head**: `%s` (base `%s`)", b.Tip, t.BaseSHA),
		fmt.Sprintf("- **Local train gate (`%s check --train`)**: %s", b.Prog, gate),
		fmt.Sprintf("- **L2 cross-unit coupling review**: %s — %s", coupling, summary),
		fmt.Sprintf("- **Shared touchpoints**: files=%d, dirs=%d, contracts=%s", len(b.Surface.SharedFiles), len(b.Surface.SharedDirs), contracts),
		"- **Review scope**: L1 covers individual changes. L2 covers interactions between units.",
	)
	if len(b.Followups) > 0 {
		lines = append(lines, "", "## Follow-up Findings", "")
		for _, f := range b.Followups {
			from := f.Unit
			if from == "" {
				from = "L2"
			}
			lines = append(lines, fmt.Sprintf("- `%s` %s `%s`: %s", from, f.P, oneLine(f.Where), oneLine(f.Title)))
		}
	}
	if len(b.Overrides) > 0 {
		lines = append(lines, "", "## Gate Overrides", "")
		for _, o := range b.Overrides {
			lines = append(lines, fmt.Sprintf("- **%s** gate on `%s` passed despite %s by %s at %s: %s", o.Gate, o.Subject, o.Result, o.Actor, o.At, oneLine(o.Reason)))
		}
	}
	strategy := "Use **rebase merge** or **merge commit** (do not squash multi-unit trains) so each unit remains an atomic, independently revertable commit on the target branch."
	if t.Sync != nil {
		strategy = "Merge with a **merge commit** only. Rebase or squash would drop the upstream parent of the sync merge, which the next upstream sync needs as its merge base."
	}
	lines = append(lines, "", "## Merge Strategy", "", strategy)
	return strings.Join(lines, "\n") + "\n"
}
