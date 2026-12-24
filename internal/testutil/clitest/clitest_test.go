package clitest

import (
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/testutil"
)

func TestRunsTheCLIInProcess(t *testing.T) {
	r := testutil.NewRepo(t)
	res := Run(t, Options(r, r.Root), "nope")
	if res.Code != 64 || !strings.Contains(res.Stderr, "gtrain: error: argument command: invalid choice: 'nope'") {
		t.Fatalf("%+v", res)
	}
	MustRun(t, Options(r, r.Root), "--help")
}
