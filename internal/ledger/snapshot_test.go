package ledger

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

func TestAppendRestoresCheckpointAndPreservesIds(t *testing.T) {
	l := newLedger(t)
	ev := started("train/checkpoint")
	ev.ID = model.NewID()
	initial, err := l.Append(ev, testDerive)
	if err != nil {
		t.Fatal(err)
	}
	root := initial.Events[0]
	if _, err := l.Project(true); err != nil {
		t.Fatal(err)
	}
	if l.readSnapshot() == nil {
		t.Fatal("checkpoint missing")
	}
	l, _ = Open(l.Dir)
	c, err := l.Append(root, nil)
	if err != nil || c.Written || !reflect.DeepEqual(c.Events[0], root) {
		t.Fatalf("original root and derived payloads: %v %+v", err, c)
	}
	d := unitCreated("duplicate")
	d.ID = root.Derived[1].ID
	if _, err := l.Append(d, nil); err == nil {
		t.Fatal("accepted old derived id as root")
	}
	d.ID = model.NewID()
	if _, err := l.Append(d, func(model.Event, *state.State) ([]model.Event, error) {
		return []model.Event{root.Derived[0]}, nil
	}); err == nil {
		t.Fatal("accepted old derived id in new cascade")
	}
	// A legacy writer can append to the JSONL without updating the checkpoint.
	tail := unitCreated("legacy")
	tail.ID, tail.Seq, tail.At = model.NewID(), 4, root.At
	b, _ := json.Marshal(tail)
	f, err := os.OpenFile(l.EventsPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(b, []byte("\n{partial")...)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	c, err = l.Update(func(s *state.State) (*model.Event, error) {
		if s.Seq != 4 || s.Units["legacy"] == nil {
			t.Fatalf("missing tail: %d", s.Seq)
		}
		return &d, nil
	}, nil)
	if err != nil || !c.Written || c.State.Seq != 5 {
		t.Fatalf("update: %+v %v", c, err)
	}
	evs, err := l.Read()
	if err != nil || len(evs) != 3 {
		t.Fatalf("log after tail repair: %d %v", len(evs), err)
	}
}

func TestDamagedCheckpointRebuildsBeforeWrite(t *testing.T) {
	l := newLedger(t)
	if _, err := l.Append(started("train/first"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Project(true); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(l.SnapshotPath())
	if err != nil {
		t.Fatal(err)
	}
	// Still valid JSON with an incorrect projected train name.
	damaged := bytes.ReplaceAll(b, []byte("train/first"), []byte("train/wrong"))
	if bytes.Equal(b, damaged) || !json.Valid(damaged) {
		t.Fatal("invalid fixture")
	}
	if err := os.WriteFile(l.SnapshotPath(), damaged, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := l.Append(unitCreated("later"), nil)
	if err != nil || c.State.Train("first") == nil || c.State.Train("wrong") != nil {
		t.Fatalf("damaged checkpoint changed a write: %+v %v", c, err)
	}
}

func TestIndependentWritersCatchUpCheckpointUnderLock(t *testing.T) {
	l := newLedger(t)
	if _, err := l.Append(started("train/base"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Project(true); err != nil {
		t.Fatal(err)
	}
	const n = 15
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local, _ := Open(l.Dir)
			_, err := local.Update(func(s *state.State) (*model.Event, error) {
				ev := unitCreated(fmt.Sprintf("u%d", s.Seq))
				return &ev, nil
			}, nil)
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	st, err := l.State()
	if err != nil || st.Seq != n+1 || len(st.Units) != n {
		t.Fatalf("lost updates: %v %v", st, err)
	}
}

// A reader starting while write is between Write and Sync cannot publish
// those bytes. The retried batch deliberately has the same final ID and
// offsets as the abandoned one.
func TestCheckpointUsesOnlyCommittedPrefixAfterRollback(t *testing.T) {
	l := newLedger(t)
	peer, _ := Open(l.Dir)
	anchor := unitCreated("anchor")
	anchor.ID = model.NewID()
	injected := errors.New("fail before sync")
	startedProject := make(chan struct{})
	projected := make(chan error, 1)
	l.write = func(f *os.File, b []byte) (int, error) {
		n, err := f.Write(b)
		if err != nil {
			return n, err
		}
		go func() {
			close(startedProject)
			_, err := peer.Project(true)
			projected <- err
		}()
		<-startedProject
		// The refresher must wait for the in-flight commit to finish.
		select {
		case err := <-projected:
			t.Errorf("refresh returned before the commit outcome: %v", err)
			projected <- err
		case <-time.After(100 * time.Millisecond):
		}
		return n, injected
	}
	if _, err := l.AppendAll([]model.Event{started("train/lost"), anchor}, nil); !errors.Is(err, injected) {
		t.Fatalf("expected rollback: %v", err)
	}
	l.write = nil
	if err := <-projected; err != nil {
		t.Fatal(err)
	}
	if _, err := l.AppendAll([]model.Event{started("train/kept"), anchor}, nil); err != nil {
		t.Fatal(err)
	}
	seal := model.MustNew(model.TrainSubject("train/lost"), model.TrainSealed{})
	seal.Actor = agent
	if _, err := peer.Append(seal, nil); err == nil {
		t.Fatal("sealed a train that rolled back")
	}
}

func TestFailedCheckpointPublicationKeepsCommitAndRecovers(t *testing.T) {
	l := newLedger(t)
	if err := os.MkdirAll(l.SnapshotPath(), 0700); err != nil {
		t.Fatal(err)
	}
	ev := started("train/cached")
	ev.ID = model.NewID()
	large := model.MustNew(ev.Subject, model.TrainStale{Reason: strings.Repeat("x", checkpointInterval)})
	large.Actor = agent
	c, err := l.AppendAll([]model.Event{ev, large}, nil)
	if err != nil || !c.Written || c.State.Seq != 2 {
		t.Fatalf("lost committed batch: %v %v", c, err)
	}
	root := c.Events[0]
	if err := os.Remove(l.SnapshotPath()); err != nil {
		t.Fatal(err)
	}
	peer, _ := Open(l.Dir)
	c, err = peer.Append(unitCreated("after"), nil)
	if err != nil || !c.Written || c.State.Seq != 3 || peer.readSnapshot() == nil {
		t.Fatalf("failed recovery: %v %v", c, err)
	}
	c, err = peer.Append(ev, nil)
	if err != nil || c.Written || !reflect.DeepEqual(c.Events[0], root) {
		t.Fatalf("duplicate after recovery: %v %v", c, err)
	}
}

func TestMalformedTailReportsAbsoluteOffset(t *testing.T) {
	l := newLedger(t)
	if _, err := l.Append(started("train/offset"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Project(true); err != nil {
		t.Fatal(err)
	}
	offset := size(t, l)
	f, err := os.OpenFile(l.EventsPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{broken}\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := l.Append(unitCreated("unused"), nil); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("at byte %d:", offset)) {
		t.Fatalf("wrong log location: %v", err)
	}
}

func TestCheckpointPartialTailRollback(t *testing.T) {
	l := newLedger(t)
	peer, _ := Open(l.Dir)
	if _, err := l.Append(unitCreated("before"), nil); err != nil {
		t.Fatal(err)
	}
	committed := size(t, l)
	f, err := os.OpenFile(l.EventsPath(), os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.WriteString("{" + strings.Repeat("x", 8192)); err != nil {
		t.Fatal(err)
	}
	info, end, err := peer.committedPrefix(f)
	if err != nil || end != committed {
		t.Fatalf("captured partial tail: end=%d want %d err=%v", end, committed, err)
	}
	anchor := unitCreated("anchor")
	anchor.ID = model.NewID()
	injected := errors.New("fail before sync")
	l.write = func(file *os.File, b []byte) (int, error) {
		n, err := file.Write(b)
		if err != nil {
			return n, err
		}
		// Finish the refresher that captured its boundary before the crash
		// tail was replaced. It must not fold this uncommitted replacement.
		s, _, err := catchUp(f, peer.readSnapshot(), info, end)
		if err != nil {
			return n, err
		}
		if err = s.save(peer); err != nil {
			return n, err
		}
		return n, injected
	}
	if _, err = l.AppendAll([]model.Event{started("train/lost"), anchor}, nil); !errors.Is(err, injected) {
		t.Fatalf("rollback: %v", err)
	}
	l.write = nil
	if _, err = l.AppendAll([]model.Event{started("train/kept"), anchor}, nil); err != nil {
		t.Fatal(err)
	}
	seal := model.MustNew(model.TrainSubject("train/lost"), model.TrainSealed{})
	seal.Actor = agent
	if _, err = peer.Append(seal, nil); err == nil {
		t.Fatal("sealed rolled-back train")
	}
	if st, err := l.State(); err != nil || st.Train("kept") == nil || st.Train("lost") != nil {
		t.Fatalf("full replay: %v %v", st, err)
	}
}
