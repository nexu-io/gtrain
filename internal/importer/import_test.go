package importer

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
)

func mustSync(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	warnings, err := Sync(l)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) > 0 {
		t.Fatalf("warnings: %v", warnings)
	}
}

func readLog(t *testing.T, l *ledger.Ledger) []model.Event {
	t.Helper()
	events, err := l.Read()
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// since returns the root events after the first n.
func since(events []model.Event, n int) []model.Event { return events[n:] }

func TestSyncImportsStateAndHistory(t *testing.T) {
	l, _ := newFixture(t)
	mustSync(t, l)
	events := readLog(t, l)

	got := countTypes(events)
	want := map[string]int{
		model.TypeImportRecord: 6, // 2 trains, 3 units, the repo
		model.TypeImportSynced: 1,
		model.TypeTrainStarted: 2,
		model.TypeTrainSealed:  1,
		model.TypeTrainLanded:  1,
		model.TypeUnitBoarded:  1,
		model.TypeUnitCreated:  3,
		// state entries plus the unreferenced files old enough to import
		model.TypeReviewFinished + "/" + model.ReviewL1: fixtureL1Entries + fixtureL1Orphans,
		model.TypeReviewFinished + "/" + model.ReviewL2: 1,
	}
	want[model.TypeReviewFinished] = want[model.TypeReviewFinished+"/"+model.ReviewL1] + want[model.TypeReviewFinished+"/"+model.ReviewL2]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("imported events:\n got %v\nwant %v", got, want)
	}
	for _, ev := range Flatten(events) {
		if ev.Actor != model.ActorImport || ev.Rules != 0 || len(ev.Derived) != 0 {
			t.Fatalf("not an import event: %+v", ev)
		}
	}

	// The erased reviews of the re-spawned unit and the vanished unit are in
	// the log with what their files say.
	files := map[string]model.ReviewFinished{}
	for _, ev := range events {
		if ev.Type != model.TypeReviewFinished {
			continue
		}
		p, err := model.Decode[model.ReviewFinished](ev)
		if err != nil {
			t.Fatal(err)
		}
		files[ev.Subject.Name+"/"+filepath.Base(p.ReportPath)] = p
	}
	for key, want := range map[string]struct {
		verdict, reviewer, summary string
		round                      int
	}{
		"herb/L1-herb-r1-aaaaaaaaaa.md": {"block", "", "herb list omits basil", 1},
		"herb/L1-herb-r2-bbbbbbbbbb.md": {"pass", "opus", "fine now", 2},
		"gone/L1-gone-cccccccccc.md":    {"incomplete", "", "Review completed", 0},
	} {
		p, ok := files[key]
		if !ok {
			t.Fatalf("review %s not imported; have %v", key, sortedKeys(files))
		}
		if p.Verdict != want.verdict || p.Reviewer != want.reviewer || p.Summary != want.summary || p.Round != want.round {
			t.Errorf("%s: got %+v", key, p)
		}
	}
	if _, ok := files["garden-labels/L1-garden-labels-r2-dddddddddd.md"]; !ok {
		t.Error("a report not yet in legacy state is not in the log")
	}

	st, err := Load(l)
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveTrain != "train/0.2.2" {
		t.Errorf("active_train = %q", st.ActiveTrain)
	}
	for _, name := range []string{"train/0.2.1", "train/0.2.2"} {
		if tr := st.Trains[name]; tr == nil || tr.Owner != state.OwnerPython || tr.Raw == nil {
			t.Errorf("train %s not imported as legacy-managed: %+v", name, tr)
		}
	}
	for _, name := range []string{"seed-fix", "garden-labels", "herb"} {
		if u := st.Units[name]; u == nil || u.Owner != state.OwnerPython || u.Raw == nil {
			t.Errorf("unit %s not imported as legacy-managed: %+v", name, u)
		}
	}
	if n := len(st.Units["seed-fix"].ReviewHistory); n != 3 {
		t.Errorf("seed-fix review_history has %d entries", n)
	}
}

func TestSyncIsIncremental(t *testing.T) {
	l, st := newFixture(t)
	dir := l.Dir
	mustSync(t, l)
	n := len(readLog(t, l))

	// Nothing changed: nothing appended.
	mustSync(t, l)
	if got := len(readLog(t, l)); got != n {
		t.Fatalf("unchanged source appended %d events", got-n)
	}

	// Only the mtime moved: a new cursor, no records, no history.
	later := fixtureNow.Add(time.Second)
	if err := os.Chtimes(filepath.Join(dir, "state.json"), later, later); err != nil {
		t.Fatal(err)
	}
	mustSync(t, l)
	added := since(readLog(t, l), n)
	if c := countTypes(added); len(added) != 1 || c[model.TypeImportSynced] != 1 {
		t.Fatalf("mtime-only change appended %v", c)
	}
	n += len(added)

	// The legacy writer records a second review of garden-labels.
	rose := st["units"].(obj)["garden-labels"].(obj)
	r2 := review(dir, "garden-labels", 2, sha6, "pass", "2026-01-02T12:30:00Z")
	rose["review_history"] = append(rose["review_history"].([]any), r2)
	rose["review"] = r2
	writeState(t, dir, st)
	mustSync(t, l)
	added = since(readLog(t, l), n)
	c := countTypes(added)
	if c[model.TypeImportRecord] != 1 || c[model.TypeReviewFinished] != 1 || c[model.TypeImportSynced] != 1 || len(added) != 3 {
		t.Fatalf("one changed unit appended %v", c)
	}
	if added[0].Subject.Name != "garden-labels" {
		t.Fatalf("review of %s", added[0].Subject)
	}
	n += len(added)

	// The legacy writer re-spawns garden-labels: its review_history is erased, but the
	// reviews stay in the log and their files are not imported again.
	rose["created_at"] = "2026-01-03T10:00:00Z"
	rose["review_history"], rose["review"] = []any{}, nil
	writeState(t, dir, st)
	mustSync(t, l)
	added = since(readLog(t, l), n)
	c = countTypes(added)
	if c[model.TypeUnitCreated] != 1 || c[model.TypeImportRecord] != 1 || c[model.TypeReviewFinished] != 0 {
		t.Fatalf("re-spawn appended %v", c)
	}
	n += len(added)

	// The L1 count includes entries ever recorded plus files
	// no entry names.
	if got := visibleL1(t, l); len(got) != fixtureL1Entries+1+fixtureL1Orphans {
		t.Fatalf("L1 reviews = %d", len(got))
	}

	// The legacy writer records the review whose file was imported: one review, now
	// with what the state entry says.
	recent := filepath.Join(dir, "reviews", "L1-garden-labels-r2-dddddddddd.md")
	late := review(dir, "garden-labels", 2, "dddddddddd"+sha6[10:], "pass", "2026-11-12T12:00:05Z")
	late["report_path"] = recent
	rose["review_history"], rose["review"] = []any{late}, late
	writeState(t, dir, st)
	before := visibleL1(t, l)
	mustSync(t, l)
	after := visibleL1(t, l)
	if len(after) != len(before) {
		t.Fatalf("a late-recorded review counts twice: %d → %d", len(before), len(after))
	}
	if p := after["garden-labels/L1-garden-labels-r2-dddddddddd.md"]; len(p.Findings) != 1 || p.Reviewer != "codex:gpt-example" {
		t.Fatalf("the recorded review does not replace the file's: %+v", p)
	}

	// A new run rewrites a report no entry names: still one review, the
	// latest version.
	gone := filepath.Join(dir, "reviews", "L1-gone-cccccccccc.md")
	if err := os.WriteFile(gone, []byte("all good\n\nVERDICT: PASS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustSync(t, l)
	after = visibleL1(t, l)
	if len(after) != len(before) || after["gone/L1-gone-cccccccccc.md"].Verdict != "pass" {
		t.Fatalf("a rewritten report: %d → %d, %+v", len(before), len(after), after["gone/L1-gone-cccccccccc.md"])
	}
	n = len(readLog(t, l))
	mustSync(t, l)
	if got := len(readLog(t, l)); got != n {
		t.Fatalf("an unchanged source appended %d events", got-n)
	}

	// A report rewritten and then recorded: the recorded review only.
	herb := st["units"].(obj)["herb"].(obj)
	g := review(dir, "herb", 1, "aaaaaaaaaa"+sha6[10:], "pass", "2026-11-12T12:10:00Z")
	g["report_path"] = filepath.Join(dir, "reviews", "L1-herb-r1-aaaaaaaaaa.md")
	if err := os.WriteFile(filepath.Join(dir, "reviews", "L1-herb-r1-aaaaaaaaaa.md"), []byte("VERDICT: PASS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustSync(t, l)
	herb["review_history"], herb["review"] = []any{g}, g
	writeState(t, dir, st)
	mustSync(t, l)
	after = visibleL1(t, l)
	if p := after["herb/L1-herb-r1-aaaaaaaaaa.md"]; len(after) != len(before) || p.Summary != "round pass" {
		t.Fatalf("rewritten then recorded: %d → %d, %+v", len(before), len(after), p)
	}
}

// visibleL1 is the L1 reviews log and stats count, by unit/report file.
func visibleL1(t *testing.T, l *ledger.Ledger) map[string]model.ReviewFinished {
	t.Helper()
	events, _, err := Events(l, fixtureNow)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.ReviewFinished{}
	n := 0
	for _, ev := range Visible(Flatten(events)) {
		if ev.Type != model.TypeReviewFinished {
			continue
		}
		p, err := model.Decode[model.ReviewFinished](ev)
		if err != nil {
			t.Fatal(err)
		}
		if p.Level == model.ReviewL1 {
			n++
			out[ev.Subject.Name+"/"+filepath.Base(p.ReportPath)] = p
		}
	}
	if n != len(out) {
		t.Fatalf("%d L1 reviews name %d reports", n, len(out))
	}
	if got := ComputeStats(Flatten(events), fixtureNow).Metrics.L1BlockRate; got == nil || got.Reviews != n {
		t.Fatalf("stats count %+v, log %d", got, n)
	}
	return out
}

func TestSyncLeavesGoOwnedRecordsAlone(t *testing.T) {
	l, st := newFixture(t)
	mustSync(t, l)

	ev := model.MustNew(model.UnitSubject("herb"), model.UnitCreated{
		Branch: "unit/herb", Worktree: "/w/herb", ForkPoint: sha3, TargetTrain: "train/0.2.2", Spec: "go herb",
	})
	ev.Actor = "agent:codex-0000cccc"
	if _, err := rules.Commit(l, ev, nil); err != nil {
		t.Fatal(err)
	}
	n := len(readLog(t, l))

	st["units"].(obj)["herb"].(obj)["spec"] = "python edit"
	writeState(t, l.Dir, st)
	mustSync(t, l)
	for _, ev := range since(readLog(t, l), n) {
		if ev.Type == model.TypeImportRecord && ev.Subject.Name == "herb" {
			t.Fatal("re-import overwrote a unit Go owns")
		}
	}
	cur, err := Load(l)
	if err != nil {
		t.Fatal(err)
	}
	if u := cur.Units["herb"]; u.Owner != state.OwnerGo || u.Spec != "go herb" {
		t.Fatalf("herb = %+v", u)
	}
}

func TestSyncWarnsAboutWhatItSkips(t *testing.T) {
	l, st := newFixture(t)
	st["units"].(obj)["broken"] = "not a record"
	st["units"].(obj)["herb"].(obj)["review_history"] = []any{review(l.Dir, "herb", 1, sha3, "pass", "yesterday")}
	writeState(t, l.Dir, st)
	warnings, err := Sync(l)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(warnings, "\n")
	for _, want := range []string{`state.json units["broken"] skipped`, `unit:herb: review.finished skipped: bad time "yesterday"`} {
		if !strings.Contains(got, want) {
			t.Errorf("warnings lack %q:\n%s", want, got)
		}
	}
}

// dirState lists every file under dir with size and mtime.
func dirState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		out[p] = fmt.Sprintf("%s %s %d", fi.Mode(), fi.ModTime(), fi.Size())
		if fi.IsDir() {
			out[p] = fmt.Sprintf("%s %s", fi.Mode(), fi.ModTime())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReadOnlyViewsWriteNothingAndMatchTheImport(t *testing.T) {
	l, _ := newFixture(t)
	before := dirState(t, l.Dir)

	cur, warnings, err := Current(l, fixtureNow)
	if err != nil || len(warnings) > 0 {
		t.Fatal(err, warnings)
	}
	events, warnings, err := Events(l, fixtureNow)
	if err != nil || len(warnings) > 0 {
		t.Fatal(err, warnings)
	}
	if after := dirState(t, l.Dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("read-only views changed the state dir:\nbefore %v\nafter  %v", before, after)
	}

	mustSync(t, l)
	logged := readLog(t, l)
	if len(events) != len(logged) {
		t.Fatalf("Events listed %d events, the import appended %d", len(events), len(logged))
	}
	for i := range logged {
		a, b := events[i], logged[i]
		if a.Type != b.Type || a.Seq != b.Seq || a.Subject != b.Subject || (b.Type != model.TypeImportRecord && b.Type != model.TypeImportSynced && a.ID != b.ID) {
			t.Fatalf("event %d: pending %s %s %s, logged %s %s %s", i, a.ID, a.Type, a.Subject, b.ID, b.Type, b.Subject)
		}
	}

	st, err := Load(l)
	if err != nil {
		t.Fatal(err)
	}
	for name, view := range map[string][2]any{
		"trains": {cur.Trains, st.Trains}, "units": {cur.Units, st.Units},
		"active_train": {cur.ActiveTrain, st.ActiveTrain},
	} {
		a, _ := json.Marshal(view[0])
		b, _ := json.Marshal(view[1])
		if string(a) != string(b) {
			t.Errorf("%s: in-memory overlay differs from the import:\n%s\n%s", name, a, b)
		}
	}
	for name, u := range st.Units {
		if string(u.Raw) != string(cur.Units[name].Raw) {
			t.Errorf("unit %s raw record differs", name)
		}
	}
}

func TestConcurrentSyncsAppendOnePass(t *testing.T) {
	ref, _ := newFixture(t)
	mustSync(t, ref)
	want := countTypes(readLog(t, ref))

	l, _ := newFixture(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			own, err := ledger.Open(l.Dir)
			if err == nil {
				_, err = Sync(own)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := countTypes(readLog(t, l)); !reflect.DeepEqual(got, want) {
		t.Fatalf("concurrent imports:\n got %v\nwant %v", got, want)
	}
}

// stateJSON is the projection with the raw records, comparable.
func stateJSON(t *testing.T, st *state.State) string {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	raw := map[string]string{}
	for name, tr := range st.Trains {
		raw["t:"+name] = string(tr.Raw)
	}
	for name, u := range st.Units {
		raw["u:"+name] = string(u.Raw)
	}
	r, _ := json.Marshal(raw)
	return string(b) + "\n" + string(r)
}

func TestSnapshotIsACacheOfTheLog(t *testing.T) {
	l, _ := newFixture(t)
	mustSync(t, l)
	if _, err := os.Stat(SnapshotPath(l)); err != nil {
		t.Fatalf("no snapshot after an import: %v", err)
	}
	fold := func() string {
		st, err := state.Fold(readLog(t, l))
		if err != nil {
			t.Fatal(err)
		}
		return stateJSON(t, st)
	}
	load := func(what string) {
		t.Helper()
		st, err := Load(l)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got, want := stateJSON(t, st), fold(); got != want {
			t.Fatalf("%s: projection differs from folding the log", what)
		}
	}
	load("fresh snapshot")

	// The log grows behind the snapshot: Load folds the tail.
	ev := model.MustNew(model.UnitSubject("tail"), model.UnitCreated{Branch: "unit/tail", Worktree: "/w/tail"})
	ev.Actor = "agent:codex-0000cccc"
	if _, err := rules.Commit(l, ev, nil); err != nil {
		t.Fatal(err)
	}
	load("snapshot plus tail")
	if err := Refresh(l); err != nil {
		t.Fatal(err)
	}
	load("refreshed snapshot")

	// A snapshot that no longer describes the log is ignored.
	b, err := os.ReadFile(SnapshotPath(l))
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint struct {
		CRC        uint32          `json:"crc32"`
		Projection json.RawMessage `json:"projection"`
	}
	if err := json.Unmarshal(b, &checkpoint); err != nil {
		t.Fatal(err)
	}
	var snap map[string]any
	if err := json.Unmarshal(checkpoint.Projection, &snap); err != nil {
		t.Fatal(err)
	}
	for what, mutate := range map[string]func(map[string]any){
		"other last id":   func(s map[string]any) { s["last_id"] = "nope" },
		"longer than log": func(s map[string]any) { s["offset"] = s["offset"].(float64) + 10 },
		"other binary":    func(s map[string]any) { s["fold"] = "elsewhere" },
		"other version":   func(s map[string]any) { s["version"] = 999 },
	} {
		m := maps.Clone(snap)
		mutate(m)
		checkpoint.Projection, _ = json.Marshal(m)
		checkpoint.CRC = crc32.ChecksumIEEE(checkpoint.Projection)
		b, _ := json.Marshal(checkpoint)
		if err := os.WriteFile(SnapshotPath(l), b, 0o644); err != nil {
			t.Fatal(err)
		}
		load(what)
	}
	if err := os.WriteFile(SnapshotPath(l), []byte("{garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	load("corrupt snapshot")
	if err := os.RemoveAll(l.ProjectionsDir()); err != nil {
		t.Fatal(err)
	}
	load("deleted projections")
	// A write command rebuilds it.
	mustSync(t, l)
	if _, err := os.Stat(SnapshotPath(l)); err != nil {
		t.Fatalf("snapshot not rebuilt: %v", err)
	}
	load("rebuilt snapshot")
}

// The snapshot stores State as JSON: a field JSON drops would vanish from
// every projection restored from it.
func TestProjectionSurvivesJSON(t *testing.T) {
	seen := map[reflect.Type]bool{}
	var bad []string
	var walk func(t reflect.Type, path string)
	walk = func(t reflect.Type, path string) {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			walk(t.Elem(), path)
			return
		case reflect.Struct:
		default:
			return
		}
		if seen[t] || t == reflect.TypeOf(time.Time{}) {
			return
		}
		seen[t] = true
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			p := path + "." + f.Name
			if f.Anonymous {
				walk(f.Type, path)
				continue
			}
			if !f.IsExported() || f.Tag.Get("json") == "-" {
				if p != "State.Trains.Raw" && p != "State.Units.Raw" {
					bad = append(bad, p)
				}
				continue
			}
			walk(f.Type, p)
		}
	}
	walk(reflect.TypeOf(state.State{}), "State")
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Fatalf("fields JSON drops (the projection snapshot loses them): %v", bad)
	}
}
