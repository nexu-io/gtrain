package judge

import (
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

func TestUnitPhase(t *testing.T) {
	failed := func(in *Input) {
		rc := pass("go-test", "d1")
		rc.Result, rc.ExitCode = model.FAIL, 1
		receipts(in).put(rc)
	}
	blocked := func(in *Input) { unit(in).Review.Verdict = model.VerdictBlock }
	noReview := func(in *Input) { unit(in).Review = nil }
	exhausted := func(in *Input) { unit(in).Exhausted = map[string]string{model.BudgetReviewHeads: "ev-b"} }
	deps := func(in *Input) { unit(in).DependsOn = []string{"base-unit"} }
	cases := []struct {
		name  string
		muts  []func(*Input)
		phase string
		item  string // "kind name" of the deciding item; "" when none
	}{
		{"ready", nil, PhaseReady, ""},
		{"check failed beats a blocked review", []func(*Input){failed, blocked}, PhaseCheckFailed, "check go-test"},
		{"review blocked beats an exhausted budget", []func(*Input){blocked, exhausted}, PhaseReviewBlocked, "review L1"},
		{"budget exhausted beats missing evidence", []func(*Input){exhausted, noReview}, PhaseBudgetExhausted, "budget review-heads"},
		{"waiting on a dependency", []func(*Input){deps, noReview}, PhaseWaitingDeps, "deps base-unit"},
		{"no check receipt", []func(*Input){func(in *Input) { delete(receipts(in), tree+" go-test") }, noReview}, PhaseNeedsCheck, "check go-test"},
		{"no review", []func(*Input){noReview}, PhaseNeedsReview, "review L1"},
		{"review running", []func(*Input){noReview, func(in *Input) {
			unit(in).ReviewRunning = &state.ReviewRunning{SHA: head, Log: "/l/review.log"}
		}}, PhaseReviewing, "review L1"},
		{"boarded", []func(*Input){func(in *Input) { unit(in).Status = state.UnitBoarded; in.Gate = GateUnit }, noReview}, PhaseBoarded, "review L1"},
		{"unregistered", []func(*Input){func(in *Input) { delete(in.State.Units, "u1") }}, PhaseUnknown, "subject u1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := unitInput()
			for _, m := range tc.muts {
				m(&in)
			}
			v := Evaluate(in)
			if v.Phase != tc.phase {
				t.Fatalf("phase %q, want %q:\n%s", v.Phase, tc.phase, v.Text())
			}
			it, ok := v.PhaseItem()
			got := ""
			if ok {
				got = it.Kind + " " + it.Name
				if len(it.Remedy) == 0 && it.Result == model.UNKNOWN && it.Kind != ItemReview {
					t.Fatalf("deciding item %s has no remedy:\n%s", got, v.Text())
				}
			}
			if got != tc.item {
				t.Fatalf("deciding item %q, want %q:\n%s", got, tc.item, v.Text())
			}
		})
	}
}

func TestTrainVerdictHasNoPhase(t *testing.T) {
	in := unitInput()
	in.Gate, in.Subject = GateTrain, model.TrainSubject("train/1")
	if v := Evaluate(in); v.Phase != "" {
		t.Fatalf("train verdict has phase %q", v.Phase)
	}
}
