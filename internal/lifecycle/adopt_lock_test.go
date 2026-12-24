package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// TestAdoptRechecksUnderTheLock: what changed between adopt's snapshot and
// its locked write (a run started, the unit boarded) stops the adoption.
func TestAdoptRechecksUnderTheLock(t *testing.T) {
	r := testutil.NewRepo(t)
	base := r.RevParse("main")
	wt := r.AddWorktree("w1", "feat/w1", base)
	r.Commit(wt, map[string]string{"a.txt": "a\n"}, "feat: a")

	states := func(change func(u *state.Unit)) (*state.State, *state.State) {
		mk := func() *state.State {
			st := state.New()
			st.Trains["train/a"] = &state.Train{Branch: "train/a", BaseSHA: base, Status: state.TrainAssembling, Owner: state.OwnerGo}
			st.Units["w1"] = &state.Unit{Name: "w1", Branch: "feat/w1", Worktree: wt, Status: state.UnitOpen, Owner: state.OwnerGo}
			return st
		}
		snap, locked := mk(), mk()
		change(locked.Units["w1"])
		return snap, locked
	}
	for _, tc := range []struct {
		name   string
		change func(u *state.Unit)
		want   string
	}{
		{"a run started", func(u *state.Unit) { u.Run = &state.RunState{PID: os.Getpid(), Attempt: 1} }, "recorded without its end"},
		{"the unit boarded", func(u *state.Unit) { u.Status, u.BoardedTrain = state.UnitBoarded, "train/a" }, "is boarded on train/a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, locked := states(tc.change)
			var out bytes.Buffer
			e := &Env{
				Prog: "gtrain", Dir: r.Root, Main: r.Root, Base: r.WorktreeBase(), Context: context.Background(),
				ProcEnv: r.Env(), Out: &out, Err: &out,
				State: func() (*state.State, error) { return snap, nil },
				Update: func(fn func(*state.State) (*model.Event, error)) (*ledger.Commit, error) {
					ev, err := fn(locked)
					if err == nil && ev != nil {
						t.Fatalf("adopted over a changed unit: %+v", ev)
					}
					return &ledger.Commit{}, err
				},
				Policy:       func() (*policy.Policy, error) { return policy.Default(), nil },
				ResolveTrain: func(st *state.State, _ string) (*state.Train, error) { return st.Trains["train/a"], nil },
				RequireGo:    func(model.Subject, string) error { return nil },
			}
			err := Adopt(e, AdoptOptions{Targets: []string{wt}})
			var f *Failure
			if !errors.As(err, &f) || f.Code != model.ExitFail || !strings.Contains(f.Msg, tc.want) {
				t.Fatalf("Adopt = %v, want a failure containing %q", err, tc.want)
			}
		})
	}
}
