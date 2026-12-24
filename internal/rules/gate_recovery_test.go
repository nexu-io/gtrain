package rules

import (
	"strings"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/ledger"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
)

// TestBoardVerdictRecoversAfterToolOrRunnerError proves that a unit whose
// earlier worker, check, or L1 attempt ended in a tool or runner error
// (0-second exit / rejected CLI flag exhausting the attempts budget, check
// timeout or runner problem, L1 timeout without verdict / CLI error /
// incomplete, or findings downgraded by repro verification) and whose later
// attempt on the same HEAD passed gets a GateBoard verdict of PASS without
// --override. A real BLOCK must still win until it is cleared.
func TestBoardVerdictRecoversAfterToolOrRunnerError(t *testing.T) {
	const (
		actor  = "agent:codex-abcd1234"
		train  = "train/main-0412-00"
		unit   = "u1"
		step   = "go-test"
		defH   = "def-go-test"
		head   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		tree   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		fork   = "cccccccccccccccccccccccccccccccccccccccc"
		runner = "codex:gpt-6.2-sol-xhigh"
	)

	newFixture := func(t *testing.T) (*ledger.Ledger, *policy.Policy) {
		t.Helper()
		l, err := ledger.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		pol := policy.Default()
		pol.Budgets.AttemptsPerUnit = 2
		pol.Review.L1.MaxHeads = 3

		commit := func(subj model.Subject, content string, pl model.Payload) {
			t.Helper()
			ev := model.MustNew(subj, pl)
			ev.Actor = actor
			ev.Content = content
			if _, err := Commit(l, ev, pol); err != nil {
				t.Fatalf("commit %s: %v", ev.Type, err)
			}
		}
		commit(model.TrainSubject(train), "", model.TrainStarted{Base: "origin/main", BaseSHA: fork, Activate: true})
		commit(model.UnitSubject(unit), "", model.UnitCreated{
			Branch: "unit/" + unit, Worktree: "/wt/" + unit, ForkPoint: fork, TargetTrain: train,
		})
		return l, pol
	}

	commit := func(t *testing.T, l *ledger.Ledger, pol *policy.Policy, content string, pl model.Payload) model.Event {
		t.Helper()
		ev := model.MustNew(model.UnitSubject(unit), pl)
		ev.Actor = actor
		ev.Content = content
		cm, err := Commit(l, ev, pol)
		if err != nil {
			t.Fatalf("commit %s: %v", ev.Type, err)
		}
		return cm.Events[0]
	}

	putReceipt := func(t *testing.T, l *ledger.Ledger, rc model.Receipt) {
		t.Helper()
		rc.Kind = model.ReceiptCheck
		rc.Check = step
		rc.DefHash = defH
		rc.Content = tree
		rc.Commit = head
		rc.Subject = model.UnitSubject(unit)
		rc.Level = model.LevelUnit
		rc.Actor = actor
		if err := l.Receipts().Put(&rc); err != nil {
			t.Fatalf("put receipt: %v", err)
		}
		// Ensure distinct UUIDv7 millisecond ordering between back-to-back receipts.
		time.Sleep(2 * time.Millisecond)
	}

	evalBoard := func(t *testing.T, l *ledger.Ledger, pol *policy.Policy) judge.Verdict {
		t.Helper()
		st, err := l.State()
		if err != nil {
			t.Fatal(err)
		}
		return judge.Evaluate(judge.Input{
			Gate:     judge.GateBoard,
			Subject:  model.UnitSubject(unit),
			Content:  tree,
			State:    st,
			Receipts: l.Receipts(),
			Policy:   pol,
			Required: []judge.Required{{Name: step, DefHash: defH}},
			Facts:    judge.Facts{Head: head, OpenPRs: -1, Worktree: "/wt/" + unit},
			Prog:     "gtrain",
			Train:    train,
		})
	}

	t.Run("worker 0s rejected CLI flag exhausts attempts budget then attempt 2 passes", func(t *testing.T) {
		l, pol := newFixture(t)
		// Attempt 1 fails in 0.0s due to rejected --full-auto flag (exit 2).
		commit(t, l, pol, "", model.UnitRunStarted{Runner: "codex", Model: "gpt-6.2-sol", Attempt: 1})
		commit(t, l, pol, "", model.UnitRunFinished{ExitCode: 2, Elapsed: 0, Head: fork, Commits: 0})

		// Attempt 2 starts (exhausting budgets.attempts_per_unit=2 via rules) and passes check + L1.
		commit(t, l, pol, "", model.UnitRunStarted{Runner: "codex", Model: "gpt-6.2-sol", Attempt: 2})
		putReceipt(t, l, model.Receipt{Result: model.PASS, ExitCode: 0})
		commit(t, l, pol, tree, model.CheckFinished{
			Level: model.LevelUnit, SHA: head, OK: true,
			Steps: []model.CheckStep{{Name: step, Status: model.StepOK, DefHash: defH}},
		})
		commit(t, l, pol, tree, model.ReviewFinished{
			Level: model.ReviewL1, Round: 1, SHA: head, ReviewedSHA: head,
			Verdict: model.VerdictPass, Reviewer: runner, Summary: "ok",
		})
		commit(t, l, pol, tree, model.UnitRunFinished{ExitCode: 0, Elapsed: 120, Head: head, Commits: 1})

		st, err := l.State()
		if err != nil {
			t.Fatal(err)
		}
		if st.Units[unit].Exhausted[model.BudgetAttempts] == "" {
			t.Fatal("expected attempts budget to be exhausted on attempt 2")
		}
		if v := evalBoard(t, l, pol); v.Result != model.PASS {
			t.Fatalf("board verdict = %s, want PASS without --override:\n%s", v.Result, v.Text())
		}
	})

	t.Run("earlier check tool errors on same HEAD are superseded by later PASS", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			bad  model.Receipt
			step model.CheckStep
		}{
			{
				name: "check timeout",
				bad:  model.Receipt{Result: model.UNKNOWN, TimedOut: true, ExitCode: -1},
				step: model.CheckStep{Name: step, Status: model.StepTimeout, DefHash: defH},
			},
			{
				name: "check runner problems",
				bad:  model.Receipt{Result: model.UNKNOWN, Problems: []string{"runner rejected --full-auto"}},
				step: model.CheckStep{Name: step, Status: model.StepFail, DefHash: defH},
			},
			{
				name: "check 0s rejected flag exit",
				bad:  model.Receipt{Result: model.FAIL, ExitCode: 2, Elapsed: 0},
				step: model.CheckStep{Name: step, Status: model.StepFail, DefHash: defH},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				l, pol := newFixture(t)
				// Earlier failed/errored check attempt on HEAD.
				putReceipt(t, l, tc.bad)
				commit(t, l, pol, tree, model.CheckFinished{
					Level: model.LevelUnit, SHA: head, OK: false, Steps: []model.CheckStep{tc.step},
				})
				commit(t, l, pol, tree, model.ReviewFinished{
					Level: model.ReviewL1, Round: 1, SHA: head, ReviewedSHA: head,
					Verdict: model.VerdictPass, Reviewer: runner, Summary: "ok",
				})
				if before := evalBoard(t, l, pol); before.Result == model.PASS {
					t.Fatalf("expected non-PASS before retry:\n%s", before.Text())
				}

				// Later check attempt on the same HEAD passes.
				putReceipt(t, l, model.Receipt{Result: model.PASS, ExitCode: 0})
				commit(t, l, pol, tree, model.CheckFinished{
					Level: model.LevelUnit, SHA: head, OK: true,
					Steps: []model.CheckStep{{Name: step, Status: model.StepOK, DefHash: defH}},
				})
				if v := evalBoard(t, l, pol); v.Result != model.PASS {
					t.Fatalf("board verdict = %s, want PASS without --override:\n%s", v.Result, v.Text())
				}
			})
		}
	})

	t.Run("earlier L1 timeout or CLI error or incomplete on same HEAD is superseded by later PASS", func(t *testing.T) {
		l, pol := newFixture(t)
		putReceipt(t, l, model.Receipt{Result: model.PASS, ExitCode: 0})
		commit(t, l, pol, tree, model.CheckFinished{
			Level: model.LevelUnit, SHA: head, OK: true,
			Steps: []model.CheckStep{{Name: step, Status: model.StepOK, DefHash: defH}},
		})

		// Attempt 1: worker runs, background L1 times out at 30m without verdict.
		commit(t, l, pol, "", model.UnitRunStarted{Runner: "codex", Model: "gpt-6.2-sol", Attempt: 1})
		commit(t, l, pol, tree, model.ReviewStarted{Level: model.ReviewL1, SHA: head, PID: 1001, Log: "/l/r1.log"})
		commit(t, l, pol, tree, model.ReviewFailed{
			Level: model.ReviewL1, SHA: head, PID: 1001, TimedOut: true,
			Reason: "reviewer timed out after 30m0s", Log: "/l/r1.log",
		})
		// A second L1 attempt fails immediately with rejected CLI flag, then an incomplete review.
		commit(t, l, pol, tree, model.ReviewFailed{
			Level: model.ReviewL1, SHA: head, TimedOut: false,
			Reason: "codex review failed (exit=2): unexpected argument '--full-auto'", Log: "/l/r2.log",
		})
		commit(t, l, pol, tree, model.ReviewFinished{
			Level: model.ReviewL1, Round: 1, SHA: head, ReviewedSHA: head,
			Verdict: model.VerdictIncomplete, Reviewer: runner, Summary: "truncated",
		})
		commit(t, l, pol, tree, model.UnitRunFinished{ExitCode: 1, Elapsed: 1800, Head: head, Commits: 1})

		if before := evalBoard(t, l, pol); before.Result != model.UNKNOWN {
			t.Fatalf("expected UNKNOWN before L1 passes, got %s:\n%s", before.Result, before.Text())
		}

		// Attempt 2 starts (exhausting attempts budget) and L1 passes on the same HEAD.
		commit(t, l, pol, "", model.UnitRunStarted{Runner: "codex", Model: "gpt-6.2-sol", Attempt: 2})
		commit(t, l, pol, tree, model.ReviewFinished{
			Level: model.ReviewL1, Round: 2, SHA: head, ReviewedSHA: head,
			Verdict: model.VerdictPass, Reviewer: runner, Summary: "L1 PASS",
		})
		commit(t, l, pol, tree, model.UnitRunFinished{ExitCode: 0, Elapsed: 10, Head: head, Commits: 0})

		if v := evalBoard(t, l, pol); v.Result != model.PASS {
			t.Fatalf("board verdict = %s, want PASS without --override:\n%s", v.Result, v.Text())
		}
	})

	t.Run("L1 findings downgraded by repro script then attempt 2 passes", func(t *testing.T) {
		l, pol := newFixture(t)
		putReceipt(t, l, model.Receipt{Result: model.PASS, ExitCode: 0})
		commit(t, l, pol, tree, model.CheckFinished{
			Level: model.LevelUnit, SHA: head, OK: true,
			Steps: []model.CheckStep{{Name: step, Status: model.StepOK, DefHash: defH}},
		})
		// Attempt 1: two findings whose repros were cleared (demoted to suggestions).
		commit(t, l, pol, "", model.UnitRunStarted{Runner: "codex", Model: "gpt-6.2-sol", Attempt: 1})
		commit(t, l, pol, tree, model.ReviewFinished{
			Level: model.ReviewL1, Round: 1, SHA: head, ReviewedSHA: head,
			Verdict: model.VerdictBlock, Reviewer: runner, Summary: "2 findings demoted",
			Items: []model.FindingItem{
				{P: "P1", Where: "a.go:10", Title: "false positive 1", Category: model.CategoryCrash, Trigger: "nil", Repro: ""},
				{P: "P1", Where: "a.go:20", Title: "false positive 2", Category: model.CategoryCrash, Trigger: "eof", Repro: ""},
			},
		})
		commit(t, l, pol, tree, model.UnitRunFinished{ExitCode: 0, Elapsed: 60, Head: head, Commits: 1})

		// Attempt 2 exhausts attempts budget and passes.
		commit(t, l, pol, "", model.UnitRunStarted{Runner: "codex", Model: "gpt-6.2-sol", Attempt: 2})
		commit(t, l, pol, tree, model.ReviewFinished{
			Level: model.ReviewL1, Round: 2, SHA: head, ReviewedSHA: head,
			Verdict: model.VerdictPass, Reviewer: runner, Summary: "PASS",
		})
		commit(t, l, pol, tree, model.UnitRunFinished{ExitCode: 0, Elapsed: 30, Head: head, Commits: 0})

		if v := evalBoard(t, l, pol); v.Result != model.PASS {
			t.Fatalf("board verdict = %s, want PASS without --override:\n%s", v.Result, v.Text())
		}
	})

	t.Run("real BLOCK wins even after tool error and until cleared", func(t *testing.T) {
		l, pol := newFixture(t)
		putReceipt(t, l, model.Receipt{Result: model.PASS, ExitCode: 0})
		commit(t, l, pol, tree, model.CheckFinished{
			Level: model.LevelUnit, SHA: head, OK: true,
			Steps: []model.CheckStep{{Name: step, Status: model.StepOK, DefHash: defH}},
		})

		// Real L1 BLOCK with a qualifying blocker finding.
		commit(t, l, pol, tree, model.ReviewFinished{
			Level: model.ReviewL1, Round: 1, SHA: head, ReviewedSHA: head,
			Verdict: model.VerdictBlock, Reviewer: runner, Summary: "real crash",
			Items: []model.FindingItem{{
				P: "P1", Where: "a.go:42", Title: "nil deref on empty payload",
				Category: model.CategoryCrash, Trigger: "empty POST body",
				Repro: "go test ./pkg -run TestNilPayload", RealPath: true,
			}},
		})
		if v := evalBoard(t, l, pol); v.Result != model.FAIL {
			t.Fatalf("real BLOCK must be FAIL, got %s:\n%s", v.Result, v.Text())
		}

		// A subsequent reviewer timeout / CLI error does not clear the real BLOCK.
		commit(t, l, pol, tree, model.ReviewFailed{
			Level: model.ReviewL1, SHA: head, TimedOut: true,
			Reason: "reviewer timed out after 30m0s", Log: "/l/r2.log",
		})
		if v := evalBoard(t, l, pol); v.Result != model.FAIL {
			t.Fatalf("real BLOCK must remain FAIL after tool error, got %s:\n%s", v.Result, v.Text())
		}

		// Clearing the blocker via a later PASS review resolves it and yields PASS.
		commit(t, l, pol, tree, model.ReviewFinished{
			Level: model.ReviewL1, Round: 2, SHA: head, ReviewedSHA: head,
			Verdict: model.VerdictPass, Reviewer: runner, Summary: "fixed and verified",
		})
		v := evalBoard(t, l, pol)
		if v.Result != model.PASS {
			t.Fatalf("expected PASS once real BLOCK is cleared, got %s:\n%s", v.Result, v.Text())
		}
		if strings.Contains(v.Text(), "FAIL") {
			t.Fatalf("unexpected FAIL in cleared verdict:\n%s", v.Text())
		}
	})
}
