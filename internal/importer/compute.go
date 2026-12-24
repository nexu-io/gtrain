package importer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// pyState keeps each legacy record as raw JSON. Missing top-level keys use their zero values.
type pyState struct {
	ActiveTrain   json.RawMessage            `json:"active_train"`
	Trains        map[string]json.RawMessage `json:"trains"`
	Units         map[string]json.RawMessage `json:"units"`
	PendingBoard  json.RawMessage            `json:"pending_board"`
	PendingReplay json.RawMessage            `json:"pending_replay"`
}

func parseState(path string, b []byte) (*pyState, error) {
	py := &pyState{}
	if len(b) > 0 {
		if err := json.Unmarshal(b, py); err != nil {
			return nil, fmt.Errorf("corrupted %s: %v", path, err)
		}
	}
	return py, nil
}

// repoRecord is the repository-level part of state.json as an import.record.
func (py *pyState) repoRecord() json.RawMessage {
	orNull := func(r json.RawMessage) json.RawMessage {
		if len(bytes.TrimSpace(r)) == 0 {
			return json.RawMessage("null")
		}
		return r
	}
	b, _ := json.Marshal(struct {
		ActiveTrain   json.RawMessage `json:"active_train"`
		PendingBoard  json.RawMessage `json:"pending_board"`
		PendingReplay json.RawMessage `json:"pending_replay"`
	}{orNull(py.ActiveTrain), orNull(py.PendingBoard), orNull(py.PendingReplay)})
	return b
}

// canonical is the form a record takes in events.jsonl (compact, HTML
// escaped, as json.Marshal writes a RawMessage), so hashes compare equal
// before and after a round trip through the log.
func canonical(raw json.RawMessage) (json.RawMessage, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// Index is what the log already holds that the importer must not repeat.
type Index struct {
	IDs     map[string]bool // every event id, root and derived
	Reports map[string]bool // basenames of the report files recorded L1 reviews name
}

// NewIndex returns an empty index.
func NewIndex() *Index { return &Index{IDs: map[string]bool{}, Reports: map[string]bool{}} }

// IndexOf indexes root events and their derived events.
func IndexOf(events []model.Event) *Index {
	x := NewIndex()
	for _, ev := range events {
		x.Add(ev)
	}
	return x
}

// Add indexes one root event and its derived events.
func (x *Index) Add(ev model.Event) {
	x.add(ev)
	for _, d := range ev.Derived {
		x.add(d)
	}
}

func (x *Index) add(ev model.Event) {
	x.IDs[ev.ID] = true
	if base, file, ok := reviewReport(ev); ok && !file {
		x.Reports[base] = true
	}
}

// reviewReport returns the basename of the report an L1 review.finished
// names, and whether the review was imported from that file rather than
// recorded (by legacy state or by Go).
func reviewReport(ev model.Event) (base string, file, ok bool) {
	if ev.Type != model.TypeReviewFinished {
		return "", false, false
	}
	var p struct {
		Level      string `json:"level"`
		ReportPath string `json:"report_path"`
	}
	if json.Unmarshal(ev.Data, &p) != nil || p.Level != model.ReviewL1 || p.ReportPath == "" {
		return "", false, false
	}
	base = filepath.Base(p.ReportPath)
	t, err := time.Parse(time.RFC3339Nano, ev.At)
	file = ev.Imported() && err == nil && ev.ID == historyID(t, fileKey(base))
	return base, file, true
}

// fileKey is the history key of a review imported from its report file;
// with the file's mtime (the event time) it identifies one version of the
// file.
func fileKey(base string) string { return "review.file|" + base }

// Replaced returns the ids of the reviews imported from report files that
// later events replace: a newer version of the same file, or a review
// recorded for it (the legacy writer recording a review after the importer saw its
// file). log and stats leave them out, so each report counts once, as
// one review. Events are flattened, in log order.
func Replaced(events []model.Event) map[string]bool {
	latest := map[string]string{} // basename → id of its latest imported version
	recorded := map[string]bool{}
	type fileReview struct{ id, base string }
	var files []fileReview
	for _, ev := range events {
		base, file, ok := reviewReport(ev)
		switch {
		case !ok:
		case file:
			files = append(files, fileReview{ev.ID, base})
			latest[base] = ev.ID
		default:
			recorded[base] = true
		}
	}
	out := map[string]bool{}
	for _, f := range files {
		if recorded[f.base] || latest[f.base] != f.id {
			out[f.id] = true
		}
	}
	return out
}

// Visible drops the replaced reviews from flattened events.
func Visible(events []model.Event) []model.Event {
	replaced := Replaced(events)
	if len(replaced) == 0 {
		return events
	}
	out := make([]model.Event, 0, len(events)-len(replaced))
	for _, ev := range events {
		if !replaced[ev.ID] {
			out = append(out, ev)
		}
	}
	return out
}

// Pass is one import: the events to append, in order.
type Pass struct {
	History  []model.Event // imported history, by time
	Records  []model.Event // import.record, one per changed record
	Synced   *model.Event  // the new cursor; nil for a records-only pass
	Warnings []string      // records that could not be read, skipped
}

// Events returns history, records and the cursor in append order.
func (p *Pass) Events() []model.Event {
	out := append(append([]model.Event(nil), p.History...), p.Records...)
	if p.Synced != nil {
		out = append(out, *p.Synced)
	}
	return out
}

// Empty reports whether the pass changes nothing.
func (p *Pass) Empty() bool { return len(p.History) == 0 && len(p.Records) == 0 && p.Synced == nil }

// Compute builds the import of src against the projection st. With idx nil
// it returns only the import.record events (the in-memory overlay of
// read-only commands); with idx it also returns the history the log does not
// hold yet and the new import.synced cursor.
func Compute(src *Source, st *state.State, idx *Index) (*Pass, error) {
	raw, stateHash, err := src.readState()
	if err != nil {
		return nil, err
	}
	py, err := parseState(src.statePath(), raw)
	if err != nil {
		return nil, err
	}
	var prev map[string]string
	if st.Import != nil {
		prev = st.Import.Hashes
	}
	pass := &Pass{}
	hashes := map[string]string{}
	trains, units := map[string]*state.Train{}, map[string]*state.Unit{}

	record := func(kind, name string, subj model.Subject, r json.RawMessage) bool {
		c, err := canonical(r)
		if err != nil {
			pass.Warnings = append(pass.Warnings, fmt.Sprintf("state.json %s: %v", subj, err))
			return false
		}
		key := subj.String()
		h := hashOf(c)
		hashes[key] = h
		if prev[key] == h || st.OwnerOf(subj) == state.OwnerGo {
			return true
		}
		ev := model.MustNew(subj, model.ImportRecord{Meta: imported, Kind: kind, Name: name, Record: c})
		ev.Actor = model.ActorImport
		pass.Records = append(pass.Records, ev)
		return true
	}
	for _, name := range sortedKeys(py.Trains) {
		t := &state.Train{}
		if err := json.Unmarshal(py.Trains[name], t); err != nil {
			pass.Warnings = append(pass.Warnings, fmt.Sprintf("state.json trains[%q] skipped: %v", name, err))
			continue
		}
		if record(model.ImportTrain, name, model.TrainSubject(name), py.Trains[name]) {
			trains[name] = t
		}
	}
	for _, name := range sortedKeys(py.Units) {
		u := &state.Unit{}
		if err := json.Unmarshal(py.Units[name], u); err != nil {
			pass.Warnings = append(pass.Warnings, fmt.Sprintf("state.json units[%q] skipped: %v", name, err))
			continue
		}
		if record(model.ImportUnit, name, model.UnitSubject(name), py.Units[name]) {
			units[name] = u
		}
	}
	if src.StateExists {
		record(model.ImportRepo, "", model.RepoSubject(), py.repoRecord())
	}
	if idx == nil {
		return pass, nil
	}

	h := &history{idx: idx, seen: map[string]bool{}}
	referenced := map[string]bool{}
	for _, name := range sortedKeys(trains) {
		h.train(name, trains[name])
	}
	for _, name := range sortedKeys(units) {
		for _, e := range h.unit(name, units[name]) {
			referenced[filepath.Base(e.ReportPath)] = true
		}
	}
	h.reportFiles(src, referenced)
	pass.History = h.events
	pass.Warnings = append(pass.Warnings, h.warnings...)
	sort.SliceStable(pass.History, func(i, j int) bool {
		a, b := pass.History[i], pass.History[j]
		if a.At != b.At {
			return a.At < b.At
		}
		return a.ID < b.ID
	})

	cur := model.ImportSynced{
		Meta: imported, StateSize: src.StateSize, StateMTime: mtime(src.StateMTime, src.StateExists), StateHash: stateHash,
		Reviews: len(src.Reviews), ReviewsHash: src.ReviewsHash,
		Records: len(pass.Records), History: len(pass.History), Hashes: hashes,
	}
	ev := model.MustNew(model.RepoSubject(), cur)
	ev.Actor = model.ActorImport
	pass.Synced = &ev
	return pass, nil
}

var imported = model.Meta{Imported: true}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// history collects the historical events of one pass.
type history struct {
	idx      *Index
	seen     map[string]bool
	events   []model.Event
	warnings []string
}

// add appends a fact unless the log or this pass already has it.
func (h *history) add(at string, key string, subj model.Subject, p model.Payload) {
	if ev, ok := h.fact(at, key, subj, p); ok {
		h.events = append(h.events, ev)
	}
}

// fact builds the event of a fact the log and this pass do not have yet.
func (h *history) fact(at string, key string, subj model.Subject, p model.Payload) (model.Event, bool) {
	if at == "" {
		return model.Event{}, false // never happened (not sealed, not landed, ...)
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		h.warnings = append(h.warnings, fmt.Sprintf("%s: %s skipped: bad time %q", subj, p.EventType(), at))
		return model.Event{}, false
	}
	id := historyID(t, key)
	if h.idx.IDs[id] || h.seen[id] {
		return model.Event{}, false
	}
	ev, err := model.New(subj, p)
	if err != nil {
		h.warnings = append(h.warnings, err.Error())
		return model.Event{}, false
	}
	ev.ID, ev.At, ev.Actor = id, model.FormatTime(t), model.ActorImport
	if err := ev.Subject.Validate(); err != nil {
		h.warnings = append(h.warnings, fmt.Sprintf("%s: %s skipped: %v", subj, p.EventType(), err))
		return model.Event{}, false
	}
	h.seen[id] = true
	return ev, true
}

func (h *history) train(branch string, t *state.Train) {
	subj := model.TrainSubject(branch)
	h.add(t.CreatedAt, "train.started|"+branch+"|"+t.CreatedAt, subj,
		model.TrainStarted{Meta: imported, Base: t.Base, BaseSHA: t.BaseSHA, ParentTrain: t.ParentTrain})
	if t.SealedAt != "" {
		h.add(t.SealedAt, "train.sealed|"+branch+"|"+t.SealedAt, subj, model.TrainSealed{Meta: imported})
	}
	if t.Status == state.TrainLanded && t.LandedAt != "" {
		names := make([]string, 0, len(t.Units))
		for _, e := range t.Units {
			names = append(names, e.Name)
		}
		h.add(t.LandedAt, "train.landed|"+branch+"|"+t.LandedAt, subj, model.TrainLanded{Meta: imported, Units: names})
	}
	if c := t.Coupling; c.Verdict != "" && c.At != "" {
		h.add(c.At, "review.finished|L2|"+branch+"|"+c.At+"|"+c.SHA, subj, model.ReviewFinished{
			Meta: imported, Level: model.ReviewL2, SHA: c.SHA, Verdict: c.Verdict, Summary: c.Summary,
			ReportPath: c.ReportPath, Findings: []model.ReviewFinding{},
		})
	}
	for _, e := range t.Units {
		if e.Name == "" || e.BoardedAt == "" {
			continue
		}
		h.add(e.BoardedAt, "unit.boarded|"+branch+"|"+e.Name+"|"+e.BoardedAt, model.UnitSubject(e.Name),
			model.UnitBoarded{Meta: imported, Train: branch, Entry: e})
	}
}

// unit adds the unit's creation and its L1 reviews and returns the review
// entries it read (review_history, or review when
// the history is empty).
func (h *history) unit(name string, u *state.Unit) []state.ReviewEntry {
	subj := model.UnitSubject(name)
	h.add(u.CreatedAt, "unit.created|"+name+"|"+u.CreatedAt, subj, model.UnitCreated{
		Meta: imported, Branch: u.Branch, Worktree: u.Worktree, ForkPoint: u.ForkPoint,
		DependsOn: u.DependsOn, DepsNamed: u.DepsNamed, DepsPosition: u.DepsPosition, DepHeads: u.DepHeads,
		TargetTrain: u.TargetTrain, Scopes: u.Scopes, Spec: u.Spec,
	})
	hist := u.ReviewHistory
	if len(hist) == 0 && u.Review != nil {
		hist = []state.ReviewEntry{*u.Review}
	}
	for _, e := range hist {
		base := filepath.Base(e.ReportPath)
		findings := e.Findings
		if findings == nil {
			findings = []model.ReviewFinding{}
		}
		key := fmt.Sprintf("review.finished|L1|%s|%s|%d|%s|%s", name, e.At, e.Round, e.SHA, base)
		h.add(e.At, key, subj, model.ReviewFinished{
			Meta: imported, Level: model.ReviewL1, Round: e.Round, SHA: e.SHA, ReviewedSHA: e.ReviewedSHA,
			Verdict: e.Verdict, Reviewer: e.Reviewer, Summary: e.Summary, Findings: findings, ReportPath: e.ReportPath,
		})
	}
	return hist
}

var (
	dualReport = regexp.MustCompile(`\.[12]\.md$`)
	l1Report   = regexp.MustCompile(`^L1-(.+?)-(?:r(\d+)-)?([0-9a-f]{10})\.md$`)
)

// reportFiles imports the L1 report files no recorded review names:
// reviews whose state entry a re-spawn erased, or that the legacy writer has not
// recorded (yet). Each version of a file, a review run writing it, is
// imported once; Replaced hides it from the views once a newer version or a
// recorded review names the same file.
func (h *history) reportFiles(src *Source, referenced map[string]bool) {
	for _, f := range src.Reviews {
		if !strings.HasPrefix(f.Name, "L1-") || !strings.HasSuffix(f.Name, ".md") || dualReport.MatchString(f.Name) {
			continue
		}
		if referenced[f.Name] || h.idx.Reports[f.Name] {
			continue
		}
		name, round, short := strings.TrimSuffix(strings.TrimPrefix(f.Name, "L1-"), ".md"), 0, ""
		if m := l1Report.FindStringSubmatch(f.Name); m != nil {
			name, short = m[1], m[3]
			fmt.Sscan(m[2], &round)
		}
		path := filepath.Join(src.reviewsDir(), f.Name)
		rep, err := readReport(path)
		if err != nil {
			h.warnings = append(h.warnings, fmt.Sprintf("reviews/%s: %v", f.Name, err))
			continue
		}
		h.add(model.FormatTime(f.MTime), fileKey(f.Name), model.UnitSubject(name), model.ReviewFinished{
			Meta: imported, Level: model.ReviewL1, Round: round, SHA: short, Verdict: rep.verdict,
			Reviewer: rep.reviewer, Summary: rep.summary, Findings: []model.ReviewFinding{},
			ReportPath: path, Recorded: rep.recorded, Items: rep.items,
		})
	}
}
