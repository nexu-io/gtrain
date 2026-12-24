package importer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
)

const goActor = "agent:codex-0000cccc"

// ev builds a log event with a raw JSON payload.
func ev(seq int64, id, at, actor, typ string, subj model.Subject, data string) model.Event {
	return model.Event{ID: id, Seq: seq, At: at, Actor: actor, Type: typ, Subject: subj, Data: []byte(data)}
}

func TestStatsWithoutDataSaysSo(t *testing.T) {
	var b strings.Builder
	if err := ComputeStats(nil, fixtureNow).Text(&b); err != nil {
		t.Fatal(err)
	}
	want := `Events                 : 0 (0 imported from legacy state)
L1 block rate          : no data
L1 rounds per unit     : no data
Blocker validity       : no data
Train cycle            : no data
Train check pass rate  : no data
Fixes after seal       : no data
Overrides              : no data
Cost per landed unit   : no data
`
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

// Imported history answers the review, rounds, cycle and fix metrics; it
// cannot answer blocker validity, train checks, overrides or cost.
func TestStatsFromImportedHistory(t *testing.T) {
	imp := model.ActorImport
	u, tr := model.UnitSubject, model.TrainSubject
	events := []model.Event{
		ev(1, "a", "2026-01-02T08:00:00Z", imp, model.TypeTrainStarted, tr("train/0.2.1"), `{"imported":true}`),
		ev(2, "b", "2026-01-02T08:20:00Z", imp, model.TypeUnitCreated, u("seed-fix"), `{"imported":true}`),
		ev(3, "c", "2026-01-02T08:30:00Z", imp, model.TypeReviewFinished, u("seed-fix"), `{"level":"L1","verdict":"block"}`),
		ev(4, "d", "2026-01-02T08:40:00Z", imp, model.TypeReviewFinished, u("seed-fix"), `{"level":"L1","verdict":"block"}`),
		ev(5, "e", "2026-01-02T08:50:00Z", imp, model.TypeReviewFinished, u("seed-fix"), `{"level":"L1","verdict":"pass"}`),
		ev(6, "f", "2026-01-02T08:55:00Z", imp, model.TypeReviewFinished, tr("train/0.2.1"), `{"level":"L2","verdict":"block"}`),
		ev(7, "g", "2026-01-02T09:00:00Z", imp, model.TypeUnitBoarded, u("seed-fix"), `{"train":"train/0.2.1","entry":{"review_rounds":3,"fix":false}}`),
		ev(8, "h", "2026-01-02T09:30:00Z", imp, model.TypeUnitCreated, u("hotfix"), `{}`),
		ev(9, "i", "2026-01-02T09:40:00Z", imp, model.TypeUnitBoarded, u("hotfix"), `{"train":"train/0.2.1","entry":{"review_rounds":1,"fix":true}}`),
		ev(10, "j", "2026-01-02T20:00:00Z", imp, model.TypeTrainLanded, tr("train/0.2.1"), `{"units":["seed-fix","hotfix"]}`),
		// A unit re-spawned after boarding: the boarded incarnation counts.
		ev(11, "k", "2026-01-03T09:00:00Z", imp, model.TypeUnitCreated, u("seed-fix"), `{}`),
		ev(12, "l", "2026-01-03T10:00:00Z", imp, model.TypeUnitBoarded, u("seed-fix"), `{"train":"train/0.2.2","entry":{"review_rounds":0}}`),
	}
	s := ComputeStats(events, mustTime(t, "2026-01-03T12:30:00Z"))
	var b strings.Builder
	if err := s.Text(&b); err != nil {
		t.Fatal(err)
	}
	want := `Events                 : 12 (12 imported from legacy state)
L1 block rate          : 67% (2 of 3 L1 reviews blocked)
L1 rounds per unit     : avg 1.3, max 3 over 3 boarded units
  train/0.2.1          : avg 2.0, max 3 (2 units)
  train/0.2.2          : avg 0.0, max 0 (1 units)
Blocker validity       : no data
L1 blocker outcomes    : 0 raised, 0 overridden while open, 2 imported block reviews without classified findings (stats --unit UNIT for history)
Train cycle            : first unit created to train landed
  train/0.2.1          : 11h40m (first unit created 2026-01-02T08:20:00Z, landed 2026-01-02T20:00:00Z)
  train/0.2.2          : not landed, 3h30m so far (first unit created 2026-01-03T09:00:00Z)
Train check pass rate  : no data
Fixes after seal       : units boarded with --fix
  train/0.2.1          : 1
  train/0.2.2          : 0
Overrides              : no data
Cost per landed unit   : no data
`
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestStatsFromGoEvents(t *testing.T) {
	u, tr := model.UnitSubject, model.TrainSubject
	at := "2026-02-01T10:00:00Z"
	events := []model.Event{
		ev(1, "r1", at, goActor, model.TypeReviewFinished, u("a"), `{"level":"L1","verdict":"block","reviewer":"codex:gpt-example","elapsed":100}`),
		ev(2, "r2", at, goActor, model.TypeReviewFinished, u("b"), `{"level":"L1","verdict":"block","reviewer":"claude:opus","elapsed":20}`),
		ev(3, "f1", at, goActor, model.TypeFindingRaised, u("a"), `{"review":"r1","class":"blocker"}`),
		ev(4, "f2", at, goActor, model.TypeFindingRaised, u("a"), `{"review":"r1","class":"blocker"}`),
		ev(5, "f3", at, goActor, model.TypeFindingRaised, u("b"), `{"review":"r2","class":"blocker"}`),
		ev(6, "f4", at, goActor, model.TypeFindingRaised, u("b"), `{"review":"r2","class":"advisory"}`),
		ev(7, "x1", at, goActor, model.TypeFindingResolved, u("a"), `{"finding":"f1","resolution":"fixed"}`),
		ev(8, "x2", at, goActor, model.TypeFindingResolved, u("a"), `{"finding":"f2","resolution":"rejected"}`),
		ev(9, "x3", at, goActor, model.TypeFindingResolved, u("b"), `{"finding":"f3","resolution":"fixed"}`),
		ev(10, "c1", at, goActor, model.TypeCheckFinished, tr("train/0.3.0"),
			`{"level":"train","ok":false,"steps":[{"status":"failed","elapsed":30},{"status":"reused","elapsed":999}]}`),
		ev(11, "c2", at, goActor, model.TypeCheckFinished, tr("train/0.3.0"), `{"level":"train","ok":true,"steps":[{"status":"passed","elapsed":40}]}`),
		ev(12, "c3", at, goActor, model.TypeCheckFinished, u("a"), `{"level":"unit","ok":true,"steps":[{"status":"skipped","elapsed":7},{"status":"passed","elapsed":10}]}`),
		ev(13, "run", at, goActor, model.TypeUnitRunFinished, u("a"), `{"elapsed":50}`),
		ev(14, "d", at, goActor, model.TypeTrainDispatched, tr("train/0.3.0"), `{}`),
		ev(15, "l", at, goActor, model.TypeTrainLanded, tr("train/0.3.0"), `{"units":["a","b"]}`),
	}
	m := ComputeStats(events, fixtureNow).Metrics
	if r := m.L1BlockRate; r == nil || r.Blocked != 2 || r.Reviews != 2 {
		t.Errorf("block rate %+v", r)
	}
	v := m.BlockerValidity
	if v == nil || v.Fixed != 2 || v.Raised != 3 {
		t.Fatalf("blocker validity %+v", v)
	}
	if a, b := v.Reviewers["codex:gpt-example"], v.Reviewers["claude:opus"]; a.Fixed != 1 || a.Raised != 2 || b.Fixed != 1 || b.Raised != 1 {
		t.Errorf("per reviewer %+v", v.Reviewers)
	}
	if c := m.TrainCheckPass; c == nil || c.Passed != 1 || c.Total != 2 || c.Trains["train/0.3.0"].Total != 2 {
		t.Errorf("train checks %+v", c)
	}
	// Dispatched by Go with no override: zero overrides, not "no data".
	if o := m.Overrides; o == nil || o.Total != 0 {
		t.Errorf("overrides %+v", o)
	}
	// 100+20 review + 30+40+10 checks (reused/skipped steps cost nothing) + 50 run.
	if c := m.Cost; c == nil || c.Seconds != 250 || c.LandedUnits != 2 || c.PerUnit != 125 || c.Tokens != nil {
		t.Errorf("cost %+v", c)
	}

	// Landings without any reported duration: no cost data.
	untimed := []model.Event{ev(1, "l", at, goActor, model.TypeTrainLanded, tr("train/0.3.0"), `{"units":["a"]}`),
		ev(2, "c", at, goActor, model.TypeCheckFinished, tr("train/0.3.0"), `{"level":"train","ok":true,"steps":[]}`)}
	if c := ComputeStats(untimed, fixtureNow).Metrics.Cost; c != nil {
		t.Errorf("cost without durations: %+v", c)
	}

	events = append(events,
		ev(16, "o1", at, goActor, model.TypeOverrideRecorded, tr("train/0.3.0"), `{"gate":"coupling"}`),
		ev(17, "o2", at, goActor, model.TypeOverrideRecorded, u("a"), `{"gate":"l1"}`),
		ev(18, "o3", at, goActor, model.TypeOverrideRecorded, u("b"), `{"gate":"l1"}`),
	)
	if o := ComputeStats(events, fixtureNow).Metrics.Overrides; o == nil || o.Total != 3 || o.Gates["l1"] != 2 || o.Gates["coupling"] != 1 {
		t.Errorf("overrides %+v", o)
	}
}

func TestLogFilterAndLine(t *testing.T) {
	u, tr := model.UnitSubject, model.TrainSubject
	events := []model.Event{
		ev(1, "1", "2026-01-02T08:00:00Z", model.ActorImport, model.TypeTrainStarted, tr("train/0.2.1"), `{"imported":true,"base":"origin/main"}`),
		ev(2, "2", "2026-01-02T08:30:00Z", model.ActorImport, model.TypeReviewFinished, u("rose"),
			`{"imported":true,"level":"L1","round":2,"sha":"`+sha5+`","verdict":"block","reviewer":"codex:gpt-example",`+
				`"summary":"rose   lacks\nthe schema","report_path":"/x/reviews/L1-rose-r2-5555555555.md","findings":[]}`),
		ev(3, "3", "2026-01-02T09:00:00Z", goActor, model.TypeUnitBoarded, u("rose"), `{"train":"train/0.2.1","entry":{"review_rounds":2,"fix":false}}`),
		ev(4, "4", "2026-01-03T09:00:00Z", goActor, model.TypeReviewFinished, u("herb"), `{"level":"L1","verdict":"pass"}`),
		ev(5, "5", "2026-01-03T10:00:00Z", goActor, model.TypeCheckFinished, tr("train/0.2.2"), `{"level":"train","ok":true}`),
	}
	ids := func(f Filter) string {
		var out []string
		for _, e := range f.Select(events) {
			out = append(out, e.ID)
		}
		return strings.Join(out, ",")
	}
	day := func(s string, end bool) time.Time {
		v, err := ParseTime(s, end)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, tc := range []struct {
		name string
		f    Filter
		want string
	}{
		{"all", Filter{}, "1,2,3,4,5"},
		{"domain", Filter{Types: []string{"review"}}, "2,4"},
		{"exact type", Filter{Types: []string{"check.finished", "train.started"}}, "1,5"},
		{"no prefix match", Filter{Types: []string{"rev"}}, ""},
		{"unit", Filter{Units: []string{"rose"}}, "2,3"},
		{"train subject and payload", Filter{Train: "0.2.1"}, "1,3"},
		{"actor", Filter{Actor: model.ActorImport}, "1,2"},
		{"since date", Filter{Since: day("2026-01-03", false)}, "4,5"},
		{"until end of day", Filter{Until: day("2026-01-02", true)}, "1,2,3"},
		{"until instant", Filter{Until: day("2026-01-02T08:30:00Z", true)}, "1,2"},
		{"limit keeps the last", Filter{Types: []string{"review"}, Limit: 1}, "4"},
	} {
		if got := ids(tc.f); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if _, err := ParseTime("yesterday", false); err == nil {
		t.Error("bad time accepted")
	}

	for i, want := range []string{
		`     1 2026-01-02T08:00:00Z import:python train.started train:train/0.2.1`,
		`     2 2026-01-02T08:30:00Z import:python review.finished unit:rose level=L1 verdict=block round=2 sha=5555555555 reviewer=codex:gpt-example summary="rose lacks the schema" report_path=L1-rose-r2-5555555555.md`,
		`     3 2026-01-02T09:00:00Z agent:codex-0000cccc unit.boarded unit:rose train=train/0.2.1 entry.review_rounds=2 entry.fix=false`,
	} {
		if got := Line(events[i]); got != want {
			t.Errorf("line %d:\n got %s\nwant %s", i+1, got, want)
		}
	}
}

func TestL1BlockerOutcomesFollowDurableFindingIDs(t *testing.T) {
	var events []model.Event
	add := func(id, typ, data string) {
		events = append(events, ev(int64(len(events)+1), id, "2026-01-02T08:20:00Z", goActor, typ, model.UnitSubject("u"), data))
	}
	add("r1", model.TypeReviewFinished, `{"level":"L1","verdict":"block","reviewer":"one","report_path":"r1.md"}`)
	for _, id := range []string{"f1", "f2", "f3", "f4", "f5", "f6"} {
		add(id, model.TypeFindingRaised, `{"review":"r1","class":"blocker","title":"`+id+`","where":"a.go:3"}`)
	}
	add("r2", model.TypeReviewFinished, `{"level":"L1","verdict":"block","reviewer":"two","prior":[{"finding":"f1","status":"fixed","evidence":"code changed"},{"finding":"f2","status":"open"},{"finding":"f2","status":"open"}]}`)
	add("fixed", model.TypeFindingResolved, `{"finding":"f1","review":"r2","resolution":"fixed"}`)
	add("refuted", model.TypeFindingResolved, `{"finding":"f3","resolution":"refuted"}`)
	add("reclass", model.TypeFindingReclassified, `{"finding":"f4","class":"followup"}`)
	add("pass", model.TypeFindingResolved, `{"finding":"f5","resolution":"passed"}`)
	add("check-only", model.TypeOverrideRecorded, `{"gate":"board","verdict":{"items":[{"kind":"check","result":"FAIL"},{"kind":"review","name":"L1","result":"PASS"}]}}`)
	add("legacy", model.TypeOverrideRecorded, `{"gate":"board","reason":"owner judged impact","verdict":{"items":[{"kind":"review","name":"L1","result":"FAIL","log":"r1.md","note":"2 open blocker(s): f2 (a.go:3)"}]}}`)
	add("again", model.TypeOverrideRecorded, `{"gate":"board","verdict":{"items":[{"kind":"review","name":"L1","result":"FAIL","blockers":["f6"]}]}}`)
	add("withdrawn", model.TypeFindingResolved, `{"finding":"f6","resolution":"withdrawn"}`)
	add("no-ids", model.TypeOverrideRecorded, `{"gate":"board","verdict":{"items":[{"kind":"review","name":"L1","result":"FAIL","log":"absent.md","note":"blocked (model)"}]}}`)
	events[len(events)-1].Subject = model.UnitSubject("other")
	add("unrelated", model.TypeReviewFinished, `{"level":"L2","verdict":"block"}`)
	add("ignore", model.TypeFindingRaised, `{"review":"unrelated","class":"blocker"}`)
	r := UnitBlockers(events, "u")
	if r.Totals.Raised != 6 || r.Totals.Overridden != 2 || r.Totals.UnattributedOverrides != 0 {
		t.Fatalf("totals %+v", r.Totals)
	}
	for _, status := range []string{"fixed", "refuted", "open", "passed", "withdrawn", "followup"} {
		if r.Totals.ByStatus[status] != 1 {
			t.Fatalf("status %s: %+v", status, r.Totals)
		}
	}
	f1, f2, f6 := r.Findings[0], r.Findings[1], r.Findings[5]
	if f1.Overridden || len(f1.History) != 2 || f1.History[1].Evidence != "code changed" || f1.History[1].Actor != "two" {
		t.Fatalf("fixed %+v", f1)
	}
	if !f2.Overridden || len(f2.History) != 3 || f2.History[2].Evidence != "owner judged impact" {
		t.Fatalf("open %+v", f2)
	}
	if !f6.Overridden || len(f6.History) != 4 || f6.Status != "withdrawn" {
		t.Fatalf("overridden then withdrawn %+v", f6)
	}
	if o := ComputeStats(events, fixtureNow).Metrics.BlockerOutcomes; o == nil || o.Overridden != 2 || o.ByStatus["fixed"] != 1 {
		t.Fatalf("global outcomes %+v", o)
	}
	var text strings.Builder
	if err := r.Text(&text); err != nil || !strings.Contains(text.String(), "owner judged impact") {
		t.Fatalf("unit text %s (%v)", text.String(), err)
	}
}

func TestLegacyReportAndStateEvidenceCountOnce(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "reviews", "L1-legacy-r1-aaaaaaaaaa.md")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	title := "historical crash | category=crash | trigger=empty input | repro=false | real-path=yes"
	if err := os.WriteFile(path, []byte("FINDING: P1 | a.go:1 | "+title+"\nVERDICT: BLOCK\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                string
		fromState, fromFile bool
	}{{"both", true, true}, {"file only", false, true}, {"state only", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			payload := model.ReviewFinished{Level: model.ReviewL1, Verdict: model.VerdictBlock, SHA: "aaaaaaaaaa"}
			if tc.fromState {
				payload.Findings = []model.ReviewFinding{{P: "P1", Where: "a.go:1", Title: title}}
			}
			if tc.fromFile {
				payload.ReportPath = path
			}
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			events := []model.Event{ev(1, "legacy-review", "2026-01-02T08:20:00Z", model.ActorImport, model.TypeReviewFinished, model.UnitSubject("legacy"), string(b))}
			if !tc.fromState {
				fi, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				events[0].At = model.FormatTime(fi.ModTime())
				events[0].ID = historyID(fi.ModTime(), fileKey(filepath.Base(path)))
			}
			r := UnitBlockers(WithLegacyReports(events, d, "legacy"), "legacy")
			if r.Totals.Raised != 1 || r.Totals.ImportedBlocks != 0 || len(r.Findings) != 1 || r.Findings[0].Title != "historical crash" || r.Findings[0].Status != "unknown" {
				t.Fatalf("report %+v", r)
			}
		})
	}
}

func TestOldBoardOverrideOfCarriedBlocker(t *testing.T) {
	var events []model.Event
	add := func(id, typ, data string) {
		events = append(events, ev(int64(len(events)+1), id, "2026-01-02T08:20:00Z", goActor, typ, model.UnitSubject("legacy-carry"), data))
	}
	add("one", model.TypeReviewFinished, `{"level":"L1","verdict":"block","report_path":"r1.md"}`)
	add("f", model.TypeFindingRaised, `{"review":"one","class":"blocker","title":"carry"}`)
	add("two", model.TypeReviewFinished, `{"level":"L1","verdict":"block","report_path":"r2.md"}`)
	add("respawn", model.TypeUnitCreated, `{}`)
	add("unknown", model.TypeOverrideRecorded, `{"gate":"board","verdict":{"items":[{"kind":"review","name":"L1","result":"UNKNOWN","note":"last verdict bound to old tree"}]}}`)
	add("old", model.TypeOverrideRecorded, `{"gate":"board","verdict":{"items":[{"kind":"review","name":"L1","result":"FAIL","log":"r2.md","note":"blocked (opus)"}]}}`)
	r := UnitBlockers(events, "legacy-carry")
	if r.Totals.Overridden != 1 || r.Totals.UnattributedOverrides != 0 || len(r.Findings[0].History) != 3 {
		t.Fatalf("legacy override %+v", r)
	}
}

func TestSharedLegacyReportDoesNotDuplicateFinding(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "reviews", "L1-legacy-r1-aaaaaaaaaa.md")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	title := "historical crash | category=crash | trigger=empty input | repro=false | real-path=yes"
	if err := os.WriteFile(path, []byte("FINDING: P1 | b.go:2 | "+title+"\nVERDICT: BLOCK\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var events []model.Event
	for i, where := range []string{"a.go:1", "b.go:2"} {
		p := model.ReviewFinished{Level: model.ReviewL1, Verdict: model.VerdictBlock, SHA: "aaaaaaaaaa", Round: i + 1, ReportPath: path, Findings: []model.ReviewFinding{{P: "P1", Where: where, Title: title}}}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev(int64(i+1), where, "2026-01-02T08:20:00Z", model.ActorImport, model.TypeReviewFinished, model.UnitSubject("legacy"), string(b)))
	}
	first := UnitBlockers(WithLegacyReports(events[:1], d, "legacy"), "legacy")
	if len(first.Findings) != 1 || first.Findings[0].Where != "a.go:1" {
		t.Fatalf("overwritten report misattributed: %+v", first)
	}
	r := UnitBlockers(WithLegacyReports(events, d, "legacy"), "legacy")
	if r.Totals.Raised != 2 || r.Findings[0].Where != "a.go:1" || r.Findings[1].Where != "b.go:2" {
		t.Fatalf("duplicate report attachment %+v", r)
	}
}
