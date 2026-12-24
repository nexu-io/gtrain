package assembly_test

import (
	"os"
	"testing"

	"github.com/nexu-io/gtrain/internal/rules"
)

func TestReplayCommandLeavesTheLogAlone(t *testing.T) {
	f, _, _ := stacked(t)
	f.spawn("c", "train/0.1", "train/0.1", map[string]string{"c.txt": "c\n"})
	f.must("board", "c", "--train", "0.1") // derives a train.stale
	before, err := os.ReadFile(f.l.EventsPath())
	if err != nil {
		t.Fatal(err)
	}

	expect(t, f.must("replay", "--rules", "1"), 0, "1 derived event(s) in the log, 1 under rules 1.", "No difference.")
	res := f.must("replay", "--rules", "1", "--json")
	var d rules.Diff
	decodeJSON(t, res.Stdout, &d)
	if !d.Empty() || d.To != 1 || d.Derived != [2]int{1, 1} {
		t.Fatalf("diff = %+v", d)
	}
	after, err := os.ReadFile(f.l.EventsPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("replay wrote the log")
	}
}
