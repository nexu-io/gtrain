// Package clitest runs the CLI in-process for tests. stable contract,
// additive changes by any unit.
package clitest

import (
	"bytes"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/cli"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// Prog is the program name tests run under.
const Prog = "gtrain"

// Result of one invocation.
type Result struct {
	Code   int
	Stdout string
	Stderr string
}

// Options returns options that run in dir of r's sandbox (HOME, state dir,
// git config), with extra environment entries appended. Set fakes
// (Judge, Forge, Runner, Syncer, Sink, Plan, Now) on the result.
func Options(r *testutil.Repo, dir string, extraEnv ...string) cli.Options {
	return cli.Options{Prog: Prog, Env: r.Env(extraEnv...), Dir: dir}
}

// Run invokes the CLI with o and args (without the program name).
func Run(t testing.TB, o cli.Options, args ...string) Result {
	t.Helper()
	var out, errb bytes.Buffer
	o.Stdout, o.Stderr = &out, &errb
	if o.Stdin == nil {
		o.Stdin = strings.NewReader("")
	}
	code := cli.Main(o, args)
	return Result{Code: code, Stdout: out.String(), Stderr: errb.String()}
}

// MustRun is Run that fails the test on a non-zero exit.
func MustRun(t testing.TB, o cli.Options, args ...string) Result {
	t.Helper()
	res := Run(t, o, args...)
	if res.Code != 0 {
		t.Fatalf("%s %s: exit %d\nstdout:\n%s\nstderr:\n%s", Prog, strings.Join(args, " "), res.Code, res.Stdout, res.Stderr)
	}
	return res
}
