package lifecycle_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/rules"
	"github.com/nexu-io/gtrain/internal/state"
	"github.com/nexu-io/gtrain/internal/testutil/clitest"
)

func TestStartStackSealUnseal(t *testing.T) {
	s := newSandbox(t)
	base := s.r.RevParse("origin/main")

	s.expect(0, []string{"start", "1.0"},
		"Started train: train/1.0 (base origin/main @ "+base[:10]+")",
		"Next: spawn isolated domain units via `gtrain spawn <unit> --scope <module>`")
	if got := s.r.RevParse("train/1.0"); got != base {
		t.Fatalf("train branch at %s, want %s", got, base)
	}
	st := s.state()
	if st.ActiveTrain != "train/1.0" || st.Trains["train/1.0"].BaseSHA != base || st.Trains["train/1.0"].Owner != state.OwnerGo {
		t.Fatalf("state: active %q, train %+v", st.ActiveTrain, st.Trains["train/1.0"])
	}

	// One train collects at a time; --force needs --reason and records what it went past.
	s.expect(1, []string{"start", "1.1"}, "gtrain error: train/1.0 is still collecting units; one shared rolling train collects at a time.",
		"(`gtrain seal 1.0`) and start train/1.1 with `--stack` on it")
	s.expect(64, []string{"start", "1.1", "--force"}, "--force past one-collecting needs --reason")
	s.expect(1, []string{"start", "1.1", "--stack"}, "train/1.0 is still collecting units, so a train stacked on it")

	s.expect(0, []string{"seal"}, "Sealed train/1.0 with 0 unit(s): from here it only takes fixes (`gtrain board <unit> --fix`) and drops.",
		"Next: `gtrain start --stack 1.0` collects what comes after it.")
	s.expect(0, []string{"seal", "1.0"}, "train/1.0 is already sealed (since ")

	s.expect(0, []string{"start", "1.1", "--stack"}, "Started train: train/1.1 (stacked on train/1.0, target base origin/main)")
	if st := s.state(); st.ActiveTrain != "train/1.1" || st.Trains["train/1.1"].ParentTrain != "train/1.0" {
		t.Fatalf("stacked train: %+v", st.Trains["train/1.1"])
	}
	s.must("seal", "1.1")
	// Stacking depth is unrestricted by default: a third stacked train opens cleanly.
	s.expect(0, []string{"start", "1.2", "--stack", "1.1"},
		"Started train: train/1.2 (stacked on train/1.1, target base origin/main)")
	s.must("seal", "1.2")

	// Unseal: one collecting train at a time, --force recorded.
	s.expect(0, []string{"unseal", "1.0"}, "Unsealed train/1.0: it takes new units again.")
	s.expect(0, []string{"unseal", "1.0"}, "train/1.0 is not sealed.")
	s.expect(1, []string{"unseal", "1.1"}, "train/1.0 is collecting units; one train collects at a time.")
	s.expect(0, []string{"unseal", "1.1", "--force"}, "Unsealed train/1.1")
	unsealed := s.events(model.TypeTrainUnsealed)
	if p, _ := model.Decode[model.TrainUnsealed](unsealed[len(unsealed)-1]); !reflect.DeepEqual(p.Forced, []string{rules.LimitOneCollecting}) {
		t.Fatalf("forced %v", p.Forced)
	}

	s.expect(0, []string{"start", "2.0", "--force", "--reason", "emergency parallel hotfix", "--no-switch"},
		"Started train: train/2.0", "Global active_train preserved at train/1.2. Bind this session via `export TRAIN_NAME=2.0` or `gtrain -T 2.0 ...`")
	started := s.events(model.TypeTrainStarted)
	if p, _ := model.Decode[model.TrainStarted](started[len(started)-1]); !reflect.DeepEqual(p.Forced, []string{rules.LimitOneCollecting}) || p.ForceReason != "emergency parallel hotfix" || p.Activate {
		t.Fatalf("started %+v", p)
	}
	if st := s.state(); st.ActiveTrain != "train/1.2" {
		t.Fatalf("active train moved to %s", st.ActiveTrain)
	}

	// An existing train is activated, an unknown branch refused.
	s.expect(0, []string{"start", "1.0"}, "Switched active train to existing train/1.0 (head "+base[:10]+")")
	if st := s.state(); st.ActiveTrain != "train/1.0" {
		t.Fatalf("active %s", st.ActiveTrain)
	}
	s.r.Branch("train/x", "main")
	s.expect(1, []string{"start", "x"}, "git branch train/x already exists; choose another name")
}

func TestStartNamesTheTrainAfterItsBase(t *testing.T) {
	s := newSandbox(t)
	clk := time.Date(2026, 11, 19, 9, 15, 0, 0, time.Local)
	s.now = func() time.Time { return clk }
	res := s.must("start")
	if !strings.Contains(res.Stdout, "Started train: train/main-1119-09") || !strings.Contains(res.Stdout, "[window 09:00-10:00]") {
		t.Fatalf("output %q", res.Stdout)
	}
	st := s.state()
	tr := st.Trains["train/main-1119-09"]
	if st.ActiveTrain != "train/main-1119-09" || tr == nil || tr.SealAt == "" {
		t.Fatalf("active %q, train %+v", st.ActiveTrain, tr)
	}
	sealAt, ok := tr.SealTime()
	wantEnd := time.Date(2026, 11, 19, 10, 0, 0, 0, time.Local)
	if !ok || !sealAt.Equal(wantEnd) {
		t.Fatalf("seal_at = %v (%v), want %v", sealAt, ok, wantEnd)
	}
	// Sealing early within the same 1h slot names the stacked successor with -2
	// and keeps the same 10:00 window cutoff.
	s.must("seal")
	s.must("start", "--stack")
	st = s.state()
	tr2 := st.Trains["train/main-1119-09-2"]
	if st.ActiveTrain != "train/main-1119-09-2" || tr2 == nil {
		t.Fatalf("same-window stacked train: active %q", st.ActiveTrain)
	}
	if end2, ok := tr2.SealTime(); !ok || !end2.Equal(wantEnd) {
		t.Fatalf("same-window stacked seal_at = %v, want %v", end2, wantEnd)
	}
}

func TestSpawnDoesNotOpenEmptyTrain(t *testing.T) {
	s := newSandbox(t)
	clk := time.Date(2026, 11, 19, 9, 0, 0, 0, time.Local)
	s.now = func() time.Time { return clk }

	// Spawn with no active train must NOT create an empty clock train:
	// clock trains are created only when a unit actually boards.
	s.must("spawn", "u1", "--scope", "seed")
	st := s.state()
	if len(st.Trains) != 0 || st.ActiveTrain != "" {
		t.Fatalf("spawn created empty train: active=%q trains=%v", st.ActiveTrain, st.TrainNames())
	}
	if u1 := st.Units["u1"]; u1 == nil || u1.TargetTrain != "" || u1.ForkPoint == "" {
		t.Fatalf("unexpected u1 state: %+v", u1)
	}

	// If a manual empty train exists and expires past 10:00, the next spawn
	// retires the expired empty train without opening a new empty clock train.
	s.must("start")
	if got := s.state().ActiveTrain; got != "train/main-1119-09" {
		t.Fatalf("manual start active = %q, want train/main-1119-09", got)
	}
	clk = time.Date(2026, 11, 19, 10, 5, 0, 0, time.Local)
	s.must("spawn", "u2", "--scope", "orchard")
	st = s.state()
	if st.Trains["train/main-1119-09"].Status != state.TrainRetired {
		t.Fatalf("expired empty train status = %s, want retired", st.Trains["train/main-1119-09"].Status)
	}
	if len(st.Trains) != 1 || st.Trains["train/main-1119-10"] != nil {
		t.Fatalf("spawn opened empty replacement train: %v", st.TrainNames())
	}
	if u2 := st.Units["u2"]; u2 == nil || u2.TargetTrain != "" {
		t.Fatalf("unexpected u2 state: %+v", u2)
	}
}

func TestStartRefusesLegacyManagedTrain(t *testing.T) {
	s := newSandbox(t)
	s.r.Branch("train/py", "main")
	s.importPython(model.ImportTrain, "train/py", map[string]any{"branch": "train/py", "base": "origin/main",
		"base_sha": s.r.RevParse("main"), "status": "assembling", "units": []any{}})
	s.expect(64, []string{"start", "py"}, "train train/py is managed by legacy state")
	s.expect(64, []string{"seal", "py"}, "train train/py is managed by legacy state")
	s.expect(64, []string{"contract", "--open", "--train", "py"}, "managed by legacy state")
	s.expect(64, []string{"spawn", "u1", "--train", "py"}, "managed by legacy state")
}

func TestContract(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	s.expect(64, []string{"contract"}, "one of the arguments --open --seal is required")
	s.expect(64, []string{"contract", "--open", "--seal"}, "not allowed with argument")
	s.expect(1, []string{"contract", "--seal"}, "no contract commit found on train/1.0 ahead of ")

	wt := s.r.WorktreeBase() + "/_contract-1.0"
	s.expect(0, []string{"contract", "--open"}, "Opened contract worktree at: "+wt,
		"Commit the shared contracts there, then run `gtrain contract --seal`.")
	s.expect(0, []string{"contract", "--open"}, "Contract worktree already open at: "+wt)
	s.r.WriteFile(wt, "api.proto", "syntax = \"proto3\";\n")
	s.expect(1, []string{"contract", "--seal"}, "has uncommitted changes; commit them first")
	head := s.r.Commit(wt, nil, "feat: freeze the api")
	s.expect(0, []string{"contract", "--seal"}, "Sealed contract base on train/1.0 @ "+head[:10],
		"All subsequent `gtrain spawn` units on this train will fork from this contract commit.")
	if exists(wt) {
		t.Fatal("contract worktree left behind")
	}
	if st := s.state(); st.Trains["train/1.0"].ContractSHA != head {
		t.Fatalf("contract sha %q", st.Trains["train/1.0"].ContractSHA)
	}
	sealed := s.events(model.TypeContractSealed)
	if len(sealed) != 1 || sealed[0].Content != s.r.Git("rev-parse", head+"^{tree}") {
		t.Fatalf("contract.sealed %+v", sealed)
	}
	s.must("spawn", "u1", "--spec", "x")
	if st := s.state(); st.Units["u1"].ForkPoint != head {
		t.Fatalf("unit forks from %s, want the contract %s", st.Units["u1"].ForkPoint, head)
	}
}

func TestJSONPrintsTheEventsWritten(t *testing.T) {
	s := newSandbox(t)
	s.must("start", "1.0")
	res := s.must("--json", "seal")
	var evs []model.Event
	if err := json.Unmarshal([]byte(res.Stdout), &evs); err != nil || len(evs) != 1 || evs[0].Type != model.TypeTrainSealed {
		t.Fatalf("stdout %q: %v", res.Stdout, err)
	}
	if !strings.Contains(res.Stderr, "Sealed train/1.0") {
		t.Fatalf("human text not on stderr: %q", res.Stderr)
	}
	if res := s.must("--json", "seal"); strings.TrimSpace(res.Stdout) != "[]" {
		t.Fatalf("nothing written: %q", res.Stdout)
	}
}

func TestConcurrentStartsOpenOneCollectingTrain(t *testing.T) {
	s := newSandbox(t)
	codes := make(chan int, 4)
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b", "c", "d"} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			codes <- clitest.Run(t, s.opts(s.r.Root), "start", name, "--no-sync").Code
		}(name)
	}
	wg.Wait()
	close(codes)
	ok := 0
	for c := range codes {
		if c == 0 {
			ok++
		}
	}
	if n := len(rules.Collecting(s.state())); ok != 1 || n != 1 {
		t.Fatalf("%d starts succeeded, %d trains collecting; want 1 and 1", ok, n)
	}
	for _, b := range []string{"a", "b", "c", "d"} {
		if s.state().Trains["train/"+b] == nil && s.r.Git("branch", "--list", "train/"+b) != "" {
			t.Fatalf("refused start left branch train/%s behind", b)
		}
	}
}

func TestStartNoSwitchRefusesLegacyManagedTrain(t *testing.T) {
	s := newSandbox(t)
	s.r.Branch("train/py", "main")
	s.importPython(model.ImportTrain, "train/py", map[string]any{"branch": "train/py", "base": "origin/main",
		"base_sha": s.r.RevParse("main"), "status": "assembling", "units": []any{}})
	s.expect(64, []string{"start", "py", "--no-switch"}, "train train/py is managed by legacy state")
}

func TestStackRefusesLegacyManagedParent(t *testing.T) {
	s := newSandbox(t)
	s.r.Branch("train/py", "main")
	s.importPython(model.ImportTrain, "train/py", map[string]any{"branch": "train/py", "base": "origin/main",
		"base_sha": s.r.RevParse("main"), "status": "assembling", "sealed_at": "2026-11-01T10:00:00", "units": []any{}})
	s.expect(64, []string{"start", "next", "--stack", "py"}, "train train/py is managed by legacy state")
	if s.state().Trains["train/next"] != nil || s.r.Git("branch", "--list", "train/next") != "" {
		t.Fatal("a refused stack created the child train")
	}
}
