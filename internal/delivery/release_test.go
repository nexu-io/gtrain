package delivery

import "testing"

func TestNextRelease(t *testing.T) {
	tags := ReleaseTags([]string{"v0.7.9", "v2.3.12", "v2.3.12a", "v0.7.10", "v1.2.3.4", "v0.0.1", "archive/x", "v2.3.13-rc.1", "w0.9.0"}, "v")
	if len(tags) != 5 {
		t.Fatalf("release tags %v", tags)
	}
	next, latest, ok := NextRelease(tags)
	if !ok || latest.String() != "2.3.12a" || next.String() != "2.3.13" {
		t.Fatalf("next %s latest %s ok %v", next, latest, ok)
	}
	if _, _, ok := NextRelease(ReleaseTags([]string{"v1.2.3.4"}, "v")); ok {
		t.Fatal("a four-part tag is not a release")
	}
	a, _ := ParseVersion("0.7.9")
	b, _ := ParseVersion("0.7.10")
	if !a.Less(b) || b.Less(a) {
		t.Fatal("numeric order")
	}
}
