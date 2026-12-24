package admission

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
)

func (f *fixture) admitDeps() (AdmitDeps, *bytes.Buffer) {
	var out bytes.Buffer
	return AdmitDeps{State: f.st, Receipts: f.rc, Git: f.g, Env: f.r.Env(), LogDir: filepath.Join(f.r.StateDir, "logs"),
		Actor: "agent:test-00000000", Out: &out, Timeout: time.Minute}, &out
}

// casePolicy commits a policy declaring cases at the unit head.
func (f *fixture) casePolicy(t *testing.T, cases string, files map[string]string) {
	t.Helper()
	if files == nil {
		files = map[string]string{}
	}
	files[".train/policy"] = "judge_ref: v1\nacceptance:\n  cases:\n" + cases
	f.head = f.r.Commit(f.wt, files, "test: cases")
}

func TestAdmitByFaults(t *testing.T) {
	f := newFixture(t)
	d, out := f.admitDeps()
	r, err := Admit(context.Background(), d, AdmitRequest{Case: "c1", Unit: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Admitted() || r.Run.Result != model.PASS || r.Event == nil || r.Admission.Method != model.AdmitFault || len(r.Admission.Faults) != 2 {
		t.Fatalf("%+v %+v\n%s", r, r.Admission, out)
	}
	for _, fr := range r.Admission.Faults {
		if !fr.Caught {
			t.Fatalf("fault %+v\n%s", fr, out)
		}
	}
	ev := r.Event
	if ev.Type != model.TypeCaseAdmitted || ev.Subject != model.CaseSubject("c1") || ev.Content != f.tree(f.head) || r.Admission.Unit != "u1" {
		t.Fatalf("event %+v", ev)
	}
	rc, err := f.rc.Latest(f.tree(f.head), judge.CaseCheck("c1"))
	if err != nil || rc == nil || rc.Result != model.PASS || rc.DefHash != r.CaseHash || rc.Kind != model.ReceiptCase {
		t.Fatalf("the head run is the case's evidence: %+v %v", rc, err)
	}
	if st := f.r.GitIn(f.wt, "status", "--porcelain"); st != "" {
		t.Fatalf("the unit worktree was touched: %s", st)
	}
	if b, _ := os.ReadFile(filepath.Join(f.wt, "billing/retry.go")); string(b) != "ok\n" {
		t.Fatalf("the fault leaked into the worktree: %q", b)
	}

	// Recorded, a second admission reuses it.
	if err := f.st.Apply(withID(*ev, "adm-1")); err != nil {
		t.Fatal(err)
	}
	if r, err = Admit(context.Background(), d, AdmitRequest{Case: "c1", Unit: "u1"}); err != nil || r.Already == nil || r.Event != nil || !r.Admitted() {
		t.Fatalf("already: %+v %v", r, err)
	}
}

func withID(ev model.Event, id string) model.Event {
	ev.ID, ev.Seq = id, 1
	return ev
}

func TestAdmitRefusesFaultsTheCaseDoesNotCatch(t *testing.T) {
	f := newFixture(t)
	f.casePolicy(t, `    - id: c1
      run: sh tests/c1.sh
      harness: ["tests/c1.sh"]
      faults:
        - id: elsewhere
          edits: [{file: README.md, find: repo, replace: x}]
        - id: absent
          edits: [{file: billing/retry.go, find: nothing-like-this, replace: x}]
        - id: harness
          edits: [{file: tests/c1.sh, find: grep, replace: true}]
        - id: missing-file
          edits: [{file: billing/gone.go, find: a, replace: b}]
`, nil)
	d, out := f.admitDeps()
	r, err := Admit(context.Background(), d, AdmitRequest{Case: "c1", Unit: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Admitted() || r.Admission.OK || r.Event == nil {
		t.Fatalf("admitted without proof: %+v\n%s", r.Admission, out)
	}
	want := map[string]string{
		"elsewhere":    "the case passes with the fault injected",
		"absent":       "find text of the edit of billing/retry.go is not in the file",
		"harness":      "edits the harness file tests/c1.sh",
		"missing-file": "billing/gone.go does not exist",
	}
	for _, fr := range r.Admission.Faults {
		if fr.Caught || !strings.Contains(fr.Reason, want[fr.Fault]) {
			t.Fatalf("fault %+v, want reason %q", fr, want[fr.Fault])
		}
	}
	if b, _ := os.ReadFile(filepath.Join(f.wt, "README.md")); string(b) != "# repo\n" {
		t.Fatalf("worktree changed: %q", b)
	}
}

func TestAdmitNeedsAPassingHead(t *testing.T) {
	f := newFixture(t)
	f.casePolicy(t, `    - id: c1
      run: "false"
      harness: ["tests/c1.sh"]
      faults:
        - id: env
          env: {X: "1"}
`, nil)
	d, _ := f.admitDeps()
	r, err := Admit(context.Background(), d, AdmitRequest{Case: "c1", Unit: "u1"})
	if err != nil || r.Run.Result != model.FAIL || r.Event != nil || r.Admitted() {
		t.Fatalf("%+v %v", r, err)
	}
	f.casePolicy(t, "    - id: c1\n      run: sleep 5\n      harness: [tests/c1.sh]\n", nil)
	d.Timeout = 200 * time.Millisecond
	if r, err = Admit(context.Background(), d, AdmitRequest{Case: "c1", Unit: "u1"}); err != nil || r.Run.Result != model.UNKNOWN || !r.Run.TimedOut || r.Event != nil {
		t.Fatalf("timeout: %+v %v", r.Run, err)
	}
}

func TestAdmitByObservedFailure(t *testing.T) {
	f := newFixture(t)
	f.casePolicy(t, `    - id: c2
      run: sh tests/c2.sh
      covers: ["billing/**"]
      harness: ["tests/c2.sh"]
`, map[string]string{"tests/c2.sh": "grep -q ok billing/retry.go\n"})
	d, out := f.admitDeps()
	if _, err := Admit(context.Background(), d, AdmitRequest{Case: "c2", Unit: "u1"}); err == nil || !strings.Contains(err.Error(), "declares no faults; prove it fails with --observed") {
		t.Fatalf("no faults: %v", err)
	}
	if _, err := Admit(context.Background(), d, AdmitRequest{Case: "c2", Unit: "u1", At: f.base}); err == nil || !strings.Contains(err.Error(), "--at applies only with --observed") {
		t.Fatalf("--at: %v", err)
	}
	r, err := Admit(context.Background(), d, AdmitRequest{Case: "c2", Unit: "u1", Observed: true})
	if err != nil {
		t.Fatal(err)
	}
	a := r.Admission
	if !r.Admitted() || a.Method != model.AdmitObserved || a.ObservedCommit != f.base || a.ObservedReceipt == "" {
		t.Fatalf("%+v\n%s", a, out)
	}
	// The base with the case's declaration and harness of the head:
	// billing/retry.go is the base's, the harness and the policy the head's.
	if a.ObservedContent == f.tree(f.base) || a.ObservedContent == f.tree(f.head) {
		t.Fatalf("observed content %s is neither", a.ObservedContent)
	}
	if got := f.r.Git("cat-file", "-p", a.ObservedContent+":billing/retry.go"); got != "bug" {
		t.Fatalf("covered code %q", got)
	}
	if got := f.r.Git("cat-file", "-p", a.ObservedContent+":tests/c2.sh"); got != "grep -q ok billing/retry.go" {
		t.Fatalf("harness %q", got)
	}
	rc, err := f.rc.Latest(a.ObservedContent, judge.CaseCheck("c2"))
	if err != nil || rc == nil || rc.ID != a.ObservedReceipt || rc.Result != model.FAIL || rc.Commit != f.base {
		t.Fatalf("observed receipt %+v %v", rc, err)
	}
	// A clean failing receipt for that content is reused, not rerun.
	out.Reset()
	if r, err = Admit(context.Background(), d, AdmitRequest{Case: "c2", Unit: "u1", Observed: true}); err != nil || r.Admission.ObservedReceipt != a.ObservedReceipt {
		t.Fatalf("reuse: %+v %v", r.Admission, err)
	}
	if !strings.Contains(out.String(), "receipt "+a.ObservedReceipt) {
		t.Fatalf("not reused:\n%s", out)
	}
}

func TestAdmitObservedOnlyOnAncestors(t *testing.T) {
	f := newFixture(t)
	f.casePolicy(t, "    - id: c2\n      run: sh tests/c1.sh\n      harness: [tests/c1.sh]\n", nil)
	d, out := f.admitDeps()
	if _, err := Admit(context.Background(), d, AdmitRequest{Case: "c2", Unit: "u1", Observed: true, At: f.head}); err == nil || !strings.Contains(err.Error(), "is not the unit's fork point") {
		t.Fatalf("descendant: %v", err)
	}
	if _, err := Admit(context.Background(), d, AdmitRequest{Case: "c2", Unit: "u1", Observed: true, At: "no-such-ref"}); err == nil {
		t.Fatal("bad --at")
	}
	// The trunk already had the fix: the case passes on the fork point, so
	// nothing is observed and the case is not admitted.
	f.r.Commit(f.r.Root, map[string]string{"billing/retry.go": "ok\n"}, "fix on trunk")
	fork := f.r.RevParse("HEAD")
	f.st.Units["u1"].ForkPoint = fork
	r, err := Admit(context.Background(), d, AdmitRequest{Case: "c2", Unit: "u1", Observed: true})
	if err != nil || r.Admitted() || r.Setup != "" || r.Admission.OK || r.Admission.ObservedCommit != fork {
		t.Fatalf("passing fork point: %+v %+v %v\n%s", r, r.Admission, err, out)
	}
	// An older ancestor still shows the failure.
	if r, err = Admit(context.Background(), d, AdmitRequest{Case: "c2", Unit: "u1", Observed: true, At: f.base}); err != nil || !r.Admitted() || r.Admission.ObservedCommit != f.base {
		t.Fatalf("--at: %+v %v", r.Admission, err)
	}
}

func TestAdmitSetupFailuresProveNothing(t *testing.T) {
	f := newFixture(t)
	// The harness runs a tool the unit adds without declaring it as
	// harness: on the base the tool is missing and sh exits 127.
	f.casePolicy(t, `    - id: c4
      run: ./tests/c4.sh
      harness: ["tests/c4.sh"]
      faults:
        - id: no-tool
          env: {TOOL: no-such-tool-for-train-tests}
`, map[string]string{"tests/c4.sh": "#!/bin/sh\nexec ${TOOL:-sh} tools/check.sh\n", "tools/check.sh": "grep -q ok billing/retry.go\n"})
	if err := os.Chmod(filepath.Join(f.wt, "tests/c4.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.head = f.r.Commit(f.wt, nil, "test: executable harness")
	d, out := f.admitDeps()
	setup := func(req AdmitRequest, want ...string) {
		t.Helper()
		out.Reset()
		r, err := Admit(context.Background(), d, req)
		if err != nil || r.Admitted() || r.Event != nil || r.Admission != nil || r.Run.Result != model.PASS {
			t.Fatalf("%+v %v\n%s", r, err, out)
		}
		for _, w := range want {
			if !strings.Contains(r.Setup, w) {
				t.Fatalf("setup %q, want %q", r.Setup, w)
			}
		}
	}
	setup(AdmitRequest{Case: "c4", Unit: "u1", Observed: true}, "on "+short(f.base)+": exit 127 is not one of the case's fail_exit_codes [1]", "(log: ")
	// The observation takes nothing from the unit beyond the case's
	// declaration and harness.
	if got := f.r.Git("ls-tree", "--name-only", "-r", f.base); strings.Contains(got, "tools/check.sh") {
		t.Fatalf("fixture: %s", got)
	}
	// A fault that leaves the harness unable to find its command proves
	// nothing either.
	setup(AdmitRequest{Case: "c4", Unit: "u1"}, "with fault no-tool injected: exit 127 is not one of the case's fail_exit_codes [1]")

	// Declared as harness, the tool comes along and the failure is the
	// case's own.
	f.casePolicy(t, `    - id: c4
      run: ./tests/c4.sh
      harness: ["tests/c4.sh", "tools/check.sh"]
`, nil)
	r, err := Admit(context.Background(), d, AdmitRequest{Case: "c4", Unit: "u1", Observed: true})
	if err != nil || !r.Admitted() || r.Setup != "" {
		t.Fatalf("declared harness: %+v %+v %v\n%s", r, r.Admission, err, out)
	}
	if got := f.r.Git("cat-file", "-p", r.Admission.ObservedContent+":tools/check.sh"); got != "grep -q ok billing/retry.go" {
		t.Fatalf("the harness tool is missing from the observation: %q", got)
	}

	// A go-test-like case: exit 1 counts only with output matching
	// fail_output, so a build error on the base is a setup failure.
	script := `grep -q ok billing/retry.go && exit 0
[ -f billing/api.go ] || { echo "billing/retry_test.go:3: undefined: billing.New"; exit 1; }
echo "--- FAIL: TestRetry"; exit 1
`
	f.casePolicy(t, `    - id: c6
      run: sh tests/c6.sh
      harness: ["tests/c6.sh"]
      fail_output: "--- FAIL"
`, map[string]string{"tests/c6.sh": script, "billing/api.go": "package billing\n"})
	setup(AdmitRequest{Case: "c6", Unit: "u1", Observed: true}, `exit 1 without output matching the case's fail_output "--- FAIL"`)
	f.r.Commit(f.r.Root, map[string]string{"billing/api.go": "package billing\n"}, "api on trunk")
	f.st.Units["u1"].ForkPoint = f.r.RevParse("HEAD")
	if r, err = Admit(context.Background(), d, AdmitRequest{Case: "c6", Unit: "u1", Observed: true}); err != nil || !r.Admitted() {
		t.Fatalf("matching output: %+v %+v %v\n%s", r, r.Admission, err, out)
	}
	// Exits outside fail_exit_codes are setup failures, listed ones count.
	f.casePolicy(t, `    - id: c7
      run: grep -q ok billing/retry.go || exit 3
      harness: ["tests/c6.sh"]
`, nil)
	setup(AdmitRequest{Case: "c7", Unit: "u1", Observed: true}, "exit 3 is not one of the case's fail_exit_codes [1]")
	f.casePolicy(t, `    - id: c7
      run: grep -q ok billing/retry.go || exit 3
      harness: ["tests/c6.sh"]
      fail_exit_codes: [1, 3]
`, nil)
	if r, err = Admit(context.Background(), d, AdmitRequest{Case: "c7", Unit: "u1", Observed: true}); err != nil || !r.Admitted() {
		t.Fatalf("declared exit: %+v %+v %v\n%s", r, r.Admission, err, out)
	}
}

func TestAdmitErrors(t *testing.T) {
	f := newFixture(t)
	d, _ := f.admitDeps()
	if _, err := Admit(context.Background(), d, AdmitRequest{Case: "nope", Unit: "u1"}); err == nil || !strings.Contains(err.Error(), `no acceptance case "nope" in .train/policy at`) {
		t.Fatalf("unknown case: %v", err)
	}
	if _, err := Admit(context.Background(), d, AdmitRequest{Case: "c1", Unit: "nope"}); err == nil {
		t.Fatal("unknown unit")
	}
	f.casePolicy(t, "    - id: c3\n      run: \"true\"\n      harness: [\"none/**\"]\n", nil)
	if _, err := Admit(context.Background(), d, AdmitRequest{Case: "c3", Unit: "u1"}); err == nil || !strings.Contains(err.Error(), "matches no file") {
		t.Fatalf("empty harness: %v", err)
	}
}
