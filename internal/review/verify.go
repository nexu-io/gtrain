package review

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/proc"
	"github.com/nexu-io/gtrain/internal/rules"
)

// DefaultReproVerifyTimeout bounds each blocking repro verification run.
const DefaultReproVerifyTimeout = 15 * time.Second

// VerifyBlockingRepros executes each remaining blocking finding's repro
// command against dir (the reviewed HEAD). A repro that exits 0 (passes on
// HEAD, so it does not reproduce a failure) has Repro cleared so
// rules.Classify demotes it to a non-blocking suggestion. Non-zero exits and
// timeouts are kept as blockers: exit 127 is no exception, because a tool
// missing from this environment says nothing about the finding (a repro
// whose first word is no command at all is demoted before this runs, by
// SanitizeUnrunnableRepros).
func VerifyBlockingRepros(ctx context.Context, dir string, env []string, items []model.FindingItem, tags []string, limited bool, timeout time.Duration) []string {
	if dir == "" {
		return nil
	}
	if timeout <= 0 {
		timeout = DefaultReproVerifyTimeout
	}
	var demoted []string
	for i := range items {
		if rules.Classify(items[i], tags, limited) != model.FindingBlocker {
			continue
		}
		repro := strings.TrimSpace(items[i].Repro)
		if repro == "" {
			continue
		}
		res, _, _, err := proc.Output(ctx, proc.Cmd{
			Argv:    proc.ShellArgv(repro),
			Dir:     dir,
			Env:     env,
			Timeout: timeout,
		})
		if err != nil || res.TimedOut || res.Canceled {
			continue
		}
		if res.Code == 0 {
			demoted = append(demoted, items[i].Where+" (repro exited 0 on HEAD — did not reproduce failure): "+items[i].Title)
			items[i].Repro = ""
		}
	}
	return demoted
}

// VerifyPrompt builds a focused read-only refutation prompt for blocking
// findings: the verifier's sole job is to check callers, types, tests, and
// whether each blocker is pre-existing or wrong, and refute false positives.
func VerifyPrompt(repo, unit, fork, head string, blockers []model.FindingItem) string {
	var b strings.Builder
	b.WriteString("You are spawned; the user will not read this session.\n")
	fmt.Fprintf(&b, "You are an independent read-only VERIFIER for unit `%s` in repository `%s` (%s..%s).\n", unit, repo, Short(fork), Short(head))
	b.WriteString("Your ONLY job is to try to REFUTE each blocking finding below by reading the actual code, callers, types, and tests.\n")
	b.WriteString("Mark a finding `refuted` if:\n")
	b.WriteString("- the claimed trigger cannot happen on a real code path,\n")
	b.WriteString("- existing callers/guards/tests already prevent it, or\n")
	b.WriteString("- it is pre-existing behavior not introduced by this unit.\n")
	b.WriteString("Mark it `confirmed` ONLY if you can independently trace the exact failing path introduced by this unit; otherwise mark `uncertain`.\n\n")
	b.WriteString("## Blocking Findings to Verify\n")
	for i, f := range blockers {
		fmt.Fprintf(&b, "- V%d: %s `%s` — %s (category=%s; trigger=%s; repro=`%s`)\n",
			i+1, f.P, f.Where, f.Title, f.Category, f.Trigger, f.Repro)
	}
	b.WriteString("\n## Output Format\n")
	b.WriteString("Never modify files. End your response with one line per finding:\n")
	b.WriteString("`VERIFY: V<n> | confirmed|refuted|uncertain | <concise code evidence>`\n")
	return b.String()
}

var verifyLineRe = regexp.MustCompile("(?mi)^\\W*VERIFY:\\s*V(\\d+)\\s*\\|\\s*(confirmed|refuted|uncertain)\\b(?:\\s*\\|\\s*([^\\n]*))?")

// ParseVerify parses VERIFY lines into a 0-based index -> status map.
func ParseVerify(text string, count int) map[int]string {
	out := map[int]string{}
	for _, m := range verifyLineRe.FindAllStringSubmatch(text, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil || n < 1 || n > count {
			continue
		}
		out[n-1] = strings.ToLower(m[2])
	}
	return out
}
