package assembly_test

import (
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
)

// stacked boards a on train/0.1, starts train/0.2 on it and boards b there.
func stacked(t *testing.T) (*fx, string, string) {
	f := newFx(t)
	t1 := f.start("0.1", "")
	f.spawn("a", t1, "origin/main", map[string]string{"a.txt": "a\n"})
	f.must("board", "a")
	t2 := f.start("0.2", t1)
	f.spawn("b", t2, t2, map[string]string{"b.txt": "b\n"})
	f.must("board", "b", "--train", "0.2")
	return f, t1, t2
}

func TestStackedTrainIsMarkedStaleAndRestacksOntoItsParent(t *testing.T) {
	f, t1, t2 := stacked(t)
	if r := f.state().Train(t2).StaleReason; r != "" {
		t.Fatalf("fresh stacked train is stale: %s", r)
	}
	f.spawn("c", t1, t1, map[string]string{"c.txt": "c\n"})
	f.spawn("d", t1, "origin/main", map[string]string{"d.txt": "d\n"})
	f.must("board", "c", "d", "--train", "0.1")

	stale := f.events(model.TypeTrainStale)
	if len(stale) != 2 || stale[0].Actor != model.ActorSystem {
		t.Fatalf("train.stale events = %+v", stale)
	}
	if r := f.state().Train(t2).StaleReason; r != "2 commit(s) behind train/0.1" {
		t.Fatalf("stale reason = %q", r)
	}
	if f.hasFile(t2, "c.txt") {
		t.Fatal("marking replayed the stacked train")
	}

	res := f.must("restack", "0.2")
	expect(t, res, 0, "Restacked train/0.2 onto train/0.1 (")
	st := f.state()
	tr2 := st.Train(t2)
	if tr2.StaleReason != "" || tr2.BaseSHA != f.r.RevParse(t1) || tr2.ParentTrain != t1 {
		t.Fatalf("train/0.2 after restack = %+v", tr2)
	}
	for _, p := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		if !f.hasFile(t2, p) {
			t.Fatalf("%s missing on train/0.2", p)
		}
	}
	// The restack rewrote train/0.2; nothing is stacked on it.
	if n := len(f.events(model.TypeTrainStale)); n != 2 {
		t.Fatalf("%d train.stale events", n)
	}
}

func TestRestackAfterTheParentLandedClearsTheParent(t *testing.T) {
	f, t1, t2 := stacked(t)
	f.r.Git("push", "-q", "origin", t1+":main")
	f.commit(model.TrainSubject(t1), model.TrainLanded{Units: []string{"a"}})
	if r := f.state().Train(t2).StaleReason; r != "train/0.1 landed" {
		t.Fatalf("stale reason = %q", r)
	}

	expect(t, f.must("restack", "0.2"), 0, "Restacked train/0.2 onto origin/main (")
	tr2 := f.state().Train(t2)
	if tr2.ParentTrain != "" || tr2.Base != "origin/main" || tr2.BaseSHA != f.r.RevParse("origin/main") || tr2.StaleReason != "" {
		t.Fatalf("train/0.2 = %+v", tr2)
	}
	if !f.hasFile(t2, "a.txt") || !f.hasFile(t2, "b.txt") {
		t.Fatal("restacked train lost content")
	}
}

func TestRestackOntoAnExplicitRef(t *testing.T) {
	f := newFx(t)
	tr := f.start("0.1", "")
	f.spawn("a", tr, "origin/main", map[string]string{"a.txt": "a\n"})
	f.must("board", "a")
	f.r.Commit(f.r.Root, map[string]string{"up.txt": "up\n"}, "chore: upstream moves")
	f.r.Git("push", "-q", "origin", "main")

	expect(t, f.run("restack", "--onto", "origin/nope"), 1, "cannot resolve git commit ref: origin/nope")
	expect(t, f.must("restack", "--onto", "origin/main"), 0, "Restacked train/0.1 onto origin/main (")
	if !f.hasFile(tr, "up.txt") || !f.hasFile(tr, "a.txt") {
		t.Fatal("train not on the moved base")
	}
	if got := f.state().Train(tr).BaseSHA; got != f.r.RevParse("origin/main") {
		t.Fatalf("base_sha = %s", got)
	}
}
