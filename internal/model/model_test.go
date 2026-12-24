package model

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestSubjectJSONRoundTrip(t *testing.T) {
	for _, s := range []Subject{UnitSubject("billing-retry"), TrainSubject("train/0.7.16"), ContractSubject("train/0.7.16"), CaseSubject("C-1"), RepoSubject()} {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var got Subject
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if got != s {
			t.Fatalf("round trip %s: got %#v", b, got)
		}
	}
	if string(mustJSON(t, TrainSubject("train/0.7.16"))) != `"train:train/0.7.16"` {
		t.Fatal("train subject must encode as kind:name")
	}
	for _, bad := range []string{`""`, `"unit"`, `"unit:"`, `"bogus:x"`, `"repo:x"`} {
		var s Subject
		if json.Unmarshal([]byte(bad), &s) == nil {
			t.Errorf("%s: expected error", bad)
		}
	}
}

func TestIdentity(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }

	id, err := ResolveIdentity("", get)
	if err != nil || id.Known() || id.Actor() != ActorUnidentified {
		t.Fatalf("no identity: %+v %v", id, err)
	}
	env["GTRAIN_NOTIFY_AS"] = "agent:codex-0000bbbb"
	env["TRAIN_AS"] = "  "
	id, _ = ResolveIdentity("", get)
	if id.Label != "agent:codex-0000bbbb" || id.Source != "GTRAIN_NOTIFY_AS" || !id.IsAgent() {
		t.Fatalf("GTRAIN_NOTIFY_AS fallback: %+v", id)
	}
	env["TRAIN_AS"] = "agent:claude-aaaa0002"
	id, _ = ResolveIdentity("", get)
	if id.Source != "TRAIN_AS" || id.Tool() != "claude" || id.Session() != "aaaa0002" {
		t.Fatalf("TRAIN_AS: %+v", id)
	}
	id, _ = ResolveIdentity("tester", get)
	if id.Kind != Human || id.Actor() != "tester" || id.Source != "--as" {
		t.Fatalf("--as human: %+v", id)
	}
	if _, err := ResolveIdentity("agent:codex", get); err == nil {
		t.Fatal("agent label without session id must be rejected")
	}
	for _, reserved := range []string{"system", "unidentified", "import:python", "review:x"} {
		if _, err := ParseIdentity(reserved); err == nil {
			t.Errorf("%s must be reserved", reserved)
		}
	}
	id, _ = ParseIdentity("agent:my-tool-1234abcd")
	if id.Tool() != "my-tool" {
		t.Fatalf("tool with hyphen: %q", id.Tool())
	}
}

func TestNewIDIsUUIDv7AndOrdered(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	a := newIDAt(time.UnixMilli(1_700_000_000_000))
	b := newIDAt(time.UnixMilli(1_700_000_000_001))
	if !re.MatchString(a) || !re.MatchString(b) {
		t.Fatalf("not UUIDv7: %s %s", a, b)
	}
	if !(a < b) {
		t.Fatalf("ids must sort by time: %s >= %s", a, b)
	}
	if NewID() == NewID() {
		t.Fatal("ids must be unique")
	}
	if DerivedID("c", "rule", 2) != "c/rule/2" {
		t.Fatal("derived id format")
	}
}

func TestCatalogAndDecode(t *testing.T) {
	types := Types()
	if len(types) < 40 {
		t.Fatalf("catalog too small: %d", len(types))
	}
	for _, typ := range types {
		p, ok := NewPayload(typ)
		if !ok || p.EventType() != typ {
			t.Fatalf("%s: payload mismatch", typ)
		}
	}
	ev := MustNew(UnitSubject("u"), UnitJoined{Reach: "tmux 3"})
	got, err := Decode[UnitJoined](ev)
	if err != nil || got.Reach != "tmux 3" {
		t.Fatalf("decode: %+v %v", got, err)
	}
	if _, err := Decode[UnitCreated](ev); err == nil {
		t.Fatal("decoding into the wrong payload type must fail")
	}
	anyP, err := DecodeAny(ev)
	if err != nil || anyP.(*UnitJoined).Reach != "tmux 3" {
		t.Fatalf("DecodeAny: %#v %v", anyP, err)
	}
	imported := MustNew(UnitSubject("u"), UnitJoined{Meta: Meta{Imported: true}})
	if !strings.Contains(string(imported.Data), `"imported":true`) {
		t.Fatalf("Meta must flatten into data: %s", imported.Data)
	}
}

func TestValidate(t *testing.T) {
	ev := MustNew(UnitSubject("u"), UnitJoined{})
	if ev.Validate() == nil {
		t.Fatal("an event without id/seq/at/actor must not validate")
	}
	ev.ID, ev.Seq, ev.At, ev.Actor = NewID(), 1, FormatTime(time.Now()), "agent:codex-0000bbbb"
	if err := ev.Validate(); err != nil {
		t.Fatal(err)
	}
	ev.Content = "not-a-hash"
	if ev.Validate() == nil {
		t.Fatal("content must be a hash")
	}
}

func TestResultsAndTimes(t *testing.T) {
	if Worst() != UNKNOWN || Worst(PASS, PASS) != PASS || Worst(PASS, UNKNOWN) != UNKNOWN || Worst(UNKNOWN, FAIL) != FAIL {
		t.Fatal("Worst aggregation")
	}
	if PASS.ExitCode() != 0 || FAIL.ExitCode() != 1 || UNKNOWN.ExitCode() != 2 {
		t.Fatal("exit codes")
	}
	if PyTime("2026-11-12T09:42:38.123456789Z") != "2026-11-12T09:42:38Z" {
		t.Fatal("PyTime")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
