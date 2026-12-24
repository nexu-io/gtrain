package importer

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
)

// Stats contains review and delivery metrics computed from the event log. A metric the
// log has no data for is nil (null in JSON, "no data" in text).
type Stats struct {
	Events   int     `json:"events"`
	Imported int     `json:"imported"`
	Metrics  Metrics `json:"metrics"`
}

// Metrics are the measurements derived from recorded events.
type Metrics struct {
	// blocking L1 reviews ÷ all L1 reviews.
	L1BlockRate *BlockRate `json:"l1_block_rate"`
	// L1 reviews of a unit before it boarded (review_rounds of
	// each boarding), overall and per train.
	ReviewRounds *Rounds `json:"review_rounds"`
	// blockers resolved as fixed ÷ blockers raised, overall and
	// per reviewer.
	BlockerValidity *Validity      `json:"blocker_validity"`
	BlockerOutcomes *OutcomeTotals `json:"l1_blocker_outcomes,omitempty"`
	// first boarded unit created → train landed, per train.
	TrainCycle map[string]Cycle `json:"train_cycle"`
	// passing train-level checks ÷ all, overall and per train.
	TrainCheckPass *CheckPass `json:"train_check_pass_rate"`
	// units boarded with --fix (after the seal), per train.
	FixesAfterSeal map[string]int `json:"fixes_after_seal"`
	// override.recorded per gate.
	Overrides *Overrides `json:"overrides"`
	// seconds of checks, reviews and runs ÷ landed units
	// (no data until some of them reported a duration).
	Cost *Cost `json:"cost_per_landed_unit"`
}

type BlockRate struct {
	Blocked int     `json:"blocked"`
	Reviews int     `json:"reviews"`
	Rate    float64 `json:"rate"`
}

type Rounds struct {
	RoundStat
	Trains map[string]RoundStat `json:"trains"`
}

type RoundStat struct {
	Units int     `json:"units"`
	Avg   float64 `json:"avg"`
	Max   int     `json:"max"`
}

type Validity struct {
	ValidityStat
	Reviewers map[string]ValidityStat `json:"reviewers"`
}

type ValidityStat struct {
	Fixed  int     `json:"fixed"`
	Raised int     `json:"raised"`
	Rate   float64 `json:"rate"`
}

type Cycle struct {
	FirstUnitCreated string  `json:"first_unit_created"`
	Landed           string  `json:"landed,omitempty"`
	Seconds          float64 `json:"seconds"`
	Open             bool    `json:"open,omitempty"` // not landed: Seconds is the time so far
}

type CheckPass struct {
	PassStat
	Trains map[string]PassStat `json:"trains"`
}

type PassStat struct {
	Passed int     `json:"passed"`
	Total  int     `json:"total"`
	Rate   float64 `json:"rate"`
}

type Overrides struct {
	Total int            `json:"total"`
	Gates map[string]int `json:"gates"`
}

type Cost struct {
	Seconds     float64 `json:"seconds"`
	LandedUnits int     `json:"landed_units"`
	PerUnit     float64 `json:"seconds_per_unit"`
	// Tokens is always null: no event records token use.
	Tokens *int `json:"tokens"`
}

// payload views; only the fields stats reads.
type (
	pReview struct {
		Level    string  `json:"level"`
		Verdict  string  `json:"verdict"`
		Reviewer string  `json:"reviewer"`
		Elapsed  float64 `json:"elapsed"`
	}
	pBoarded struct {
		Train string `json:"train"`
		Entry struct {
			ReviewRounds int  `json:"review_rounds"`
			Fix          bool `json:"fix"`
		} `json:"entry"`
	}
	pCheck struct {
		Level string `json:"level"`
		OK    bool   `json:"ok"`
		Steps []struct {
			Status  string  `json:"status"`
			Elapsed float64 `json:"elapsed"`
		} `json:"steps"`
	}
	pFinding struct {
		Review string `json:"review"`
		Class  string `json:"class"`
	}
	pResolved struct {
		Finding    string `json:"finding"`
		Resolution string `json:"resolution"`
	}
	pGate struct {
		Gate string `json:"gate"`
	}
	pElapsed struct {
		Elapsed float64 `json:"elapsed"`
	}
	pLanded struct {
		Units []string `json:"units"`
	}
)

type boarding struct {
	unit, train string
	at          time.Time
}

// ComputeStats computes the metrics over a flattened log at now, counting
// each review report once (see Replaced).
func ComputeStats(events []model.Event, now time.Time) *Stats {
	events = Visible(events)
	s := &Stats{Events: len(events)}
	m := &s.Metrics
	decode := func(ev model.Event, v any) bool { return json.Unmarshal(ev.Data, v) == nil }

	var reviews, blocked int
	rounds := map[string][]int{}
	fixes := map[string]int{}
	var boardings []boarding
	created := map[string][]time.Time{}
	landed := map[string]time.Time{}
	checks := map[string]*PassStat{}
	reviewer := map[string]string{}
	blockers := map[string]string{} // finding id → review id
	resolution := map[string]string{}
	gates := map[string]int{}
	gatedByGo := false
	var cost float64
	timed := false // some check, review or run reported its duration
	spent := func(sec float64) {
		cost += sec
		timed = timed || sec > 0
	}
	landedUnits := 0

	for _, ev := range events {
		imp := ev.Imported()
		if imp {
			s.Imported++
		}
		at, _ := time.Parse(time.RFC3339Nano, ev.At)
		switch ev.Type {
		case model.TypeReviewFinished:
			var p pReview
			if !decode(ev, &p) {
				continue
			}
			reviewer[ev.ID] = p.Reviewer
			if !imp {
				spent(p.Elapsed)
			}
			if p.Level == model.ReviewL1 {
				reviews++
				if p.Verdict == model.VerdictBlock {
					blocked++
				}
			}
		case model.TypeUnitBoarded:
			var p pBoarded
			if !decode(ev, &p) {
				continue
			}
			rounds[p.Train] = append(rounds[p.Train], p.Entry.ReviewRounds)
			if p.Entry.Fix {
				fixes[p.Train]++
			} else if _, ok := fixes[p.Train]; !ok {
				fixes[p.Train] = 0
			}
			boardings = append(boardings, boarding{ev.Subject.Name, p.Train, at})
			gatedByGo = gatedByGo || !imp
		case model.TypeUnitCreated, model.TypeUnitAdopted:
			created[ev.Subject.Name] = append(created[ev.Subject.Name], at)
		case model.TypeTrainLanded:
			landed[ev.Subject.Name] = at
			var p pLanded
			if !imp && decode(ev, &p) {
				landedUnits += len(p.Units)
			}
		case model.TypeUnitLanded:
			if !imp {
				landedUnits++
			}
		case model.TypeCheckFinished:
			var p pCheck
			if !decode(ev, &p) {
				continue
			}
			if !imp {
				for _, st := range p.Steps {
					if st.Status != model.StepReused && st.Status != model.StepSkipped {
						spent(st.Elapsed)
					}
				}
			}
			if p.Level == model.LevelTrain {
				c := checks[ev.Subject.Name]
				if c == nil {
					c = &PassStat{}
					checks[ev.Subject.Name] = c
				}
				c.Total++
				if p.OK {
					c.Passed++
				}
			}
		case model.TypeUnitRunFinished:
			var p pElapsed
			if !imp && decode(ev, &p) {
				spent(p.Elapsed)
			}
		case model.TypeFindingRaised:
			var p pFinding
			if decode(ev, &p) && p.Class == model.FindingBlocker {
				blockers[ev.ID] = p.Review
			}
		case model.TypeFindingResolved:
			var p pResolved
			if decode(ev, &p) {
				resolution[p.Finding] = p.Resolution
			}
		case model.TypeOverrideRecorded:
			var p pGate
			if decode(ev, &p) {
				gates[p.Gate]++
			}
		case model.TypeTrainDispatched, model.TypePRMerged:
			gatedByGo = gatedByGo || !imp
		}
	}

	if reviews > 0 {
		m.L1BlockRate = &BlockRate{Blocked: blocked, Reviews: reviews, Rate: ratio(blocked, reviews)}
	}
	if len(rounds) > 0 {
		r := &Rounds{Trains: map[string]RoundStat{}}
		var all []int
		for train, rs := range rounds {
			r.Trains[train] = roundStat(rs)
			all = append(all, rs...)
		}
		r.RoundStat = roundStat(all)
		m.ReviewRounds = r
		m.FixesAfterSeal = fixes
	}
	if len(blockers) > 0 {
		v := &Validity{Reviewers: map[string]ValidityStat{}}
		for id, rev := range blockers {
			who := reviewer[rev]
			if who == "" {
				who = "unknown"
			}
			fixed := resolution[id] == "fixed"
			add := func(s *ValidityStat) {
				s.Raised++
				if fixed {
					s.Fixed++
				}
				s.Rate = ratio(s.Fixed, s.Raised)
			}
			add(&v.ValidityStat)
			rs := v.Reviewers[who]
			add(&rs)
			v.Reviewers[who] = rs
		}
		m.BlockerValidity = v
	}
	outcomes := blockerReport(events, "", false).Totals
	if outcomes.Raised > 0 || outcomes.ImportedBlocks > 0 || outcomes.UnattributedOverrides > 0 {
		m.BlockerOutcomes = &outcomes
	}
	m.TrainCycle = cycles(boardings, created, landed, now)
	if len(checks) > 0 {
		c := &CheckPass{Trains: map[string]PassStat{}}
		for train, ps := range checks {
			ps.Rate = ratio(ps.Passed, ps.Total)
			c.Trains[train] = *ps
			c.Passed += ps.Passed
			c.Total += ps.Total
		}
		c.Rate = ratio(c.Passed, c.Total)
		m.TrainCheckPass = c
	}
	if len(gates) > 0 || gatedByGo {
		o := &Overrides{Gates: gates}
		for _, n := range gates {
			o.Total += n
		}
		m.Overrides = o
	}
	if landedUnits > 0 && timed {
		m.Cost = &Cost{Seconds: cost, LandedUnits: landedUnits, PerUnit: cost / float64(landedUnits)}
	}
	return s
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func roundStat(rs []int) RoundStat {
	s := RoundStat{Units: len(rs)}
	sum := 0
	for _, r := range rs {
		sum += r
		if r > s.Max {
			s.Max = r
		}
	}
	if len(rs) > 0 {
		s.Avg = math.Round(float64(sum)/float64(len(rs))*10) / 10
	}
	return s
}

// cycles: for each train with boardings, the earliest creation (of the
// incarnation that boarded) among its units, to its landing or now.
func cycles(boardings []boarding, created map[string][]time.Time, landed map[string]time.Time, now time.Time) map[string]Cycle {
	first := map[string]time.Time{}
	for _, b := range boardings {
		var c time.Time
		for _, t := range created[b.unit] {
			if !t.After(b.at) && t.After(c) {
				c = t
			}
		}
		if c.IsZero() {
			continue
		}
		if f, ok := first[b.train]; !ok || c.Before(f) {
			first[b.train] = c
		}
	}
	if len(first) == 0 {
		return nil
	}
	out := map[string]Cycle{}
	for train, f := range first {
		c := Cycle{FirstUnitCreated: model.FormatTime(f)}
		if l, ok := landed[train]; ok {
			c.Landed, c.Seconds = model.FormatTime(l), l.Sub(f).Seconds()
		} else {
			c.Open, c.Seconds = true, now.Sub(f).Seconds()
		}
		out[train] = c
	}
	return out
}

const noData = "no data"

// Text prints the metrics.
func (s *Stats) Text(w io.Writer) error {
	var b strings.Builder
	m := s.Metrics
	row := func(label, format string, args ...any) {
		fmt.Fprintf(&b, "%-23s: %s\n", label, fmt.Sprintf(format, args...))
	}
	sub := func(name, format string, args ...any) { row("  "+name, format, args...) }
	fmt.Fprintf(&b, "Events                 : %d (%d imported from legacy state)\n", s.Events, s.Imported)

	if r := m.L1BlockRate; r != nil {
		row("L1 block rate", "%s (%d of %d L1 reviews blocked)", pct(r.Rate), r.Blocked, r.Reviews)
	} else {
		row("L1 block rate", noData)
	}
	if r := m.ReviewRounds; r != nil {
		row("L1 rounds per unit", "avg %.1f, max %d over %d boarded units", r.Avg, r.Max, r.Units)
		for _, t := range sortedKeys(r.Trains) {
			rs := r.Trains[t]
			sub(t, "avg %.1f, max %d (%d units)", rs.Avg, rs.Max, rs.Units)
		}
	} else {
		row("L1 rounds per unit", noData)
	}
	if v := m.BlockerValidity; v != nil {
		row("Blocker validity", "%s (%d of %d blockers resolved as fixed)", pct(v.Rate), v.Fixed, v.Raised)
		for _, who := range sortedKeys(v.Reviewers) {
			rs := v.Reviewers[who]
			sub(who, "%s (%d of %d)", pct(rs.Rate), rs.Fixed, rs.Raised)
		}
	} else {
		row("Blocker validity", noData)
	}
	if o := m.BlockerOutcomes; o != nil {
		row("L1 blocker outcomes", "%s (stats --unit UNIT for history)", o)
	}
	if len(m.TrainCycle) > 0 {
		row("Train cycle", "first unit created to train landed")
		for _, t := range sortedKeys(m.TrainCycle) {
			c := m.TrainCycle[t]
			if c.Open {
				sub(t, "not landed, %s so far (first unit created %s)", hm(c.Seconds), model.PyTime(c.FirstUnitCreated))
			} else {
				sub(t, "%s (first unit created %s, landed %s)", hm(c.Seconds), model.PyTime(c.FirstUnitCreated), model.PyTime(c.Landed))
			}
		}
	} else {
		row("Train cycle", noData)
	}
	if c := m.TrainCheckPass; c != nil {
		row("Train check pass rate", "%s (%d of %d)", pct(c.Rate), c.Passed, c.Total)
		for _, t := range sortedKeys(c.Trains) {
			ps := c.Trains[t]
			sub(t, "%d of %d", ps.Passed, ps.Total)
		}
	} else {
		row("Train check pass rate", noData)
	}
	if len(m.FixesAfterSeal) > 0 {
		row("Fixes after seal", "units boarded with --fix")
		for _, t := range sortedKeys(m.FixesAfterSeal) {
			sub(t, "%d", m.FixesAfterSeal[t])
		}
	} else {
		row("Fixes after seal", noData)
	}
	if o := m.Overrides; o != nil {
		row("Overrides", "%d", o.Total)
		for _, g := range sortedKeys(o.Gates) {
			sub(g, "%d", o.Gates[g])
		}
	} else {
		row("Overrides", noData)
	}
	if c := m.Cost; c != nil {
		row("Cost per landed unit", "%.0fs of checks, reviews and runs (%.0fs over %d units); tokens: %s", c.PerUnit, c.Seconds, c.LandedUnits, noData)
	} else {
		row("Cost per landed unit", noData)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func pct(r float64) string { return fmt.Sprintf("%.0f%%", math.Round(r*100)) }

func hm(sec float64) string {
	d := time.Duration(sec * float64(time.Second)).Round(time.Minute)
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}
