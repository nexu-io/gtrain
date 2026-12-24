package review

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/state"
)

// TimeoutError: a reviewer ran out of time. The review is UNKNOWN and
// costs no review head.
type TimeoutError struct {
	Label string
	After time.Duration
	Log   string
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("reviewer `%s` timed out after %s; see %s", e.Label, e.After, e.Log)
}

// Invoke runs one read-only reviewer and checks the session: a failed exit, an empty report or a mutated
// worktree is an error, a timeout a *TimeoutError.
func Invoke(ctx context.Context, r runner.Runner, req runner.Request) (body, label string, err error) {
	label = req.Label()
	res, err := r.Run(ctx, req)
	if err != nil {
		return "", label, err
	}
	if res.TimedOut {
		return "", label, &TimeoutError{Label: label, After: req.Timeout, Log: req.LogPath}
	}
	body = res.Report
	switch {
	case req.Cmd != "":
		if res.Code != 0 {
			return "", label, fmt.Errorf("custom review command failed (exit=%d); see %s", res.Code, req.LogPath)
		}
	case res.Code != 0 || strings.TrimSpace(body) == "":
		return "", label, fmt.Errorf("%s review failed (exit=%d); see %s", req.Backend.Runner, res.Code, req.LogPath)
	}
	if res.Mutated {
		return "", label, fmt.Errorf("reviewer `%s` mutated worktree %s; rejecting non-read-only review", label, req.Dir)
	}
	return body, label, nil
}

// Outcome of a review run.
type Outcome struct {
	Body, Reviewer, Verdict, Summary string
	Models                           []string
}

// Suffixed inserts ".n" before the extension: report.md → report.1.md.
func Suffixed(p string, n int) string {
	i := strings.LastIndexByte(p, '.')
	if i < 0 || strings.ContainsRune(p[i:], '/') {
		return fmt.Sprintf("%s.%d", p, n)
	}
	return fmt.Sprintf("%s.%d%s", p[:i], n, p[i:])
}

// DualError: one reviewer of a dual review did not finish. A dual review
// decides only when both model families decide (high-risk paths are
// reviewed once by each of two families), so the review has no verdict.
type DualError struct {
	Label string
	Err   error
}

func (e *DualError) Error() string {
	return fmt.Sprintf("dual review needs both model families, but %s did not finish: %v", e.Label, e.Err)
}

func (e *DualError) Unwrap() error { return e.Err }

// ownVerdictRe finds a reviewer's own VERDICT lines; in a combined
// report they are renamed so that only the combined verdict parses.
var ownVerdictRe = regexp.MustCompile(`(?mi)^(\W*)VERDICT:`)

// Run: one reviewer, or (second != nil) two reviewers
// from different model families in parallel, each with its own report and
// log (.1/.2). A dual review needs both: if either fails
// the run fails (a *TimeoutError when every failure was a timeout), and
// if either gives no verdict the verdict is incomplete. Otherwise a block
// from either blocks; the combined report goes to the primary's report
// path.
func Run(ctx context.Context, r runner.Runner, primary runner.Request, second *runner.Request, stderr io.Writer) (Outcome, error) {
	if second == nil {
		body, label, err := Invoke(ctx, r, primary)
		if err != nil {
			return Outcome{}, err
		}
		v, s := ParseVerdict(body)
		return Outcome{Body: body, Reviewer: label, Verdict: v, Summary: s, Models: []string{label}}, nil
	}
	reqs := []runner.Request{primary, *second}
	report := primary.ReportPath
	for i := range reqs {
		reqs[i].ReportPath = Suffixed(report, i+1)
		reqs[i].LogPath = Suffixed(primary.LogPath, i+1)
	}
	type done struct {
		body, label string
		err         error
	}
	results := make([]done, len(reqs))
	var wg sync.WaitGroup
	for i, req := range reqs {
		wg.Add(1)
		go func(i int, req runner.Request) {
			defer wg.Done()
			b, l, err := Invoke(ctx, r, req)
			results[i] = done{b, l, err}
		}(i, req)
	}
	wg.Wait()
	var failed *DualError
	allTimeouts := true
	for _, res := range results {
		if res.err == nil {
			continue
		}
		fmt.Fprintf(stderr, "  reviewer %s failed: %v\n", res.label, res.err)
		var te *TimeoutError
		allTimeouts = allTimeouts && errors.As(res.err, &te)
		if failed == nil {
			failed = &DualError{Label: res.label, Err: res.err}
		}
	}
	if failed != nil {
		if allTimeouts {
			var te *TimeoutError
			errors.As(failed.Err, &te)
			return Outcome{}, te
		}
		return Outcome{}, failed
	}
	verdict, lead := model.VerdictPass, ""
	var labels, parts []string
	for _, res := range results {
		v, s := ParseVerdict(res.body)
		switch {
		case v == model.VerdictIncomplete:
			verdict, lead = model.VerdictIncomplete, s
		case v == model.VerdictBlock && verdict != model.VerdictIncomplete:
			if verdict != model.VerdictBlock {
				lead = s
			}
			verdict = model.VerdictBlock
		case lead == "":
			lead = s
		}
		labels = append(labels, res.label)
		section := ownVerdictRe.ReplaceAllString(strings.TrimSpace(res.body), "${1}Reviewer verdict:")
		parts = append(parts, fmt.Sprintf("# Review by %s\n\n%s", res.label, section))
	}
	body := strings.Join(parts, "\n\n")
	if verdict != model.VerdictIncomplete {
		body += fmt.Sprintf("\n\nVERDICT: %s\n", strings.ToUpper(verdict))
	}
	if err := os.WriteFile(report, []byte(body), 0o644); err != nil {
		return Outcome{}, err
	}
	return Outcome{Body: body, Reviewer: strings.Join(labels, " + "), Verdict: verdict, Summary: lead, Models: labels}, nil
}

// RunningMax is how long a background review counts as in flight.
const RunningMax = 30 * time.Minute

// InFlight: a background review of sha started less
// than 30 minutes ago whose process is alive.
func InFlight(job *state.ReviewRunning, sha string, now time.Time) bool {
	if job == nil || (sha != "" && job.SHA != sha) {
		return false
	}
	at, err := time.Parse(time.RFC3339, job.At)
	if err != nil || now.Sub(at) >= RunningMax {
		return false
	}
	return PIDAlive(job.PID)
}

// PIDAlive is kill(pid, 0): EPERM counts as alive.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// CancelStale stops a background review process when its unit moved to a new
// commit (currentSHA != "" && job.SHA != currentSHA) or boarded/retired
// (currentSHA == ""). Returns true when a signal was sent.
func CancelStale(job *state.ReviewRunning, currentSHA string) bool {
	if job == nil || job.PID <= 0 || job.PID == os.Getpid() {
		return false
	}
	if currentSHA != "" && job.SHA == currentSHA {
		return false
	}
	if !PIDAlive(job.PID) {
		return false
	}
	// Signal both the process group (detached via spawnScript) and the pid.
	_ = syscall.Kill(-job.PID, syscall.SIGTERM)
	_ = syscall.Kill(job.PID, syscall.SIGTERM)
	return true
}

// RunWithFallback runs Run, retrying once on a transient single-reviewer
// exit=1 failure (not timeout or worktree mutation) and optionally falling back
// to an alternate model family when the retry also fails.
func RunWithFallback(ctx context.Context, r runner.Runner, primary runner.Request, second *runner.Request, fallback *runner.Request, stderr io.Writer) (Outcome, error) {
	out, err := Run(ctx, r, primary, second, stderr)
	if err == nil || second != nil || primary.Cmd != "" {
		return out, err
	}
	var te *TimeoutError
	if errors.As(err, &te) || strings.Contains(err.Error(), "mutated worktree") || ctx.Err() != nil {
		return out, err
	}
	// Only auto-retry/fallback on transient exit=1 failures.
	if !strings.Contains(err.Error(), "(exit=1)") {
		return out, err
	}
	if stderr != nil {
		fmt.Fprintf(stderr, "  transient review failure (%v); retrying once...\n", err)
	}
	out, err = Run(ctx, r, primary, nil, stderr)
	if err == nil || fallback == nil || ctx.Err() != nil {
		return out, err
	}
	if errors.As(err, &te) || strings.Contains(err.Error(), "mutated worktree") {
		return out, err
	}
	if stderr != nil {
		fmt.Fprintf(stderr, "  primary reviewer failed again (%v); falling back to %s...\n", err, fallback.Label())
	}
	return Run(ctx, r, *fallback, nil, stderr)
}

// spawnScript detaches "$@" from the caller: stdin /dev/null, output to the
// log, SIGHUP ignored, its own process group (proc gives the shell one);
// it prints the child's pid.
const spawnScript = `trap '' HUP; log=$1; shift; "$@" </dev/null >>"$log" 2>&1 & echo $!`

// Spawn starts argv in the background and returns its pid; `check` uses it
// for the background L1 review, which outlives the check. Tests replace it.
var Spawn = func(ctx context.Context, argv []string, dir string, env []string, logPath string) (int, error) {
	full := append([]string{"/bin/sh", "-c", spawnScript, "train-review", logPath}, argv...)
	res, out, errOut, err := proc.Output(ctx, proc.Cmd{Argv: full, Dir: dir, Env: env, Timeout: 30 * time.Second})
	if err != nil {
		return 0, err
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(out))
	if !res.OK() || perr != nil {
		return 0, fmt.Errorf("could not start the background review (exit=%d): %s", res.Code, strings.TrimSpace(errOut))
	}
	return pid, nil
}
