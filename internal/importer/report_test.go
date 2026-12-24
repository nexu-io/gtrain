package importer

import (
	"reflect"
	"testing"
)

func TestParseReport(t *testing.T) {
	long := ""
	for i := 0; i < 250; i++ {
		long += "é"
	}
	for _, tc := range []struct {
		name, text string
		want       report
	}{
		{"empty file", "", report{verdict: "incomplete", summary: "Review completed"}},
		{"plain pass", "Looks fine.\n\nVERDICT: PASS\n", report{verdict: "pass", summary: "Looks fine."}},
		{"decorated block", "## Findings\nFINDING: P1 | a.go:3 | bad\n\n**VERDICT: BLOCK**\n", report{verdict: "block", summary: "## Findings"}},
		{"verdict too early", "VERDICT: PASS\n1\n2\n3\n4\n5\n6\n7\n8\n", report{verdict: "incomplete", summary: "1"}},
		{"last verdict wins", "x\nVERDICT: PASS\n`VERDICT: BLOCK`\n", report{verdict: "block", summary: "x"}},
		{"carriage returns", "first\r\nsecond\rVERDICT: PASS", report{verdict: "pass", summary: "first"}},
		{"summary cut at 200 runes", long + "\nVERDICT: PASS", report{verdict: "pass", summary: long[:400]}},
		{"record file", "# L1 Review Round 2 (rose @ abc)\n\nReviewer: opus\nReviewed commit: abc\nSummary: all good\n\nVERDICT: PASS\n",
			report{verdict: "pass", summary: "all good", reviewer: "opus", recorded: true}},
		{"dual review", "# Review by codex:gpt-example\n\nok\n\n# Review by claude:opus\n\nok\n\nVERDICT: BLOCK\n",
			report{verdict: "block", summary: "# Review by codex:gpt-example", reviewer: "codex:gpt-example + claude:opus"}},
	} {
		if got := parseReport(tc.text); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestHistoryIDIsDeterministicAndTimeOrdered(t *testing.T) {
	a := historyID(mustTime(t, "2026-11-11T10:00:00Z"), "k")
	if a != historyID(mustTime(t, "2026-11-11T10:00:00Z"), "k") {
		t.Fatal("same fact, different id")
	}
	if a == historyID(mustTime(t, "2026-11-11T10:00:00Z"), "k2") {
		t.Fatal("different facts, same id")
	}
	b := historyID(mustTime(t, "2026-11-11T10:00:01Z"), "a")
	if !(a < b) {
		t.Fatalf("ids must sort by time: %s !< %s", a, b)
	}
	if a[14] != '7' {
		t.Fatalf("not a UUIDv7: %s", a)
	}
}
