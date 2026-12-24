package ledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

const agent = "agent:claude-abcd1234"

func newLedger(t *testing.T) *Ledger {
	t.Helper()
	l, err := Open(filepath.Join(t.TempDir(), "train"))
	if err != nil {
		t.Fatal(err)
	}
	l.Now = func() time.Time { return time.Date(2026, 11, 12, 8, 0, 0, 0, time.UTC) }
	return l
}

func started(name string) model.Event {
	ev := model.MustNew(model.TrainSubject(name), model.TrainStarted{Base: "origin/main", BaseSHA: "aaaaaaa"})
	ev.Actor, ev.Rules = agent, 1
	return ev
}

func unitCreated(name string) model.Event {
	ev := model.MustNew(model.UnitSubject(name), model.UnitCreated{Branch: name})
	ev.Actor, ev.Rules = agent, 1
	return ev
}

func size(t *testing.T, l *Ledger) int64 {
	t.Helper()
	info, err := os.Stat(l.EventsPath())
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

// derive: train.started -> train.stale (rule "a"); train.stale -> train.sealed (rule "b").
func testDerive(cause model.Event, st *state.State) ([]model.Event, error) {
	switch cause.Type {
	case model.TypeTrainStarted:
		d := model.MustNew(cause.Subject, model.TrainStale{Reason: "derived"})
		d.ID = model.DerivedID(cause.ID, "a", 1)
		return []model.Event{d}, nil
	case model.TypeTrainStale:
		if st.Train(cause.Subject.Name).StaleReason != "derived" {
			return nil, fmt.Errorf("derive saw a projection without its cause")
		}
		d := model.MustNew(cause.Subject, model.TrainSealed{Auto: true})
		d.ID = model.DerivedID(cause.ID, "b", 1)
		return []model.Event{d}, nil
	}
	return nil, nil
}

func TestAppendNestsDerivedEventsWithConsecutiveSeq(t *testing.T) {
	l := newLedger(t)
	if _, err := l.Append(unitCreated("u0"), nil); err != nil {
		t.Fatal(err)
	}
	c, err := l.Append(started("train/t1"), testDerive)
	if err != nil {
		t.Fatal(err)
	}
	root := c.Events[0]
	if !c.Written || root.Seq != 2 || len(root.Derived) != 2 {
		t.Fatalf("commit: %+v", c)
	}
	d1, d2 := root.Derived[0], root.Derived[1]
	if d1.Seq != 3 || d2.Seq != 4 || d1.Cause != root.ID || d2.Cause != d1.ID || d1.Actor != model.ActorSystem || d2.Rules != 1 {
		t.Fatalf("derived: %+v %+v", d1, d2)
	}
	if d1.ID != root.ID+"/a/1" || d1.At != root.At || root.At != "2026-11-12T08:00:00Z" {
		t.Fatalf("ids/time: %s %s", d1.ID, root.At)
	}
	evs, err := l.Read()
	if err != nil || len(evs) != 2 || len(evs[1].Derived) != 2 {
		t.Fatalf("read: %v %d", err, len(evs))
	}
	st, err := l.State()
	if err != nil {
		t.Fatal(err)
	}
	if tr := st.Train("t1"); tr == nil || !tr.Sealed() || st.Seq != 4 {
		t.Fatalf("projection: %+v seq=%d", tr, st.Seq)
	}
	if c.State.Seq != 4 {
		t.Fatalf("commit state seq %d", c.State.Seq)
	}
}

func TestDuplicateRootIsANoOp(t *testing.T) {
	l := newLedger(t)
	ev := started("train/t1")
	ev.ID = model.NewID()
	if _, err := l.Append(ev, nil); err != nil {
		t.Fatal(err)
	}
	before := size(t, l)
	c, err := l.Append(ev, nil)
	if err != nil || c.Written || c.Events[0].Seq != 1 || size(t, l) != before {
		t.Fatalf("duplicate: %v %+v", err, c)
	}
}

func TestFoldErrorRefusesTheWrite(t *testing.T) {
	l := newLedger(t)
	ev := model.MustNew(model.UnitSubject("ghost"), model.UnitBoarded{Train: "train/none"})
	ev.Actor = agent
	if _, err := l.Append(ev, nil); err == nil {
		t.Fatal("event that cannot apply was written")
	}
	if size(t, l) != 0 {
		t.Fatal("log changed")
	}
	bad := started("train/t1")
	bad.Actor = ""
	if _, err := l.Append(bad, nil); err == nil {
		t.Fatal("invalid envelope written")
	}
}

func TestAppendAllIsAtomic(t *testing.T) {
	l := newLedger(t)
	dup := started("train/t1")
	if _, err := l.AppendAll([]model.Event{started("train/t1"), dup}, nil); err == nil {
		t.Fatal("second start of the same train accepted")
	}
	if size(t, l) != 0 {
		t.Fatal("partial batch written")
	}
	c, err := l.AppendAll([]model.Event{started("train/t1"), unitCreated("u1")}, nil)
	if err != nil || len(c.Events) != 2 || c.Events[1].Seq != 2 {
		t.Fatalf("batch: %v", err)
	}
}

func TestReadersIgnoreAPartialTailAndWritersDropIt(t *testing.T) {
	l := newLedger(t)
	if _, err := l.Append(started("train/t1"), nil); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(l.EventsPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"id":"half`)
	f.Close()
	evs, err := l.Read()
	if err != nil || len(evs) != 1 {
		t.Fatalf("read with partial tail: %v %d", err, len(evs))
	}
	if _, err := l.Append(unitCreated("u1"), nil); err != nil {
		t.Fatal(err)
	}
	evs, err = l.Read()
	if err != nil || len(evs) != 2 || evs[1].Seq != 2 {
		t.Fatalf("after append: %v %d", err, len(evs))
	}
}

func TestFailedWriteTruncatesBack(t *testing.T) {
	l := newLedger(t)
	if _, err := l.Append(started("train/t1"), nil); err != nil {
		t.Fatal(err)
	}
	before := size(t, l)
	l.write = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b[:len(b)/2])
		return n, errors.New("disk full")
	}
	if _, err := l.Append(unitCreated("u1"), nil); err == nil {
		t.Fatal("failed write reported success")
	}
	if size(t, l) != before {
		t.Fatalf("size %d want %d", size(t, l), before)
	}
	l.write = nil
	if c, err := l.Append(unitCreated("u1"), nil); err != nil || c.Events[0].Seq != 2 {
		t.Fatalf("append after failure: %v", err)
	}
}

func TestUpdateSeesStateAndMayWriteNothing(t *testing.T) {
	l := newLedger(t)
	if _, err := l.Append(started("train/t1"), nil); err != nil {
		t.Fatal(err)
	}
	c, err := l.Update(func(st *state.State) (*model.Event, error) {
		if st.Train("t1") == nil {
			return nil, errors.New("no train")
		}
		return nil, nil
	}, nil)
	if err != nil || c.Written {
		t.Fatalf("nil update: %v", err)
	}
	c, err = l.Update(func(st *state.State) (*model.Event, error) {
		ev := model.MustNew(model.TrainSubject(st.Train("t1").Branch), model.TrainSealed{})
		ev.Actor = agent
		return &ev, nil
	}, nil)
	if err != nil || !c.Written || !c.State.Train("t1").Sealed() {
		t.Fatalf("update: %v", err)
	}
}

func TestConcurrentWritersGetDistinctConsecutiveSeq(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "train")
	const writers, each = 8, 10
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			l, _ := Open(dir) // separate lock file descriptions
			for i := 0; i < each; i++ {
				if _, err := l.Append(unitCreated(fmt.Sprintf("u%d-%d", w, i)), nil); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	l, _ := Open(dir)
	evs, err := l.Read()
	if err != nil || len(evs) != writers*each {
		t.Fatalf("read: %v %d", err, len(evs))
	}
	for i, ev := range evs {
		if ev.Seq != int64(i+1) {
			t.Fatalf("line %d has seq %d", i, ev.Seq)
		}
	}
}

func TestReadOnlyAccessCreatesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "train")
	l, _ := Open(dir)
	if st, err := l.State(); err != nil || len(st.Trains) != 0 {
		t.Fatal(err)
	}
	if rc, err := l.Receipts().Latest("abcdef1", "go"); err != nil || rc != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only access created %s", dir)
	}
}

func TestStateDir(t *testing.T) {
	r := testutil.NewRepo(t)
	dir, err := StateDir(r.Root, r.Env())
	if err != nil || dir != r.StateDir {
		t.Fatalf("override: %q %v", dir, err)
	}
	var env []string
	for _, kv := range r.Env() {
		if k, _, _ := cut(kv); k != EnvStateDir {
			env = append(env, kv)
		}
	}
	wt := r.AddWorktree("u1", "u1", "main")
	dir, err = StateDir(wt, env)
	if err != nil || dir != filepath.Join(r.CommonDir(), "train") {
		t.Fatalf("common dir: %q %v", dir, err)
	}
}
