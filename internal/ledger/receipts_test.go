package ledger

import (
	"errors"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
)

func receipt(content, check, def, input string, res model.Result) *model.Receipt {
	return &model.Receipt{Kind: model.ReceiptCheck, Check: check, DefHash: def, Content: content, InputKey: input, Result: res,
		Subject: model.UnitSubject("u1")}
}

func TestReceiptsAreWriteOnceAndLatestWins(t *testing.T) {
	l := newLedger(t)
	rs := l.Receipts()
	first := receipt("aaaaaaa", "go test", "d1", "k1", model.FAIL)
	if err := rs.Put(first); err != nil {
		t.Fatal(err)
	}
	if err := rs.Put(first); !errors.Is(err, ErrExists) {
		t.Fatalf("rewrite: %v", err)
	}
	second := receipt("aaaaaaa", "go test", "d1", "k1", model.PASS)
	if err := rs.Put(second); err != nil {
		t.Fatal(err)
	}
	// "go-test" shares the slug of "go test" but is another check.
	other := receipt("aaaaaaa", "go-test", "d9", "", model.FAIL)
	if err := rs.Put(other); err != nil {
		t.Fatal(err)
	}
	got, err := rs.Latest("aaaaaaa", "go test")
	if err != nil || got == nil || got.ID != second.ID || got.Result != model.PASS {
		t.Fatalf("latest: %+v %v", got, err)
	}
	if got, _ := rs.Latest("bbbbbbb", "go test"); got != nil {
		t.Fatal("receipt leaked to other content")
	}
	if got, _ := rs.Get("aaaaaaa", "go test", first.ID); got == nil || got.Result != model.FAIL {
		t.Fatal("first receipt lost")
	}
	if all, _ := rs.List("aaaaaaa"); len(all) != 3 {
		t.Fatalf("list: %d", len(all))
	}
}

func TestReceiptReuseByInput(t *testing.T) {
	rs := newLedger(t).Receipts()
	a := receipt("aaaaaaa", "go", "d1", "k1", model.PASS)
	b := receipt("bbbbbbb", "go", "d1", "k1", model.PASS)
	c := receipt("ccccccc", "go", "d2", "k1", model.PASS)
	for _, rc := range []*model.Receipt{a, b, c} {
		if err := rs.Put(rc); err != nil {
			t.Fatal(err)
		}
	}
	got, err := rs.LatestByInput("go", "d1", "k1")
	if err != nil || got == nil || got.ID != b.ID || got.Content != "bbbbbbb" {
		t.Fatalf("by input: %+v %v", got, err)
	}
	if got, _ := rs.LatestByInput("go", "d3", "k1"); got != nil {
		t.Fatal("changed definition reused a receipt")
	}
}

func TestReceiptValidation(t *testing.T) {
	rs := newLedger(t).Receipts()
	for name, rc := range map[string]*model.Receipt{
		"content": receipt("not-a-hash", "go", "d", "", model.PASS),
		"check":   receipt("aaaaaaa", "", "d", "", model.PASS),
		"result":  receipt("aaaaaaa", "go", "d", "", "OK"),
		"def":     receipt("aaaaaaa", "go", "", "", model.PASS),
	} {
		if err := rs.Put(rc); err == nil {
			t.Errorf("%s: invalid receipt stored", name)
		}
	}
}

// Source finds the run behind a pass carried forward to other content.
func TestReceiptSource(t *testing.T) {
	rs := newLedger(t).Receipts()
	ran := receipt("aaaaaaa", "go", "d1", "k1", model.PASS)
	ran.Elapsed = 1.5
	if err := rs.Put(ran); err != nil {
		t.Fatal(err)
	}
	carried := receipt("bbbbbbb", "go", "d1", "k1", model.PASS)
	carried.ReusedFrom = ran.ID
	lost := receipt("ccccccc", "go", "d1", "k1", model.PASS)
	lost.ReusedFrom = "gone"
	for _, rc := range []*model.Receipt{carried, lost} {
		if err := rs.Put(rc); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := rs.Source(ran); err != nil || got != ran {
		t.Fatalf("a run is its own source: %+v %v", got, err)
	}
	if got, err := rs.Source(carried); err != nil || got == nil || got.ID != ran.ID || got.Elapsed != 1.5 {
		t.Fatalf("source of a carried pass: %+v %v", got, err)
	}
	if got, err := rs.Source(lost); err != nil || got != nil {
		t.Fatalf("source that is gone: %+v %v", got, err)
	}
}

func TestReceiptListByInputPreservesEarlierPassesAfterFailure(t *testing.T) {
	rs := newLedger(t).Receipts()
	pass := receipt("aaaaaaa", "go", "d1", "k1", model.PASS)
	fail := receipt("bbbbbbb", "go", "d1", "k1", model.FAIL)
	other := receipt("ccccccc", "go", "d2", "k1", model.PASS)
	for _, rc := range []*model.Receipt{pass, fail, other} {
		if err := rs.Put(rc); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := rs.LatestByInput("go", "d1", "k1")
	if err != nil || latest == nil || latest.Result != model.FAIL {
		t.Fatalf("LatestByInput = %+v, %v; want FAIL", latest, err)
	}
	all, err := rs.ListByInput("go", "d1", "k1")
	if err != nil || len(all) != 2 {
		t.Fatalf("ListByInput = %+v, %v; want 2 receipts", all, err)
	}
	if all[0].ID != pass.ID || all[0].Result != model.PASS || all[1].ID != fail.ID || all[1].Result != model.FAIL {
		t.Fatalf("ListByInput order/results = %+v", all)
	}
}
