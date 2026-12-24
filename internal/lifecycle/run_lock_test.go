package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil"
)

// TestRunRefusesAUnitReRegisteredBeforeTheLock: when adopt (or a re-spawn)
// re-registers the unit between run's read and its locked write, nothing is
// recorded and no worker starts in the worktree read before the lock.
func TestRunRefusesAUnitReRegisteredBeforeTheLock(t *testing.T) {
	r := testutil.NewRepo(t)
	base := r.RevParse("main")
	oldWT := r.AddWorktree("u1", "unit/u1", base)
	newWT := r.AddWorktree("u1-other", "feat/u1", base)
	other := r.Commit(newWT, map[string]string{"b.txt": "b\n"}, "feat: b")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		change func(u *state.Unit)
		want   string
	}{
		{"adopted elsewhere", func(u *state.Unit) { u.Worktree, u.Branch = newWT, "feat/u1" }, "worktree " + oldWT + " -> " + newWT + ", branch unit/u1 -> feat/u1"},
		{"new fork point", func(u *state.Unit) { u.ForkPoint = other }, "fork point " + base[:10] + " -> " + other[:10]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mk := func() *state.State {
				st := state.New()
				st.Trains["train/a"] = &state.Train{Branch: "train/a", BaseSHA: base, Status: state.TrainAssembling, Owner: state.OwnerGo}
				st.Units["u1"] = &state.Unit{Name: "u1", Branch: "unit/u1", Worktree: oldWT, ForkPoint: base, Spec: "do it",
					TargetTrain: "train/a", Status: state.UnitOpen, Owner: state.OwnerGo}
				return st
			}
			snap, locked := mk(), mk()
			tc.change(locked.Units["u1"])
			fake := &runner.Fake{}
			var out bytes.Buffer
			e := &Env{
				Prog: "gtrain", Dir: r.Root, Main: r.Root, Base: r.WorktreeBase(), LogsDir: t.TempDir(), Context: context.Background(),
				ProcEnv: r.Env("PATH=" + bin + ":" + os.Getenv("PATH")), Out: &out, Err: &out,
				State: func() (*state.State, error) { return snap, nil },
				Commit: func(ev model.Event) (*ledger.Commit, error) {
					t.Fatalf("recorded %s", ev.Type)
					return nil, nil
				},
				Update: func(fn func(*state.State) (*model.Event, error)) (*ledger.Commit, error) {
					ev, err := fn(locked)
					if ev != nil {
						t.Fatalf("recorded %s for a re-registered unit", ev.Type)
					}
					return &ledger.Commit{}, err
				},
				Policy:    func() (*policy.Policy, error) { return policy.Default(), nil },
				RequireGo: func(model.Subject, string) error { return nil },
				Runner:    fake,
			}
			err := Run(e, RunOptions{Unit: "u1"})
			var f *Failure
			if !errors.As(err, &f) || f.Code != model.ExitUsage || !strings.Contains(f.Msg, tc.want) ||
				!strings.Contains(f.Msg, "no worker was started and nothing was recorded") || !strings.Contains(f.Msg, "`gtrain run u1` again") {
				t.Fatalf("Run = %v, want a refusal naming %q", err, tc.want)
			}
			if len(fake.Requests) != 0 {
				t.Fatalf("a worker started: %+v", fake.Requests)
			}
		})
	}
}
