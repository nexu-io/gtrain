package importer

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	reviewparse "github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/rules"
)

// Status counts are exclusive. Overridden is an independent historical flag:
// the finding was open at an override, even if a later review closed it.
type OutcomeTotals struct {
	Raised                int            `json:"raised"`
	ByStatus              map[string]int `json:"by_status"`
	Overridden            int            `json:"overridden_while_open"`
	UnattributedOverrides int            `json:"unattributed_l1_overrides"`
	ImportedBlocks        int            `json:"imported_block_reviews_without_classification"`
}

func (o OutcomeTotals) String() string {
	parts := []string{fmt.Sprintf("%d raised", o.Raised)}
	for _, status := range sortedKeys(o.ByStatus) {
		parts = append(parts, fmt.Sprintf("%d %s", o.ByStatus[status], status))
	}
	parts = append(parts, fmt.Sprintf("%d overridden while open", o.Overridden))
	if o.UnattributedOverrides > 0 {
		parts = append(parts, fmt.Sprintf("%d L1 overrides without finding IDs", o.UnattributedOverrides))
	}
	if o.ImportedBlocks > 0 {
		parts = append(parts, fmt.Sprintf("%d imported block reviews without classified findings", o.ImportedBlocks))
	}
	return strings.Join(parts, ", ")
}

type BlockerHistory struct {
	ID         string          `json:"id"`
	Review     string          `json:"review"`
	Reviewer   string          `json:"reviewer,omitempty"`
	Where      string          `json:"where,omitempty"`
	Title      string          `json:"title,omitempty"`
	Status     string          `json:"status"`
	Overridden bool            `json:"overridden_while_open"`
	History    []BlockerChange `json:"history"`
}

type BlockerChange struct {
	Event    string `json:"event"`
	At       string `json:"at"`
	Action   string `json:"action"`
	Actor    string `json:"actor,omitempty"`
	Evidence string `json:"evidence,omitempty"`
}

type BlockerReport struct {
	Unit     string            `json:"unit"`
	Totals   OutcomeTotals     `json:"totals"`
	Findings []*BlockerHistory `json:"findings"`
}

// UnitBlockers expects a flattened log. Historical reviews without durable
// classification cannot establish either a blocker or its resolution.
func UnitBlockers(events []model.Event, unit string) BlockerReport {
	filter := Filter{Units: []string{unit}}
	return blockerReport(filter.Select(Visible(events)), unit, true)
}

func (r BlockerReport) Text(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s\n", r.Unit, r.Totals)
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "  %s  %s  %s  %s (%s)\n", f.ID, f.Status, f.Where, f.Title, f.Reviewer)
		for _, h := range f.History {
			fmt.Fprintf(&b, "    %s  %s  %s  %s\n", h.At, h.Action, h.Actor, strings.Join(strings.Fields(h.Evidence), " "))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func blockerReport(events []model.Event, unit string, details bool) BlockerReport {
	r := BlockerReport{Unit: unit, Totals: OutcomeTotals{ByStatus: map[string]int{}}, Findings: []*BlockerHistory{}}
	findings := map[string]*BlockerHistory{}
	type origin struct {
		unit, reviewer string
		marks          map[string]model.PriorMark
	}
	reviews := map[string]origin{}
	byUnit := map[string][]string{}
	unclassified := map[string]bool{}
	change := func(f *BlockerHistory, ev model.Event, action, actor, evidence string) {
		if details {
			f.History = append(f.History, BlockerChange{ev.ID, ev.At, action, actor, evidence})
		}
	}
	tags := policy.Default().Review.BlockerTags
	for _, ev := range events {
		if ev.Subject.Kind != model.KindUnit {
			continue
		}
		switch ev.Type {
		case model.TypeReviewFinished:
			p, err := model.Decode[model.ReviewFinished](ev)
			if err != nil || p.Level != model.ReviewL1 || p.Overtaken {
				continue
			}
			o := origin{unit: ev.Subject.Name, reviewer: p.Reviewer}
			if ev.Imported() && p.Verdict == model.VerdictBlock {
				unclassified[ev.ID] = true
				var lines strings.Builder
				for _, f := range p.Findings {
					fmt.Fprintf(&lines, "FINDING: %s | %s | %s\n", f.P, f.Where, f.Title)
				}
				seen := map[[2]string]bool{}
				for i, item := range append(reviewparse.ParseFindings(lines.String(), tags, false), p.Items...) {
					if !rules.HasBlockerEvidence(item, tags) {
						continue
					}
					key := [2]string{item.P, item.Where}
					if seen[key] {
						continue
					}
					seen[key] = true
					delete(unclassified, ev.ID)
					id := fmt.Sprintf("%s/imported/%d", ev.ID, i+1)
					f := &BlockerHistory{ID: id, Review: ev.ID, Reviewer: p.Reviewer, Where: item.Where, Title: item.Title, Status: "unknown"}
					findings[id] = f
					if details {
						r.Findings = append(r.Findings, f)
					}
					change(f, ev, "reported", p.Reviewer, item.Trigger)
				}
			}
			if details && (p.Verdict == model.VerdictPass || p.Verdict == model.VerdictBlock) {
				o.marks = make(map[string]model.PriorMark, len(p.Prior))
				for _, mark := range p.Prior {
					o.marks[mark.Finding] = mark
				}
				for id, mark := range o.marks {
					if f := findings[id]; f != nil && f.Status == "open" && mark.Status == model.PriorOpen {
						change(f, ev, "still open", p.Reviewer, mark.Evidence)
					}
				}
			}
			reviews[ev.ID] = o
		case model.TypeFindingRaised:
			p, err := model.Decode[model.FindingRaised](ev)
			if err != nil {
				continue
			}
			o, ok := reviews[p.Review]
			if !ok || o.unit != ev.Subject.Name {
				continue
			}
			delete(unclassified, p.Review)
			if p.Class != model.FindingBlocker || findings[ev.ID] != nil {
				continue
			}
			f := &BlockerHistory{ID: ev.ID, Review: p.Review, Reviewer: o.reviewer, Where: p.Where, Title: p.Title, Status: "open"}
			findings[ev.ID] = f
			byUnit[ev.Subject.Name] = append(byUnit[ev.Subject.Name], ev.ID)
			if details {
				r.Findings = append(r.Findings, f)
			}
			change(f, ev, "raised", o.reviewer, "")
		case model.TypeFindingResolved:
			p, err := model.Decode[model.FindingResolved](ev)
			if f := findings[p.Finding]; err == nil && f != nil && p.Resolution != "" && f.Status != p.Resolution {
				f.Status = p.Resolution
				o := reviews[p.Review]
				change(f, ev, p.Resolution, o.reviewer, o.marks[p.Finding].Evidence)
			}
		case model.TypeFindingReclassified:
			p, err := model.Decode[model.FindingReclassified](ev)
			if f := findings[p.Finding]; err == nil && f != nil && p.Class != "" && f.Status == "open" && p.Class != model.FindingBlocker {
				f.Status = p.Class
				change(f, ev, p.Class, ev.Actor, p.Reason)
			}
		case model.TypeOverrideRecorded:
			p, err := model.Decode[model.OverrideRecorded](ev)
			var verdict judge.Verdict
			if err != nil || p.Gate != string(judge.GateBoard) || json.Unmarshal(p.Verdict, &verdict) != nil {
				continue
			}
			for _, it := range verdict.Items {
				if it.Kind != judge.ItemReview || it.Name != model.ReviewL1 || it.Result == model.PASS {
					continue
				}
				ids := it.Blockers
				// Older verdicts did not snapshot IDs. The log still says
				// exactly which unit findings were open when the owner acted.
				if ids == nil {
					for _, id := range byUnit[ev.Subject.Name] {
						if findings[id].Status == "open" {
							ids = append(ids, id)
						}
					}
				}
				matched := false
				for _, id := range ids {
					f := findings[id]
					if f == nil || reviews[f.Review].unit != ev.Subject.Name {
						continue
					}
					matched, f.Overridden = true, true
					change(f, ev, "override", ev.Actor, p.Reason)
				}
				if !matched && it.Result == model.FAIL {
					r.Totals.UnattributedOverrides++
				}
			}
		}
	}
	r.Totals.ImportedBlocks = len(unclassified)
	r.Totals.Raised = len(findings)
	for _, f := range findings {
		r.Totals.ByStatus[f.Status]++
		if f.Overridden {
			r.Totals.Overridden++
		}
	}
	return r
}

// WithLegacyReports overlays evidence still available in legacy report
// files onto the visible imported records, including previously imported
// ledgers. It only changes the copy used for stats. A legacy review had no
// stable finding IDs that a later resolution could reference.
func WithLegacyReports(events []model.Event, dir, unit string) []model.Event {
	events = Visible(events)
	for i, ev := range events {
		if ev.Type != model.TypeReviewFinished || !ev.Imported() || (unit != "" && ev.Subject.Name != unit) {
			continue
		}
		p, err := model.Decode[model.ReviewFinished](ev)
		if err != nil || p.Level != model.ReviewL1 || p.Verdict != model.VerdictBlock {
			continue
		}
		base, file, _ := reviewReport(ev)
		// State-backed reports can be overwritten before a newer review
		// is saved. Use their saved findings, never the current file.
		if !file || len(p.Items) > 0 {
			continue
		}
		path := filepath.Join(dir, "reviews", base)
		fi, err := os.Stat(path)
		if err != nil || ev.At != model.FormatTime(fi.ModTime()) {
			continue
		}
		rep, err := readReport(path)
		if err != nil || rep.verdict != p.Verdict || len(rep.items) == 0 {
			continue
		}
		p.Items = rep.items
		events[i].Data, _ = json.Marshal(p)
	}
	return events
}
