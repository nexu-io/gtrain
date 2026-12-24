package sink

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
)

func ev(t *testing.T, seq int64, subj model.Subject, p model.Payload) model.Event {
	t.Helper()
	e := model.MustNew(subj, p)
	e.ID, e.Seq, e.Actor, e.At = model.NewID(), seq, "agent:codex-abcd1234", "2026-11-12T00:00:00Z"
	return e
}

// logEvents appends evs to <dir>/events.jsonl as the ledger would.
func logEvents(t *testing.T, dir string, evs ...model.Event) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, e := range evs {
		b, _ := json.Marshal(e)
		f.Write(append(b, '\n'))
	}
}

func TestNewAndFileSink(t *testing.T) {
	state, home := t.TempDir(), t.TempDir()
	env := []string{"HOME=" + home}
	if s, err := New(policy.Sinks{}, state, env); err != nil || s != (Nop{}) {
		t.Fatalf("no sinks: %#v %v", s, err)
	}
	s, err := New(policy.Sinks{File: &policy.FileSink{Path: "out/events.jsonl"}}, state, env)
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := s.(*File); !ok || f.Path != filepath.Join(state, "out/events.jsonl") {
		t.Fatalf("relative path: %#v", s)
	}
	if s, _ := New(policy.Sinks{File: &policy.FileSink{Path: "~/x.jsonl"}}, state, env); s.(*File).Path != filepath.Join(home, "x.jsonl") {
		t.Fatalf("home path: %#v", s)
	}
	both, _ := New(policy.Sinks{File: &policy.FileSink{Path: "a"}, Notifier: &policy.NotifierSink{Bind: map[string]string{"u": "b/1"}}}, state, env)
	if m, ok := both.(Multi); !ok || len(m) != 2 {
		t.Fatalf("both: %#v", both)
	}

	a := ev(t, 1, model.TrainSubject("train/1"), model.PRReady{Number: 3})
	b := ev(t, 2, model.TrainSubject("train/1"), model.PRReady{Number: 4})
	if err := s.Emit([]model.Event{a}); err != nil {
		t.Fatal(err)
	}
	if err := s.Emit([]model.Event{b}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(state, "out/events.jsonl"))
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], a.ID) || !strings.Contains(lines[1], b.ID) {
		t.Fatalf("file sink lines: %q", lines)
	}
}

// newTestNotifier is a sink whose detached process is recorded instead of started.
func newTestNotifier(t *testing.T, state string, startErr error) (*Notifier, *[][]string, *time.Time) {
	t.Helper()
	s := NewNotifier(policy.NotifierSink{Bind: map[string]string{"0.7.9": "board/ask-1", "unit:u1": "board/ask-2"}}, state, nil)
	now := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	var starts [][]string
	s.start = func(argv []string) error {
		starts = append(starts, argv)
		return startErr
	}
	return s, &starts, &now
}

// groups splits a forwarding argv into its (file, retry, ref, marker, text) groups.
func groups(argv []string) [][]string {
	var out [][]string
	for rest := argv[6:]; len(rest) >= 5; rest = rest[5:] {
		out = append(out, rest[:5])
	}
	return out
}

func cursor(t *testing.T, state string) string {
	data, _ := os.ReadFile(filepath.Join(state, "sinks", "gtrain-notify.cursor"))
	return strings.TrimSpace(string(data))
}

func pendingSeqs(t *testing.T, state string) []string {
	entries, _ := os.ReadDir(filepath.Join(state, "sinks", "gtrain-notify.pending"))
	var out []string
	for _, e := range entries {
		out = append(out, strings.TrimSuffix(e.Name(), ".json"))
	}
	return out
}

func TestNotifierQueuesBoundAllowedEvents(t *testing.T) {
	state := t.TempDir()
	train := model.TrainSubject("train/0.7.9")
	old := ev(t, 1, train, model.TrainLanded{Units: []string{"u0"}})
	logEvents(t, state, old)

	s, starts, now := newTestNotifier(t, state, nil)
	if !strings.HasPrefix(s.Label, "agent:train-") || len(s.Label) != len("agent:train-")+8 {
		t.Fatalf("label %q", s.Label)
	}
	dispatched := ev(t, 2, train, model.TrainDispatched{PR: model.PR{Number: 7, URL: "https://forge.test/pulls/7"}})
	dispatched.Content = "4f1c2ab9d0"
	notAllowed := ev(t, 3, train, model.PRReady{Number: 7})
	unbound := ev(t, 4, model.TrainSubject("train/other"), model.TrainLanded{})
	followup := ev(t, 5, model.UnitSubject("u1"), model.FindingRaised{P: "P2", Where: "a.go:1", Title: "x", Class: model.FindingFollowup})
	blocker := ev(t, 6, model.UnitSubject("u1"), model.FindingRaised{P: "P1", Where: "a.go:2", Title: "nil map", Class: model.FindingBlocker})
	imported := ev(t, 7, train, model.TrainLanded{})
	imported.Actor = model.ActorImport
	batch := []model.Event{dispatched, notAllowed, unbound, followup, blocker, imported}
	logEvents(t, state, batch...)

	if err := s.Emit(batch); err != nil {
		t.Fatal(err)
	}
	if len(*starts) != 1 {
		t.Fatalf("started %d processes", len(*starts))
	}
	argv := (*starts)[0]
	if strings.Join(argv[:2], " ") != "/bin/sh -c" || argv[4] != "5" || argv[5] != s.Label {
		t.Fatalf("argv head %q", argv[:6])
	}
	g := groups(argv)
	if len(g) != 2 {
		t.Fatalf("forwarded %d, want 2 (history before first use, disallowed, unbound, follow-up and imported events stay home): %q", len(g), g)
	}
	wantText := "train train.dispatched train:train/0.7.9 @4f1c2ab -> PR #7 https://forge.test/pulls/7\ntrain-event: " + dispatched.ID + " seq=2"
	if g[0][1] != "" || g[0][2] != "board/ask-1" || g[0][3] != "train-event: "+dispatched.ID || g[0][4] != wantText ||
		g[0][0] != filepath.Join(state, "sinks", "gtrain-notify.pending", "2.json") {
		t.Fatalf("first group %q", g[0])
	}
	if g[1][2] != "board/ask-2" || !strings.Contains(g[1][4], "P1 blocker a.go:2: nil map") {
		t.Fatalf("second group %q", g[1])
	}
	if c := cursor(t, state); c != "7" || strings.Join(pendingSeqs(t, state), ",") != "2,6" {
		t.Fatalf("cursor %s pending %v", c, pendingSeqs(t, state))
	}
	// Again before the batch ended: nothing new, nothing retried.
	if err := s.Emit(batch); err != nil || len(*starts) != 1 {
		t.Fatalf("re-emit: %v %d", err, len(*starts))
	}
	// The batch ended and the comments are still unconfirmed: retried with
	// a marker lookup first.
	*now = now.Add(time.Minute)
	if err := s.Emit(batch); err != nil || len(*starts) != 2 {
		t.Fatalf("retry: %v %d", err, len(*starts))
	}
	if g := groups((*starts)[1]); len(g) != 2 || g[0][1] != "1" || g[1][1] != "1" {
		t.Fatalf("retry groups %q", g)
	}
}

func TestNotifierStartFailureIsRetriedNextCommand(t *testing.T) {
	state := t.TempDir()
	a := ev(t, 1, model.TrainSubject("train/0.7.9"), model.TrainLanded{})
	logEvents(t, state, a)
	s, starts, _ := newTestNotifier(t, state, errors.New("gtrain-notify not found"))
	if err := s.Emit([]model.Event{a}); err == nil {
		t.Fatal("start failure not reported")
	}
	s.start = func(argv []string) error { *starts = append(*starts, argv); return nil }
	b := ev(t, 2, model.TrainSubject("train/0.7.9"), model.PRReady{Number: 1})
	logEvents(t, state, b)
	if err := s.Emit([]model.Event{b}); err != nil || len(*starts) != 2 {
		t.Fatalf("%v %d", err, len(*starts))
	}
	if g := groups((*starts)[1]); len(g) != 1 || g[0][1] != "1" || g[0][3] != "train-event: "+a.ID {
		t.Fatalf("not retried: %q", g)
	}
}

func TestNotifierBusyLockAndMaxSends(t *testing.T) {
	state := t.TempDir()
	train := model.TrainSubject("train/0.7.9")
	var evs []model.Event
	for i := int64(1); i <= 12; i++ {
		evs = append(evs, ev(t, i, train, model.TrainLanded{}))
	}
	logEvents(t, state, evs...)
	s, starts, _ := newTestNotifier(t, state, nil)

	os.MkdirAll(filepath.Join(state, "sinks"), 0o755)
	unlock, ok, err := tryLock(filepath.Join(state, "sinks", "gtrain-notify.lock"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	if err := s.Emit(evs); err != nil || len(*starts) != 0 {
		t.Fatalf("busy lock: %v %d", err, len(*starts))
	}
	unlock()
	if err := s.Emit(evs); err != nil || len(*starts) != 1 || len(groups((*starts)[0])) != 10 || cursor(t, state) != "10" {
		t.Fatalf("first emit: %v %d %s", err, len(*starts), cursor(t, state))
	}
	if err := s.Emit(evs[11:]); err != nil || len(*starts) != 2 || len(groups((*starts)[1])) != 2 {
		t.Fatalf("the rest goes out next time: %v %d", err, len(*starts))
	}
}

// fakeNotifier installs a gtrain-notify CLI logging its calls to <dir>/calls.
func fakeNotifier(t *testing.T) (dir string, env []string) {
	t.Helper()
	dir = t.TempDir()
	body := `#!/bin/sh
echo "$1 $2" >> "$NOTIFIER_DIR/calls"
case "$1" in
show) [ -f "$NOTIFIER_DIR/show-fail" ] && exit 1; cat "$NOTIFIER_DIR/show" 2>/dev/null; exit 0 ;;
comment) [ -f "$NOTIFIER_DIR/hang" ] && exec /bin/sleep 5; [ -f "$NOTIFIER_DIR/comment-fail" ] && exit 1; exit 0 ;;
esac`
	if err := os.WriteFile(filepath.Join(dir, "gtrain-notify"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, []string{"PATH=" + dir + ":/bin:/usr/bin", "NOTIFIER_DIR=" + dir, "HOME=" + dir}
}

func TestNotifierForwardScript(t *testing.T) {
	dir, env := fakeNotifier(t)
	pend := t.TempDir()
	file := func(name string) string {
		p := filepath.Join(pend, name)
		os.WriteFile(p, []byte("{}"), 0o644)
		return p
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	calls := func() string {
		data, _ := os.ReadFile(filepath.Join(dir, "calls"))
		os.Remove(filepath.Join(dir, "calls"))
		return strings.TrimSpace(string(data))
	}
	// Drive the watchdog separately from the time the OS takes to schedule
	// the fake CLI. A normal call never receives a timeout tick. The hanging
	// case below still exercises the real one-second timeout.
	timer := `#!/bin/sh
if [ -f "$NOTIFIER_DIR/hang" ]; then exec /bin/sleep "$@"; fi
exec /bin/cat <&3
`
	if err := os.WriteFile(filepath.Join(dir, "sleep"), []byte(timer), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Notifier{Label: "agent:train-12345678", Timeout: time.Second}
	run := func(jobs ...job) error {
		reader, writer, err := os.Pipe()
		if err != nil {
			return err
		}
		defer reader.Close()
		defer writer.Close() // release any timer subprocess after the forwarder exits
		argv := s.argv(jobs)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = env
		cmd.ExtraFiles = []*os.File{reader}
		return cmd.Run()
	}
	a, b := file("1.json"), file("2.json")
	if err := run(job{path: a, p: pending{ID: "e1", Ref: "b/1", Text: "t1"}}, job{path: b, p: pending{ID: "e2", Ref: "b/2", Text: "t2"}}); err != nil {
		t.Fatal(err)
	}
	if c := calls(); c != "comment b/1\ncomment b/2" || exists(a) || exists(b) {
		t.Fatalf("posts: %q %v %v", c, exists(a), exists(b))
	}

	// Retry: the marker is there, so it was posted; nothing is sent again.
	os.WriteFile(filepath.Join(dir, "show"), []byte(`{"text":"... train-event: e3 seq=3"}`), 0o644)
	c3 := file("3.json")
	if err := run(job{path: c3, p: pending{ID: "e3", Ref: "b/1", Text: "t3"}, retry: true}); err != nil || calls() != "show b/1" || exists(c3) {
		t.Fatalf("marker found: %v %v", err, exists(c3))
	}
	// Retry while gtrain-notify does not answer: nothing is sent, it stays pending.
	os.WriteFile(filepath.Join(dir, "show-fail"), nil, 0o644)
	c4 := file("4.json")
	if err := run(job{path: c4, p: pending{ID: "e4", Ref: "b/1", Text: "t4"}, retry: true}); err == nil || calls() != "show b/1" || !exists(c4) {
		t.Fatalf("lookup failure: %v %v", err, exists(c4))
	}
	os.Remove(filepath.Join(dir, "show-fail"))
	// Retry without the marker: posted.
	if err := run(job{path: c4, p: pending{ID: "e4", Ref: "b/1", Text: "t4"}, retry: true}); err != nil || calls() != "show b/1\ncomment b/1" || exists(c4) {
		t.Fatalf("marker absent: %v %v", err, exists(c4))
	}
	// A failed post keeps it and the later ones pending, in order.
	os.WriteFile(filepath.Join(dir, "comment-fail"), nil, 0o644)
	c5, c6 := file("5.json"), file("6.json")
	if err := run(job{path: c5, p: pending{ID: "e5", Ref: "b/1"}}, job{path: c6, p: pending{ID: "e6", Ref: "b/1"}}); err == nil || calls() != "comment b/1" || !exists(c5) || !exists(c6) {
		t.Fatalf("failed post: %v", err)
	}
	os.Remove(filepath.Join(dir, "comment-fail"))
	// A hanging call is killed after the timeout.
	os.WriteFile(filepath.Join(dir, "hang"), nil, 0o644)
	start := time.Now()
	if err := run(job{path: c5, p: pending{ID: "e5", Ref: "b/1"}}); err == nil || time.Since(start) > 4*time.Second || !exists(c5) {
		t.Fatalf("hang: %v after %s", err, time.Since(start))
	}
}

func TestNotifierNeverWaitsForTheCLI(t *testing.T) {
	dir, env := fakeNotifier(t)
	os.WriteFile(filepath.Join(dir, "hang"), nil, 0o644)
	state := t.TempDir()
	a := ev(t, 1, model.TrainSubject("train/0.7.9"), model.TrainLanded{})
	logEvents(t, state, a)
	s := NewNotifier(policy.NotifierSink{Bind: map[string]string{"0.7.9": "b/1"}, Timeout: policy.Duration(time.Second)}, state, env)
	start := time.Now()
	if err := s.Emit([]model.Event{a}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Emit waited %s for a hanging gtrain-notify", took)
	}
	if strings.Join(pendingSeqs(t, state), ",") != "1" || cursor(t, state) != "1" {
		t.Fatalf("pending %v cursor %s", pendingSeqs(t, state), cursor(t, state))
	}
	missing := NewNotifier(policy.NotifierSink{Bind: map[string]string{"0.7.9": "b/1"}}, t.TempDir(), []string{"PATH=" + t.TempDir()})
	logEvents(t, missing.StateDir, a)
	if err := missing.Emit([]model.Event{a}); err == nil || !strings.Contains(err.Error(), "gtrain-notify") {
		t.Fatalf("missing CLI: %v", err)
	}
}
