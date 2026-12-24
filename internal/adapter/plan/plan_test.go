package plan

import (
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/policy"
)

func TestHashCoversEvidenceNotScheduling(t *testing.T) {
	base := Step{Name: "go", Run: "go test ./...", Level: LevelUnit, Reuse: "go-module-closure", Inputs: []string{"go.mod"}}
	h := base.Hash()
	sched := base
	sched.Lane, sched.Exclusive, sched.Timeout, sched.Paths, sched.Origin = "db", true, time.Minute, []string{"*.go"}, OriginPolicy
	sched.Slot, sched.Advisory = &policy.Slot{Name: "race", Max: 2}, true
	if sched.Hash() != h {
		t.Fatal("scheduling fields changed the definition hash")
	}
	for name, s := range map[string]Step{
		"run":    {Name: "go", Run: "go test -race ./...", Reuse: base.Reuse, Inputs: base.Inputs},
		"env":    {Name: "go", Run: base.Run, Reuse: base.Reuse, Inputs: base.Inputs, Env: map[string]string{"CGO_ENABLED": "0"}},
		"inputs": {Name: "go", Run: base.Run, Reuse: base.Reuse, Inputs: []string{"go.sum"}},
	} {
		if s.Hash() == h {
			t.Errorf("%s change kept the definition hash", name)
		}
	}
	steps, _ := Fixed(base, Step{Name: "e2e", Run: "make e2e", Level: LevelTrain})("", nil, LevelUnit)
	if len(steps) != 1 || steps[0].DefHash != h {
		t.Fatalf("fixed planner: %+v", steps)
	}
}
