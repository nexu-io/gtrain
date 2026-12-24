package sink

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
)

// Notifier forwards events on bound subjects as notify-only comments on
// gtrain-notify requests (`gtrain-notify comment <board>/<item-id> <text>
// --notify-only`), marked "train-event: <id>".
//
// It never blocks a command: Emit only moves events past the cursor into
// pending files (sinks/gtrain-notify.pending/<seq>.json) and starts one detached
// process that posts them in order, each call bounded by Timeout, deleting
// a pending file once its comment is posted. A pending file still there
// after its batch must have ended was not confirmed: a later command posts
// it again only after `gtrain-notify show` answered without its marker.
// Delivery is at least once, without duplicates while gtrain-notify answers.
// A busy lock (another train process is forwarding) skips this round.
type Notifier struct {
	Bind     map[string]string // subject (unit name, train branch or short name, "unit:x") → "<board>/<item-id>"
	Types    map[string]bool
	StateDir string
	Label    string // --as
	Timeout  time.Duration
	MaxSends int // comments started per command; the rest go next time
	env      []string
	now      func() time.Time
	start    func(argv []string) error // starts argv detached
}

// NewNotifier builds the sink; env is the environment of the `gtrain-notify` CLI.
func NewNotifier(pol policy.NotifierSink, stateDir string, env []string) *Notifier {
	types := map[string]bool{}
	list := pol.Types
	if len(list) == 0 {
		list = policy.DefaultNotifierTypes
	}
	for _, t := range list {
		types[t] = true
	}
	timeout := pol.Timeout.D()
	if timeout <= 0 {
		timeout = policy.DefaultNotifierTimeout
	}
	s := &Notifier{Bind: pol.Bind, Types: types, StateDir: stateDir, Label: label(stateDir), Timeout: timeout, MaxSends: 10, env: env, now: time.Now}
	s.start = s.detach
	return s
}

func (s *Notifier) dir() string        { return filepath.Join(s.StateDir, "sinks") }
func (s *Notifier) pendingDir() string { return filepath.Join(s.dir(), "gtrain-notify.pending") }

// pending is one comment not yet confirmed as posted.
type pending struct {
	ID    string    `json:"id"`
	Seq   int64     `json:"seq"`
	Ref   string    `json:"ref"`
	Text  string    `json:"text"`
	Until time.Time `json:"until"` // the batch that carries it has ended by then
}

type job struct {
	path  string
	p     pending
	retry bool // look for the marker before posting
}

// Emit forwards everything after the cursor, the events of this commit
// included, plus unconfirmed comments whose batch has ended.
func (s *Notifier) Emit(evs []model.Event) error {
	if len(evs) == 0 {
		return nil
	}
	if err := os.MkdirAll(s.pendingDir(), 0o755); err != nil {
		return err
	}
	unlock, ok, err := tryLock(filepath.Join(s.dir(), "gtrain-notify.lock"))
	if err != nil || !ok {
		return err // busy: the process holding it forwards
	}
	defer unlock()

	cursorPath := filepath.Join(s.dir(), "gtrain-notify.cursor")
	cursor, err := readCursor(cursorPath)
	if errors.Is(err, os.ErrNotExist) {
		cursor = flatten(evs)[0].Seq - 1 // first use: from this commit on, not the history
	} else if err != nil {
		return err
	}
	now := s.now()
	batch := s.unconfirmed(now)
	for _, ev := range s.after(cursor, evs) {
		ref, text, ok := s.message(ev)
		if ok {
			if len(batch) >= s.MaxSends {
				break
			}
			p := pending{ID: ev.ID, Seq: ev.Seq, Ref: ref, Text: text}
			batch = append(batch, job{path: filepath.Join(s.pendingDir(), strconv.FormatInt(ev.Seq, 10)+".json"), p: p})
		}
		cursor = ev.Seq
	}
	if len(batch) > 0 {
		// Every call is bounded by Timeout; a retry makes two.
		until := now.Add(time.Duration(2*len(batch)+1) * s.Timeout)
		for i := range batch {
			batch[i].p.Until = until
			if err := writePending(batch[i].path, batch[i].p); err != nil {
				return err
			}
		}
	}
	writeCursor(cursorPath, cursor) // the events are in pending files now
	if len(batch) == 0 {
		return nil
	}
	if err := s.start(s.argv(batch)); err != nil {
		for _, j := range batch { // not started: due again next command
			j.p.Until = time.Time{}
			writePending(j.path, j.p)
		}
		return fmt.Errorf("gtrain-notify: %w", err)
	}
	return nil
}

// unconfirmed lists pending comments whose batch has ended, oldest first.
func (s *Notifier) unconfirmed(now time.Time) []job {
	entries, _ := os.ReadDir(s.pendingDir())
	var out []job
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(s.pendingDir(), e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var p pending
		if json.Unmarshal(data, &p) != nil || p.ID == "" {
			os.Remove(path)
			continue
		}
		if now.After(p.Until) {
			out = append(out, job{path: path, p: p, retry: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].p.Seq < out[j].p.Seq })
	if len(out) > s.MaxSends {
		out = out[:s.MaxSends]
	}
	return out
}

func writePending(path string, p pending) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// forwardScript posts comments in order: "$1" is the per-call timeout in
// seconds, "$2" the --as label, then groups of pending file, retry flag,
// ref, marker and text. A call that outlives the timeout is killed.
const forwardScript = `t=$1; as=$2; shift 2
call() {
  "$@" & p=$!
  ( sleep "$t"; kill "$p" ) >/dev/null 2>&1 & w=$!
  wait "$p"; s=$?
  kill "$w" 2>/dev/null
  return $s
}
while [ $# -ge 5 ]; do
  f=$1; retry=$2; ref=$3; mark=$4; text=$5; shift 5
  [ -f "$f" ] || continue
  if [ -n "$retry" ]; then
    out=$(call gtrain-notify show "$ref" --json) || { echo "gtrain-notify show $ref failed; $f stays pending" >&2; exit 1; }
    case "$out" in *"$mark"*) rm -f "$f"; continue ;; esac
  fi
  call gtrain-notify comment "$ref" "$text" --notify-only --as "$as" || { echo "gtrain-notify comment $ref failed; $f stays pending" >&2; exit 1; }
  rm -f "$f"
done
`

// argv is the detached forwarding process for batch.
func (s *Notifier) argv(batch []job) []string {
	secs := int((s.Timeout + time.Second - 1) / time.Second)
	argv := []string{"/bin/sh", "-c", forwardScript, "sh", strconv.Itoa(max(1, secs)), s.Label}
	for _, j := range batch {
		retry := ""
		if j.retry {
			retry = "1"
		}
		argv = append(argv, j.path, retry, j.p.Ref, marker(j.p.ID), j.p.Text)
	}
	return argv
}

// detach starts argv in its own session with output appended to
// sinks/gtrain-notify.log and does not wait for it.
func (s *Notifier) detach(argv []string) error {
	if _, err := proc.LookPath("gtrain-notify", s.env); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(s.dir(), "gtrain-notify.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Stdout, cmd.Stderr = s.env, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// after returns every event (roots and derived, in seq order) after seq,
// read from the event log; without a readable log, this commit's events.
func (s *Notifier) after(seq int64, evs []model.Event) []model.Event {
	all := readLog(filepath.Join(s.StateDir, "events.jsonl"))
	if all == nil {
		all = flatten(evs)
	}
	var out []model.Event
	for _, ev := range all {
		if ev.Seq > seq {
			out = append(out, ev)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

func marker(id string) string { return "train-event: " + id }

// ref returns the request a subject is bound to.
func (s *Notifier) ref(subj model.Subject) string {
	keys := []string{subj.String(), subj.Name}
	if subj.Kind == model.KindTrain || subj.Kind == model.KindContract {
		keys = append(keys, strings.TrimPrefix(subj.Name, "train/"))
	}
	for _, k := range keys {
		if r := s.Bind[k]; k != "" && r != "" {
			return r
		}
	}
	return ""
}

// message is the comment for ev, or ok=false when ev is not forwarded:
// imported history, a type outside the allowlist, an unbound subject, or a
// finding that is not a blocker.
func (s *Notifier) message(ev model.Event) (ref, text string, ok bool) {
	if ev.Imported() || !s.Types[ev.Type] {
		return "", "", false
	}
	if ref = s.ref(ev.Subject); ref == "" {
		return "", "", false
	}
	p, err := model.DecodeAny(ev)
	if err != nil {
		return "", "", false
	}
	summary := "by " + ev.Actor
	switch x := p.(type) {
	case *model.ReviewFinished:
		summary = fmt.Sprintf("%s %s by %s: %s", x.Level, x.Verdict, x.Reviewer, x.Summary)
	case *model.FindingRaised:
		if x.Class != model.FindingBlocker {
			return "", "", false
		}
		summary = fmt.Sprintf("%s blocker %s: %s", x.P, x.Where, x.Title)
	case *model.BudgetExhausted:
		summary = fmt.Sprintf("%s budget exhausted (%d/%d); owner %s decides", x.Kind, x.Used, x.Limit, x.Owner)
	case *model.OverrideRecorded:
		summary = fmt.Sprintf("%s gate passed despite %s by %s: %s", x.Gate, x.Result, ev.Actor, x.Reason)
	case *model.TrainDispatched:
		summary = fmt.Sprintf("PR #%d %s", x.PR.Number, x.PR.URL)
	case *model.TrainLanded:
		summary = fmt.Sprintf("%d unit(s) landed", len(x.Units))
	case *model.UnitDropped:
		summary = "dropped from " + x.Train
	}
	content := ""
	if ev.Content != "" {
		content = " @" + ev.Content[:min(7, len(ev.Content))]
	}
	text = fmt.Sprintf("train %s %s%s -> %s\n%s seq=%d", ev.Type, ev.Subject, content, summary, marker(ev.ID), ev.Seq)
	return ref, text, true
}

// flatten lists roots and their derived events in seq order.
func flatten(evs []model.Event) []model.Event {
	var out []model.Event
	for _, ev := range evs {
		d := ev.Derived
		ev.Derived = nil
		out = append(out, ev)
		out = append(out, flatten(d)...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// readLog reads the complete lines of events.jsonl, flattened; nil when it
// cannot be read.
func readLog(path string) []model.Event {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
		data = data[:i+1]
	} else {
		data = nil
	}
	var roots []model.Event
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var ev model.Event
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			roots = append(roots, ev)
		}
	}
	return flatten(roots)
}

func readCursor(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
}

func writeCursor(path string, seq int64) {
	tmp := path + ".tmp"
	if os.WriteFile(tmp, []byte(strconv.FormatInt(seq, 10)+"\n"), 0o644) == nil {
		os.Rename(tmp, path)
	}
}

// tryLock takes an exclusive flock without waiting; ok=false when another
// process holds it.
func tryLock(path string) (unlock func(), ok bool, err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, true, nil
}
