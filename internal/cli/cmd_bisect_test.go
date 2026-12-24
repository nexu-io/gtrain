package cli

import (
	"strings"
	"testing"
	"time"
)

// When every train step is scoped to paths, the plan is empty up to the
// units before the one that touches them. A bisect of that step passes
// there instead of giving up for want of a plan.
func TestPatrolBisectsWhenTheOnlyStepIsPathScoped(t *testing.T) {
	p := newPatrolEnv(t, time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local))
	p.r.Commit(p.r.Root, map[string]string{
		".train/policy": "version: 1\nchecks:\n  unit:\n    - {name: ok, run: 'true'}\n  train:\n    - {name: no b, run: '! test -f b.txt', paths: [b.txt]}\nschedule:\n  interval: 4h\n  cutoff_action: dispatch\n  empty_train: retire\n  auto_evict_failed_check: false\n",
	}, "chore(train): the only train step is scoped to b.txt")
	p.r.Git("push", "-q", "origin", "main")
	for _, u := range [][2]string{{"u1", "a.txt"}, {"u2", "b.txt"}, {"u3", "c.txt"}} {
		p.makeReadyUnit(u[0], u[1])
		p.must("board", u[0])
	}
	p.now = time.Date(2026, 11, 19, 12, 5, 0, 0, time.Local)
	out := p.must("patrol", "--cutoff")
	if !strings.Contains(out, "train check failed at 'no b'; bisect blames unit `u2`") || strings.Contains(out, "no check plan") {
		t.Fatalf("patrol:\n%s", out)
	}
}
