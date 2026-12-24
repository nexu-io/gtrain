package judge

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

var (
	tree   = strings.Repeat("c", 40) // the content under judgement
	tree2  = strings.Repeat("d", 40) // other content
	head   = strings.Repeat("a", 40) // the commit it came from
	head2  = strings.Repeat("b", 40)
	fork   = strings.Repeat("f", 40)
	floor  = strings.Repeat("e", 40)
	sealed = strings.Repeat("9", 40)
)

type fakeReceipts map[string]*model.Receipt

func (f fakeReceipts) Latest(content, check string) (*model.Receipt, error) {
	return f[content+" "+check], nil
}

func (f fakeReceipts) Get(content, check, id string) (*model.Receipt, error) {
	if rc := f["id "+id]; rc != nil && rc.Content == content && rc.Check == check {
		return rc, nil
	}
	return nil, nil
}

// put records rc as the latest receipt of its check for its content.
func (f fakeReceipts) put(rc *model.Receipt) { f[rc.Content+" "+rc.Check], f["id "+rc.ID] = rc, rc }

func pass(check, def string) *model.Receipt {
	return &model.Receipt{ID: "rc-" + check, Kind: model.ReceiptCheck, Check: check, DefHash: def, Content: tree, Result: model.PASS}
}

// unitInput is a unit that passes the board gate onto train/1.
func unitInput() Input {
	st := state.New()
	st.Units["u1"] = &state.Unit{Name: "u1", Status: state.UnitOpen, ForkPoint: fork, TargetTrain: "train/1",
		Review: &state.ReviewEntry{Verdict: model.VerdictPass, Reviewer: "codex", Content: tree, SHA: head, Event: "rev-1"}}
	st.Trains["train/1"] = &state.Train{Branch: "train/1", Status: state.TrainAssembling}
	rc := fakeReceipts{}
	rc.put(pass("go-test", "d1"))
	return Input{
		Gate: GateBoard, Subject: model.UnitSubject("u1"), Content: tree, State: st, Receipts: rc,
		Policy: policy.Default(), Required: []Required{{Name: "go-test", DefHash: "d1"}},
		Facts: Facts{Head: head, OpenPRs: -1, Worktree: "/w/u1"}, Prog: "gtrain", Train: "train/1",
	}
}

func unit(in *Input) *state.Unit { return in.State.Units["u1"] }

func receipts(in *Input) fakeReceipts { return in.Receipts.(fakeReceipts) }

type judgeCase struct {
	name   string
	mut    func(*Input)
	want   model.Result
	item   string   // "kind name": the item to look at
	result string   // its result ("" = the verdict's)
	note   string   // substring of its note
	remedy []string // exact remedies; nil = not checked
	absent string   // "kind name" that must not appear
}

func runCases(t *testing.T, base func() Input, cases []judgeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base()
			if tc.mut != nil {
				tc.mut(&in)
			}
			v := Evaluate(in)
			if v.Result != tc.want || v.ExitCode() != tc.want.ExitCode() {
				t.Fatalf("result %s, want %s\n%s", v.Result, tc.want, v.Text())
			}
			if tc.item != "" {
				it := findItem(v, tc.item)
				if it == nil {
					t.Fatalf("no item %q\n%s", tc.item, v.Text())
				}
				want := tc.result
				if want == "" {
					want = string(tc.want)
				}
				if string(it.Result) != want || !strings.Contains(it.Note, tc.note) {
					t.Fatalf("item %s = %s %q, want %s containing %q\n%s", tc.item, it.Result, it.Note, want, tc.note, v.Text())
				}
			}
			if tc.absent != "" && findItem(v, tc.absent) != nil {
				t.Fatalf("item %q should not be judged\n%s", tc.absent, v.Text())
			}
			if tc.remedy != nil && !reflect.DeepEqual(v.Remedy, tc.remedy) && !(len(v.Remedy) == 0 && len(tc.remedy) == 0) {
				t.Fatalf("remedy %q, want %q", v.Remedy, tc.remedy)
			}
			if v.Result == model.PASS && len(v.Remedy) != 0 {
				t.Fatalf("a PASS carries no remedy: %q", v.Remedy)
			}
			if v.Result == model.UNKNOWN && len(v.Remedy) == 0 && tc.remedy == nil {
				t.Fatalf("an UNKNOWN without a remedy:\n%s", v.Text())
			}
			for _, r := range v.Remedy {
				if !strings.HasPrefix(r, "gtrain ") && !strings.HasPrefix(r, "git -C ") {
					t.Fatalf("remedy %q is not prog-prefixed", r)
				}
			}
		})
	}
}

func findItem(v Verdict, key string) *Item {
	for i, it := range v.Items {
		if it.Kind+" "+it.Name == key {
			return &v.Items[i]
		}
	}
	return nil
}

func TestUnitAndBoardGates(t *testing.T) {
	admitted := func(in *Input, ok bool, faults ...model.FaultResult) {
		in.Policy.Acceptance.RequireCases = []string{"billing/**"}
		in.Facts.Files = []string{"billing/retry.go"}
		in.Facts.Cases = []CaseFact{{ID: "c1", CaseHash: "ch", HarnessHash: "hh", Faults: []string{"f1"}}}
		in.State.Cases["c1"] = []state.CaseAdmission{{Event: "adm-1", CaseAdmitted: model.CaseAdmitted{
			CaseHash: "ch", HarnessHash: "hh", OK: ok, Method: model.AdmitFault, Faults: faults}}}
	}
	caseRun := func(in *Input, r model.Result, def string) {
		receipts(in).put(&model.Receipt{ID: "rc-case", Kind: model.ReceiptCase, Check: CaseCheck("c1"), DefHash: def, Content: tree, Result: r, ExitCode: 3})
	}
	exhaust := func(st *state.State, id, kind, owner string) {
		st.Budgets = map[string]*state.Budget{id: {Event: id, BudgetExhausted: model.BudgetExhausted{Kind: kind, Limit: 3, Used: 3, Owner: owner}}}
	}
	runCases(t, unitInput, []judgeCase{
		{name: "all evidence present", want: model.PASS, item: "check go-test", remedy: []string{}},
		{name: "missing receipt", want: model.UNKNOWN, item: "check go-test", note: "no receipt for this content",
			mut: func(in *Input) { delete(receipts(in), tree+" go-test") }, remedy: []string{"gtrain check u1"}},
		{name: "receipt for other content", want: model.UNKNOWN, item: "check go-test", note: "last pass bound to tree ddddddd, content changed",
			mut: func(in *Input) {
				delete(receipts(in), tree+" go-test")
				unit(in).CheckSteps = map[string]state.StepPass{"go-test": {Content: tree2, SHA: head2}}
			}, remedy: []string{"gtrain check u1"}},
		{name: "stale def_hash", want: model.UNKNOWN, item: "check go-test", note: "another definition of the step",
			mut: func(in *Input) { in.Required[0].DefHash = "d2" }, remedy: []string{"gtrain check u1"}},
		{name: "failed check", want: model.FAIL, item: "check go-test", note: "failed (exit 2)",
			mut: func(in *Input) {
				receipts(in).put(&model.Receipt{Check: "go-test", DefHash: "d1", Content: tree, Result: model.FAIL, ExitCode: 2, Log: "/l/go-test.log"})
			}, remedy: []string{}},
		{name: "failed advisory check", want: model.PASS, item: "check repro", result: "PASS",
			note: "not gating, this repro has never passed on the unit: failed (exit 2)",
			mut: func(in *Input) {
				in.Required = append(in.Required, Required{Name: "repro", DefHash: "d2", Advisory: true})
				receipts(in).put(&model.Receipt{Check: "repro", DefHash: "d2", Content: tree, Result: model.FAIL, ExitCode: 2, Log: "/l/repro.log"})
			}, remedy: []string{}},
		{name: "advisory check never run", want: model.PASS, item: "check repro", result: "PASS",
			note: "not gating, this repro has never passed on the unit: no receipt",
			mut: func(in *Input) {
				in.Required = append(in.Required, Required{Name: "repro", DefHash: "d2", Advisory: true})
			}, remedy: []string{}},
		{name: "advisory check passed, not yet recorded on the unit", want: model.PASS, item: "check repro", result: "PASS",
			note: "not gating until a check of the unit records this pass",
			mut: func(in *Input) {
				in.Required = append(in.Required, Required{Name: "repro", DefHash: "d2", Advisory: true})
				receipts(in).put(pass("repro", "d2"))
			}, remedy: []string{}},
		{name: "only advisory steps, no check ran", want: model.UNKNOWN, item: "check (plan)", note: "the plan has no gating steps and no check ran",
			mut: func(in *Input) { in.Required[0].Advisory = true }, remedy: []string{"gtrain check u1"}},
		{name: "only advisory steps, check on other content", want: model.UNKNOWN, item: "check (plan)", note: "content changed",
			mut: func(in *Input) {
				in.Required[0].Advisory = true
				unit(in).Check = &state.UnitCheck{OK: true, Content: tree2, SHA: head2}
			}, remedy: []string{"gtrain check u1"}},
		{name: "only advisory steps, check passed on content", want: model.PASS, item: "check go-test", result: "PASS", note: "not gating",
			mut: func(in *Input) {
				in.Required[0].Advisory = true
				unit(in).Check = &state.UnitCheck{OK: true, Content: tree, SHA: head}
			}, remedy: []string{}},
		{name: "timed out check", want: model.UNKNOWN, item: "check go-test", note: "timed out",
			mut: func(in *Input) {
				receipts(in).put(&model.Receipt{Check: "go-test", DefHash: "d1", Content: tree, Result: model.UNKNOWN, TimedOut: true})
			}, remedy: []string{"gtrain check u1"}},
		{name: "dirty check", want: model.UNKNOWN, item: "check go-test", note: "dirty worktree",
			mut: func(in *Input) {
				receipts(in).put(&model.Receipt{Check: "go-test", DefHash: "d1", Content: tree, Result: model.PASS, Dirty: true})
			}},
		{name: "reused receipt", want: model.PASS, item: "check go-test", note: "reused receipt, inputs unchanged",
			mut: func(in *Input) {
				receipts(in).put(&model.Receipt{Check: "go-test", DefHash: "d1", Content: tree, Result: model.PASS, ReusedFrom: "rc-0"})
			}},
		{name: "empty plan, check passed on content", want: model.PASS, item: "check (plan)",
			mut: func(in *Input) {
				in.Required = nil
				unit(in).Check = &state.UnitCheck{OK: true, Content: tree, SHA: head}
			}},
		{name: "empty plan, check on other content", want: model.UNKNOWN, item: "check (plan)", note: "content changed",
			mut: func(in *Input) {
				in.Required = nil
				unit(in).Check = &state.UnitCheck{OK: true, Content: tree2}
			}, remedy: []string{"gtrain check u1"}},
		{name: "empty plan, imported check bound by commit", want: model.PASS, item: "check (plan)",
			mut: func(in *Input) {
				in.Required = nil
				unit(in).Check = &state.UnitCheck{OK: true, SHA: head}
			}},
		{name: "no L1 review", want: model.UNKNOWN, item: "review L1", note: "no L1 review",
			mut: func(in *Input) { unit(in).Review = nil }, remedy: []string{"gtrain review u1"}},
		{name: "L1 on other content", want: model.UNKNOWN, item: "review L1", note: "last verdict bound to tree ddddddd, content changed",
			mut: func(in *Input) { unit(in).Review.Content = tree2 }, remedy: []string{"gtrain review u1"}},
		{name: "L1 running on head", want: model.UNKNOWN, item: "review L1", note: "still running",
			mut: func(in *Input) {
				unit(in).Review = nil
				unit(in).ReviewRunning = &state.ReviewRunning{SHA: head, Log: "/l/review.log"}
			}, remedy: []string{"gtrain verdict unit:u1 --gate board"}},
		{name: "L1 incomplete", want: model.UNKNOWN, item: "review L1", note: "no decision",
			mut: func(in *Input) { unit(in).Review.Verdict = model.VerdictIncomplete }, remedy: []string{"gtrain review u1"}},
		{name: "L1 block with an open blocker", want: model.FAIL, item: "review L1", note: "1 open blocker(s): retry loops forever",
			mut: func(in *Input) {
				unit(in).Review.Verdict = model.VerdictBlock
				in.State.Findings = map[string]*state.Finding{
					"f1": {ID: "f1", Review: "rev-1", Class: model.FindingBlocker, Status: "open", Title: "retry loops forever", Where: "retry.go:9"},
					"f2": {ID: "f2", Review: "rev-1", Class: model.FindingSuggestion, Status: "open"},
				}
			}, remedy: []string{}},
		{name: "L1 block whose blockers are resolved", want: model.PASS, item: "review L1", note: "no blocker is open",
			mut: func(in *Input) {
				unit(in).Review.Verdict = model.VerdictBlock
				in.State.Findings = map[string]*state.Finding{
					"f1": {ID: "f1", Review: "rev-1", Class: model.FindingBlocker, Status: "resolved"},
					"f2": {ID: "f2", Review: "rev-1", Class: model.FindingFollowup, Status: "open"},
				}
			}},
		{name: "L1 block without findings", want: model.FAIL, item: "review L1", note: "blocked (codex)",
			mut: func(in *Input) { unit(in).Review.Verdict = model.VerdictBlock }},
		{name: "dependency not aboard", want: model.UNKNOWN, item: "deps base-unit", note: "not aboard train/1",
			mut:    func(in *Input) { unit(in).DependsOn = []string{"base-unit"} },
			remedy: []string{"gtrain board base-unit --train 1"}},
		{name: "dependency aboard", want: model.PASS, item: "deps base-unit", note: "aboard",
			mut: func(in *Input) {
				unit(in).DependsOn = []string{"base-unit"}
				in.State.Trains["train/1"].Units = []model.TrainUnit{{Name: "base-unit"}}
			}},
		{name: "dependency aboard the train below", want: model.PASS, item: "deps base-unit", note: "aboard train/0",
			mut: func(in *Input) {
				unit(in).DependsOn = []string{"base-unit"}
				in.State.Trains["train/1"].ParentTrain = "train/0"
				in.State.Trains["train/0"] = &state.Train{Branch: "train/0", Status: state.TrainDispatched, Units: []model.TrainUnit{{Name: "base-unit"}}}
			}},
		{name: "dependency landed", want: model.PASS, item: "deps base-unit", note: "landed",
			mut: func(in *Input) {
				unit(in).DependsOn = []string{"base-unit"}
				in.State.Units["base-unit"] = &state.Unit{Name: "base-unit", Status: state.UnitLanded}
			}},
		{name: "dependency without a train", want: model.UNKNOWN, item: "deps base-unit", note: "no target train",
			mut: func(in *Input) { unit(in).DependsOn = []string{"base-unit"}; in.Train = "" }, remedy: []string{"gtrain board base-unit"}},
		{name: "unit gate ignores dependencies", want: model.PASS, absent: "deps base-unit",
			mut: func(in *Input) { in.Gate = GateUnit; unit(in).DependsOn = []string{"base-unit"} }},
		{name: "required case not admitted", want: model.UNKNOWN, item: "case c1", note: "nothing proves the case can fail",
			mut:    func(in *Input) { admitted(in, true); in.State.Cases = map[string][]state.CaseAdmission{} },
			remedy: []string{"gtrain admit c1 --unit u1"}},
		{name: "case without faults is admitted by observation", want: model.UNKNOWN, item: "case c1",
			mut: func(in *Input) {
				admitted(in, true)
				in.State.Cases = map[string][]state.CaseAdmission{}
				in.Facts.Cases[0].Faults = nil
			}, remedy: []string{"gtrain admit c1 --unit u1 --observed"}},
		{name: "case changed since admission", want: model.UNKNOWN, item: "case c1", note: "admitted for another definition or harness",
			mut: func(in *Input) { admitted(in, true); in.Facts.Cases[0].CaseHash = "ch2" }, remedy: []string{"gtrain admit c1 --unit u1"}},
		{name: "harness changed since admission", want: model.UNKNOWN, item: "case c1", note: "admitted for another definition or harness",
			mut: func(in *Input) { admitted(in, true); in.Facts.Cases[0].HarnessHash = "hh2" }},
		{name: "admission failed", want: model.UNKNOWN, item: "case c1", note: "fault f1 not caught (the case passes with the fault injected)",
			mut: func(in *Input) {
				admitted(in, false, model.FaultResult{Fault: "f1", Reason: "the case passes with the fault injected"})
			}, remedy: []string{"gtrain admit c1 --unit u1"}},
		{name: "admitted case passes", want: model.PASS, item: "case c1", note: "admitted (fault), passes",
			mut: func(in *Input) { admitted(in, true); caseRun(in, model.PASS, "ch") }},
		{name: "admitted case fails on content", want: model.FAIL, item: "case c1", note: "failed (exit 3) on this content",
			mut: func(in *Input) { admitted(in, true); caseRun(in, model.FAIL, "ch") }, remedy: []string{}},
		{name: "admitted case not run on content", want: model.UNKNOWN, item: "case c1", note: "no receipt for this content",
			mut: func(in *Input) { admitted(in, true) }, remedy: []string{"gtrain admit c1 --unit u1"}},
		{name: "admitted case run under an old definition", want: model.UNKNOWN, item: "case c1", note: "another definition",
			mut: func(in *Input) { admitted(in, true); caseRun(in, model.PASS, "ch0") }},
		{name: "changed file no case covers", want: model.UNKNOWN, item: "case (none)", note: "no acceptance case covers billing/new.go",
			mut: func(in *Input) { in.Facts.Uncovered = []string{"billing/new.go"} }, remedy: []string{"gtrain policy check"}},
		{name: "contract sealed after the fork", want: model.UNKNOWN, item: "contract 1", note: "contract sealed at 9999999 after the unit forked at fffffff; rebase the unit onto eeeeeee",
			mut: func(in *Input) {
				in.State.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: sealed}}
				in.State.Trains["train/1"].ContractSHA = floor
				in.Facts.ContractInFork = new(bool)
			}, remedy: []string{"gtrain rebase u1 --onto " + floor}},
		{name: "contract sealed after the fork, worktree gone", want: model.UNKNOWN, item: "contract 1", note: "rebase the unit onto 9999999",
			mut: func(in *Input) {
				in.State.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: sealed}}
				in.Facts.ContractInFork, in.Facts.Worktree = new(bool), ""
				unit(in).Branch = "unit/u1"
			}, remedy: []string{"gtrain note u1 'rebase onto the sealed contract of train/1: git rebase --onto " + sealed + " " + fork +
				" unit/u1, then gtrain adopt u1 --base " + sealed + " --train 1'"}},
		{name: "contract below the fork", want: model.PASS, item: "contract 1",
			mut: func(in *Input) {
				in.State.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: sealed}}
				yes := true
				in.Facts.ContractInFork = &yes
			}},
		{name: "a boarded unit is past the contract check", want: model.PASS, absent: "contract 1",
			mut: func(in *Input) {
				in.State.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: sealed}}
				in.Facts.ContractInFork = new(bool)
				unit(in).Status, unit(in).BoardedTrain = state.UnitBoarded, "train/1"
			}},
		{name: "contract ancestry unknown", want: model.UNKNOWN, item: "contract 1", note: "cannot tell",
			mut: func(in *Input) {
				in.State.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: sealed}}
			}},
		{name: "review budget exhausted names the owner", want: model.UNKNOWN, item: "budget review-heads", note: "review-heads budget exhausted (3/3); lead decides",
			mut: func(in *Input) {
				exhaust(in.State, "ev-b", model.BudgetReviewHeads, "lead")
				unit(in).Exhausted = map[string]string{model.BudgetReviewHeads: "ev-b"}
				unit(in).Review = nil
			}, remedy: []string{"gtrain review u1", "gtrain note u1 'lead: the review-heads budget of unit:u1 is exhausted (3/3); decide whether it passes the board gate (--override --reason)'"}},
		{name: "an L1 pass of this head settles the review budget", want: model.PASS, absent: "budget review-heads",
			mut: func(in *Input) {
				exhaust(in.State, "ev-b", model.BudgetReviewHeads, "lead")
				unit(in).Exhausted = map[string]string{model.BudgetReviewHeads: "ev-b"}
			}},
		{name: "so does a block whose blockers are all closed", want: model.PASS, absent: "budget review-heads",
			mut: func(in *Input) {
				exhaust(in.State, "ev-b", model.BudgetReviewHeads, "lead")
				unit(in).Exhausted = map[string]string{model.BudgetReviewHeads: "ev-b"}
				unit(in).Review.Verdict = model.VerdictBlock
				in.State.Findings = map[string]*state.Finding{"f1": {ID: "f1", Unit: "u1", Review: "rev-1", Class: model.FindingBlocker, Status: "resolved"}}
			}},
		{name: "a stale L1 leaves the review budget to the owner", want: model.UNKNOWN, item: "budget review-heads",
			mut: func(in *Input) {
				exhaust(in.State, "ev-b", model.BudgetReviewHeads, "lead")
				unit(in).Exhausted = map[string]string{model.BudgetReviewHeads: "ev-b"}
				unit(in).Review.Content, unit(in).Review.SHA = tree2, head2
			}},
		{name: "budget exhausted without an owner", want: model.UNKNOWN, item: "budget attempts", note: "a person decides",
			mut: func(in *Input) {
				exhaust(in.State, "ev-b", model.BudgetAttempts, "")
				unit(in).Exhausted = map[string]string{model.BudgetAttempts: "ev-b"}
				unit(in).Review.Content, unit(in).Review.SHA = tree2, head2
			}},
		{name: "attempts budget settled once checks and L1 pass", want: model.PASS, absent: "budget attempts",
			mut: func(in *Input) {
				exhaust(in.State, "ev-b", model.BudgetAttempts, "human:tester")
				unit(in).Exhausted = map[string]string{model.BudgetAttempts: "ev-b"}
			}},
		{name: "attempts budget stays blocking when checks have not passed", want: model.UNKNOWN, item: "budget attempts", note: "attempts budget exhausted",
			mut: func(in *Input) {
				exhaust(in.State, "ev-b", model.BudgetAttempts, "human:tester")
				unit(in).Exhausted = map[string]string{model.BudgetAttempts: "ev-b"}
				in.Receipts = fakeReceipts{}
			}},
		{name: "full train refuses boarding", want: model.UNKNOWN, item: "budget train-capacity", note: "train-capacity budget exhausted",
			mut: func(in *Input) {
				exhaust(in.State, "ev-c", model.BudgetTrainCapacity, "release manager")
				in.State.Trains["train/1"].Exhausted = map[string]string{model.BudgetTrainCapacity: "ev-c"}
			}},
		{name: "full train does not affect the unit gate", want: model.PASS, absent: "budget train-capacity",
			mut: func(in *Input) {
				in.Gate = GateUnit
				exhaust(in.State, "ev-c", model.BudgetTrainCapacity, "")
				in.State.Trains["train/1"].Exhausted = map[string]string{model.BudgetTrainCapacity: "ev-c"}
			}},
		{name: "unregistered unit", want: model.UNKNOWN, item: "subject u1", note: "is not registered",
			mut: func(in *Input) { delete(in.State.Units, "u1") }, remedy: []string{"gtrain adopt u1"}},
		{name: "no content", want: model.UNKNOWN, item: "subject u1", note: "no content to judge",
			mut: func(in *Input) { in.Content = "" }},
		{name: "a train given to a unit gate", want: model.UNKNOWN, item: "subject train:train/1",
			mut: func(in *Input) { in.Subject = model.TrainSubject("train/1") }},
		{name: "unknown gate", want: model.UNKNOWN, item: "subject land", note: "unknown gate",
			mut: func(in *Input) { in.Gate = "land" }},
	})
}

// trainInput is a two-unit train that passes the dispatch gate.
func trainInput() Input {
	st := state.New()
	st.Trains["train/1"] = &state.Train{Branch: "train/1", Status: state.TrainAssembling,
		Units:    []model.TrainUnit{{Name: "a"}, {Name: "b"}},
		Coupling: state.Coupling{Verdict: model.VerdictPass, Content: tree, SHA: head, ReportPath: "/r/l2.md"}}
	rc := fakeReceipts{}
	rc.put(pass("go-test", "d1"))
	return Input{
		Gate: GateDispatch, Subject: model.TrainSubject("train/1"), Content: tree, State: st, Receipts: rc,
		Policy: policy.Default(), Required: []Required{{Name: "go-test", DefHash: "d1"}},
		Facts: Facts{Head: head, OpenPRs: 1, OpenPRList: []string{"#3 (feat/x)"}}, Prog: "gtrain",
	}
}

func train(in *Input) *state.Train { return in.State.Trains["train/1"] }

func TestTrainAndDispatchGates(t *testing.T) {
	runCases(t, trainInput, []judgeCase{
		{name: "all evidence present", want: model.PASS, item: "prs open", note: "1 open train PR(s), max 2", remedy: []string{}},
		{name: "missing train check", want: model.UNKNOWN, item: "check go-test", note: "no receipt",
			mut: func(in *Input) { delete(receipts(in), tree+" go-test") }, remedy: []string{"gtrain check --train 1"}},
		{name: "stale train check definition", want: model.UNKNOWN, item: "check go-test", note: "another definition",
			mut: func(in *Input) { in.Required[0].DefHash = "d9" }, remedy: []string{"gtrain check --train 1"}},
		{name: "empty plan uses the last train check", want: model.UNKNOWN, item: "check (plan)", note: "content changed",
			mut: func(in *Input) {
				in.Required = nil
				in.State.TrainChecks = []state.TrainCheck{{Train: "train/1", OK: true, Content: tree2}}
			}},
		{name: "empty plan, imported passing tip", want: model.PASS, item: "check (plan)",
			mut: func(in *Input) { in.Required = nil; train(in).CheckedSHA = head }},
		{name: "no L2", want: model.UNKNOWN, item: "review L2", note: "no L2 coupling review",
			mut: func(in *Input) { train(in).Coupling = state.Coupling{} }, remedy: []string{"gtrain coupling --train 1"}},
		{name: "L2 on other content", want: model.UNKNOWN, item: "review L2", note: "last verdict bound to tree ddddddd",
			mut: func(in *Input) { train(in).Coupling.Content = tree2 }, remedy: []string{"gtrain coupling --train 1"}},
		{name: "L2 block", want: model.FAIL, item: "review L2", note: "blocked: schema drift",
			mut: func(in *Input) {
				train(in).Coupling.Verdict, train(in).Coupling.Summary = model.VerdictBlock, "schema drift"
			}},
		{name: "L2 block with an open blocker", want: model.FAIL, item: "review L2", note: "1 open blocker(s): lock order (x/a.go:3)",
			mut: func(in *Input) {
				train(in).Coupling.Verdict, train(in).Coupling.Accounted = model.VerdictBlock, true
				in.State.Findings["f1"] = &state.Finding{ID: "f1", Train: "train/1", Class: model.FindingBlocker, Status: "open", Title: "lock order", Where: "x/a.go:3"}
			}},
		{name: "L2 pass that left a blocker open", want: model.FAIL, item: "review L2", note: "1 open blocker(s): lock order (x/a.go:3)",
			mut: func(in *Input) {
				in.State.Findings["f1"] = &state.Finding{ID: "f1", Train: "train/1", Class: model.FindingBlocker, Status: "open", Title: "lock order", Where: "x/a.go:3"}
			}},
		{name: "L2 block whose findings do not block", want: model.PASS, item: "review L2", note: "blocked, but no blocker is open",
			mut: func(in *Input) {
				train(in).Coupling.Verdict, train(in).Coupling.Accounted = model.VerdictBlock, true
				in.State.Findings["f1"] = &state.Finding{ID: "f1", Train: "train/1", Class: model.FindingFollowup, Status: "open"}
				in.State.Findings["f2"] = &state.Finding{ID: "f2", Train: "train/2", Class: model.FindingBlocker, Status: "open"}
			}},
		{name: "spent L2 budget is settled by a passing L2", want: model.PASS, item: "review L2", absent: "budget coupling-heads",
			mut: func(in *Input) {
				train(in).Exhausted = map[string]string{model.BudgetCouplingHeads: "b1"}
				in.State.Budgets = map[string]*state.Budget{"b1": {BudgetExhausted: model.BudgetExhausted{Kind: model.BudgetCouplingHeads, Limit: 3, Used: 3, Owner: "agent:x"}}}
			}},
		{name: "spent L2 budget without a passing L2: the owner decides", want: model.FAIL, item: "budget coupling-heads", result: "UNKNOWN", note: "coupling-heads budget exhausted (3/3); agent:x decides",
			mut: func(in *Input) {
				train(in).Coupling.Verdict, train(in).Coupling.Accounted = model.VerdictBlock, true
				in.State.Findings["f1"] = &state.Finding{ID: "f1", Train: "train/1", Class: model.FindingBlocker, Status: "open", Title: "crash", Where: "x/a.go:3"}
				train(in).Exhausted = map[string]string{model.BudgetCouplingHeads: "b1"}
				in.State.Budgets = map[string]*state.Budget{"b1": {BudgetExhausted: model.BudgetExhausted{Kind: model.BudgetCouplingHeads, Limit: 3, Used: 3, Owner: "agent:x"}}}
			}},
		{name: "single-unit train needs its recorded L2", want: model.UNKNOWN, item: "review L2", note: "no L2 coupling review",
			mut:    func(in *Input) { train(in).Units = train(in).Units[:1]; train(in).Coupling = state.Coupling{} },
			remedy: []string{"gtrain coupling --train 1"}},
		{name: "single-unit train with stale L2", want: model.UNKNOWN, item: "review L2", note: "content changed",
			mut: func(in *Input) { train(in).Units = train(in).Units[:1]; train(in).Coupling.Content = tree2 }},
		{name: "single-unit train with its auto-pass", want: model.PASS, item: "review L2",
			mut: func(in *Input) { train(in).Units = train(in).Units[:1] }},
		{name: "WIP limit reached", want: model.FAIL, item: "prs open", note: "WIP PR limit reached (2 open train PRs: #3 (feat/x), #4 (feat/y); max allowed is 2)",
			mut: func(in *Input) { in.Facts.OpenPRs, in.Facts.OpenPRList = 2, []string{"#3 (feat/x)", "#4 (feat/y)"} }},
		{name: "WIP limit from policy", want: model.PASS, item: "prs open",
			mut: func(in *Input) { in.Policy.Forge.MaxOpenPRs = 3; in.Facts.OpenPRs = 2 }},
		{name: "open PRs unknown", want: model.UNKNOWN, item: "prs open", note: "open train PRs unknown: tea: timeout",
			mut: func(in *Input) { in.Facts.OpenPRs, in.Facts.ForgeError = -1, "tea: timeout" }, remedy: []string{"gtrain verdict train:train/1 --gate dispatch"}},
		{name: "an existing PR counts itself", want: model.PASS, item: "prs open", note: "PR #7 and 1 other open train PR(s), max 2",
			mut: func(in *Input) { train(in).PR.Number = 7 }},
		{name: "an existing PR over the limit", want: model.FAIL, item: "prs open", note: "WIP PR limit exceeded (PR #7 and 2 other open train PRs",
			mut: func(in *Input) { train(in).PR.Number = 7; in.Facts.OpenPRs = 2 }},
		{name: "an existing PR with the count unknown", want: model.UNKNOWN, item: "prs open", note: "open train PRs unknown",
			mut: func(in *Input) { train(in).PR.Number = 7; in.Facts.OpenPRs = -1 }},
		{name: "empty train has nothing to dispatch", want: model.FAIL, item: "review L2", note: "train/1 has no boarded units to dispatch",
			mut: func(in *Input) { train(in).Units = nil }},
		{name: "sync-only train needs an L2 of its sync layer", want: model.UNKNOWN, item: "review L2", note: "no L2 coupling review",
			mut: func(in *Input) {
				train(in).Units, train(in).Coupling = nil, state.Coupling{}
				train(in).Sync = &model.SyncRecord{MergeSHA: "m1", VendorSHA: "v1"}
			}, remedy: []string{"gtrain coupling --train 1"}},
		{name: "sync-only train with its L2 dispatches", want: model.PASS, item: "review L2", note: "pass",
			mut: func(in *Input) {
				train(in).Units = nil
				train(in).Sync = &model.SyncRecord{MergeSHA: "m1", VendorSHA: "v1"}
			}},
		{name: "empty train is judged on its own", want: model.PASS, item: "review L2", note: "no boarded units",
			mut: func(in *Input) { in.Gate = GateTrain; train(in).Units = nil }},
		{name: "empty train budget asks the owner to override", want: model.UNKNOWN, item: "budget attempts", note: "ops decides",
			mut: func(in *Input) {
				in.Gate = GateTrain
				train(in).Units = nil
				in.State.Budgets = map[string]*state.Budget{"ev-a": {BudgetExhausted: model.BudgetExhausted{Kind: model.BudgetAttempts, Limit: 2, Used: 2, Owner: "ops"}}}
				train(in).Exhausted = map[string]string{model.BudgetAttempts: "ev-a"}
			}, remedy: []string{"gtrain dispatch --train 1 --override --reason 'the attempts budget of train:train/1 is exhausted (2/2); owner: ops'"}},
		{name: "train gate has no PR limit", want: model.PASS, absent: "prs open",
			mut: func(in *Input) { in.Gate = GateTrain; in.Facts.OpenPRs = 9 }},
		{name: "train budget exhausted notes the first unit", want: model.UNKNOWN, item: "budget attempts",
			mut: func(in *Input) {
				in.State.Budgets = map[string]*state.Budget{"ev-a": {BudgetExhausted: model.BudgetExhausted{Kind: model.BudgetAttempts, Limit: 2, Used: 2}}}
				train(in).Exhausted = map[string]string{model.BudgetAttempts: "ev-a"}
			}, remedy: []string{"gtrain note a 'a person: the attempts budget of train:train/1 is exhausted (2/2); decide whether it passes the dispatch gate (--override --reason)'"}},
		{name: "full train still dispatches", want: model.PASS, absent: "budget train-capacity",
			mut: func(in *Input) { train(in).Exhausted = map[string]string{model.BudgetTrainCapacity: "ev-x"} }},
		{name: "unknown train", want: model.UNKNOWN, item: "subject train/2", note: "not found",
			mut: func(in *Input) { in.Subject = model.TrainSubject("train/2") }, remedy: []string{"gtrain status"}},
		{name: "train without content", want: model.UNKNOWN, item: "subject train/1", note: "no content to judge",
			mut: func(in *Input) { in.Content = "" }, remedy: []string{"gtrain check --train 1"}},
		{name: "a unit given to a train gate", want: model.UNKNOWN, item: "subject unit:u1",
			mut: func(in *Input) { in.Subject = model.UnitSubject("u1") }},
	})
}

// mergeInput is a dispatched train whose PR is green at the tip.
func mergeInput() Input {
	st := state.New()
	st.Trains["train/1"] = &state.Train{Branch: "train/1", Status: state.TrainDispatched, PR: model.PR{Number: 7},
		CI: &state.CIState{CIObserved: model.CIObserved{Number: 7, State: "OPEN", Mergeable: "MERGEABLE", HeadSHA: head,
			Checks: []model.CICheck{{Name: "ci/test", Bucket: "pass"}}, Receipt: "rc-ci"}}}
	return Input{
		Gate: GateMerge, Subject: model.TrainSubject("train/1"), Content: tree, State: st, Receipts: fakeReceipts{}.with(ciReceipt(model.PASS)),
		Policy: policy.Default(), Facts: Facts{Head: head, PRHead: head, OpenPRs: -1, Files: []string{"billing/retry.go"}}, Prog: "gtrain",
	}
}

// ciReceipt is the receipt `ci` writes for the PR head's tree: the forge's
// conclusion and why it is not PASS.
func ciReceipt(res model.Result, problems ...string) *model.Receipt {
	return &model.Receipt{ID: "rc-ci", Kind: model.ReceiptCI, Check: model.CIReceiptCheck, Content: tree, Commit: head,
		Subject: model.TrainSubject("train/1"), Result: res, Problems: problems, Origin: "forge", Log: "https://forge/pulls/7"}
}

func (f fakeReceipts) with(rc *model.Receipt) fakeReceipts { f.put(rc); return f }

func TestMergeGate(t *testing.T) {
	ci := func(in *Input) *state.CIState { return train(in).CI }
	sensitive := func(in *Input) {
		in.Policy.Sensitive = policy.Sensitive{Paths: []string{"billing/**"}, RequireHuman: true}
	}
	runCases(t, mergeInput, []judgeCase{
		{name: "green PR at the tip", want: model.PASS, item: "ci remote", note: "1 CI check(s) passed", remedy: []string{}},
		{name: "no PR yet", want: model.UNKNOWN, item: "pr head", note: "no PR yet",
			mut: func(in *Input) { train(in).PR.Number = 0 }, remedy: []string{"gtrain dispatch --train 1"}},
		{name: "PR head is not the train tip", want: model.UNKNOWN, item: "pr head", note: "remote PR head bbbbbbb != local train aaaaaaa",
			mut: func(in *Input) { in.Facts.PRHead = head2 }, remedy: []string{"gtrain dispatch --train 1"}},
		{name: "PR head unknown falls back on the CI observation", want: model.PASS, item: "pr head",
			mut: func(in *Input) { in.Facts.PRHead = "" }},
		{name: "PR head never observed", want: model.UNKNOWN, item: "pr head", note: "head of PR #7 unknown: forge down",
			mut: func(in *Input) {
				in.Facts.PRHead, in.Facts.ForgeError = "", "forge down"
				train(in).CI = nil
			}, remedy: []string{"gtrain ci --train 1"}},
		{name: "no CI receipt", want: model.UNKNOWN, item: "ci remote", note: "no CI observation",
			mut: func(in *Input) { train(in).CI = nil }, remedy: []string{"gtrain ci --train 1"}},
		{name: "CI of another PR at the same head", want: model.UNKNOWN, item: "ci remote", note: "CI observed on PR #6; the train's PR is #7",
			mut: func(in *Input) { ci(in).Number = 6 }, remedy: []string{"gtrain ci --train 1"}},
		{name: "PR head is not taken from another PR's CI", want: model.UNKNOWN, item: "pr head", note: "head of PR #7 unknown",
			mut: func(in *Input) { ci(in).Number, in.Facts.PRHead = 6, "" }},
		{name: "merge budget asks the owner to override", want: model.UNKNOWN, item: "budget attempts",
			mut: func(in *Input) {
				in.State.Budgets = map[string]*state.Budget{"ev-a": {BudgetExhausted: model.BudgetExhausted{Kind: model.BudgetAttempts, Limit: 1, Used: 1}}}
				train(in).Exhausted = map[string]string{model.BudgetAttempts: "ev-a"}
			}, remedy: []string{"gtrain pr --merge --train 1 --override --reason 'the attempts budget of train:train/1 is exhausted (1/1); owner: a person'"}},
		{name: "CI of an older head", want: model.UNKNOWN, item: "ci remote", note: "CI observed on bbbbbbb; the train tip is aaaaaaa",
			mut: func(in *Input) { ci(in).HeadSHA = head2 }, remedy: []string{"gtrain ci --train 1"}},
		{name: "no CI receipt for the tip's tree", want: model.UNKNOWN, item: "ci remote", note: "no CI receipt for tree ccccccc",
			mut: func(in *Input) { delete(receipts(in), "id rc-ci") }, remedy: []string{"gtrain ci --train 1"}},
		{name: "an observation without a receipt", want: model.UNKNOWN, item: "ci remote", note: "no CI receipt for tree ccccccc",
			mut: func(in *Input) { ci(in).Receipt = "" }, remedy: []string{"gtrain ci --train 1"}},
		{name: "a newer receipt of another train with the same tree does not decide", want: model.FAIL, item: "ci remote", note: "1 failing CI check(s): ci/test",
			mut: func(in *Input) {
				receipts(in).put(ciReceipt(model.FAIL, "1 failing CI check(s): ci/test"))
				other := ciReceipt(model.PASS)
				other.ID, other.Subject, other.Commit = "rc-other", model.TrainSubject("train/2"), head2
				receipts(in).put(other) // the latest for the tree
			}, remedy: []string{}},
		{name: "the observation's receipt names another train", want: model.UNKNOWN, item: "ci remote",
			note: "CI receipt rc-ci records train:train/2 @ aaaaaaa, not PR #7 of train/1 @ aaaaaaa",
			mut: func(in *Input) {
				rc := ciReceipt(model.PASS)
				rc.Subject = model.TrainSubject("train/2")
				receipts(in).put(rc)
			}, remedy: []string{"gtrain ci --train 1"}},
		{name: "the receipt decides, not the folded observation", want: model.FAIL, item: "ci remote", note: "1 failing CI check(s): ci/test",
			mut: func(in *Input) { receipts(in).put(ciReceipt(model.FAIL, "1 failing CI check(s): ci/test")) }, remedy: []string{}},
		{name: "failing CI links the failing check", want: model.FAIL, item: "ci remote", note: "1 failing CI check(s): ci/test",
			mut: func(in *Input) {
				ci(in).Checks[0].Bucket, ci(in).Checks[0].URL = "fail", "https://ci/1"
				receipts(in).put(ciReceipt(model.FAIL, "1 failing CI check(s): ci/test"))
			}, remedy: []string{}},
		{name: "pending CI", want: model.UNKNOWN, item: "ci remote", note: "1 pending CI check(s): ci/test",
			mut: func(in *Input) { receipts(in).put(ciReceipt(model.UNKNOWN, "1 pending CI check(s): ci/test")) }, remedy: []string{"gtrain ci --train 1"}},
		{name: "no CI checks reported", want: model.UNKNOWN, item: "ci remote", note: "no CI checks reported",
			mut: func(in *Input) { receipts(in).put(ciReceipt(model.UNKNOWN, "no CI checks reported")) }, remedy: []string{"gtrain ci --train 1"}},
		{name: "merge conflict", want: model.FAIL, item: "ci remote", note: "PR has merge conflicts with target base",
			mut: func(in *Input) {
				ci(in).Mergeable = "CONFLICTING"
				receipts(in).put(ciReceipt(model.FAIL, "PR has merge conflicts with target base"))
			}, remedy: []string{"gtrain restack 1", "gtrain dispatch --train 1"}},
		{name: "PR closed", want: model.FAIL, item: "ci remote", note: "PR is CLOSED",
			mut: func(in *Input) { receipts(in).put(ciReceipt(model.FAIL, "PR is CLOSED")) }},
		{name: "changes requested", want: model.FAIL, item: "ci remote", note: "changes requested",
			mut: func(in *Input) { receipts(in).put(ciReceipt(model.FAIL, "changes requested")) }},
		{name: "sensitive paths without a person", want: model.UNKNOWN, item: "human merge", note: "sensitive paths (billing/retry.go) need a person",
			mut: sensitive, remedy: []string{"gtrain ci --train 1"}},
		{name: "sensitive paths confirmed at the tip", want: model.PASS, item: "human merge", note: "confirmed by alice (pr-approval)",
			mut: func(in *Input) {
				sensitive(in)
				train(in).HumanConfirmed = []state.HumanConfirmation{{HumanConfirmed: model.HumanConfirmed{Gate: "merge", Source: "pr-approval", Login: "alice", Head: head}}}
			}},
		{name: "confirmation of an older tip", want: model.UNKNOWN, item: "human merge",
			mut: func(in *Input) {
				sensitive(in)
				train(in).HumanConfirmed = []state.HumanConfirmation{{HumanConfirmed: model.HumanConfirmed{Gate: "merge", Source: "tty", Head: head2}}}
			}},
		{name: "sensitive paths without require_human", want: model.PASS, absent: "human merge",
			mut: func(in *Input) { sensitive(in); in.Policy.Sensitive.RequireHuman = false }},
		{name: "untouched sensitive paths", want: model.PASS, absent: "human merge",
			mut: func(in *Input) { sensitive(in); in.Facts.Files = []string{"docs/readme.md"} }},
	})
}

func TestOverrideNeverChangesTheVerdict(t *testing.T) {
	for _, base := range []func() Input{unitInput, trainInput, mergeInput} {
		in := base()
		in.Required = append(in.Required, Required{Name: "lint", DefHash: "d3"}) // no receipt: UNKNOWN
		before := Evaluate(in)
		subj := in.Subject
		in.State.Overrides = append(in.State.Overrides, state.Override{ID: "ov-1", Subject: subj, Content: tree, Gate: string(in.Gate), Result: before.Result, Reason: "ship it"})
		if u := in.State.Units[subj.Name]; u != nil {
			u.Overrides = []string{"ov-1"}
		}
		if tr := in.State.Train(subj.Name); tr != nil {
			tr.Overrides = []string{"ov-1"}
		}
		after := Evaluate(in)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("%s: an override changed the verdict:\n%s\n%s", in.Gate, before.Text(), after.Text())
		}
	}
}

func TestEvaluateIsPureOnItsInput(t *testing.T) {
	in := unitInput()
	in.State, in.Policy, in.Receipts = nil, nil, nil
	v := Evaluate(in)
	if v.Result != model.UNKNOWN || v.Items == nil {
		t.Fatalf("%+v", v)
	}
}

func TestRemediesQuoteForTheShell(t *testing.T) {
	if got := command("gtrain", "note", "u1", "it's done; ok"); got != `gtrain note u1 'it'\''s done; ok'` {
		t.Fatalf("%s", got)
	}
	if got := command("gtrain", "check", "--train", ""); got != "gtrain check --train ''" {
		t.Fatalf("%s", got)
	}
}

func TestTextIncludesGateRemedies(t *testing.T) {
	v := Verdict{
		Gate: GateBoard, Subject: model.UnitSubject("billing-retry"), Content: "4f1c2ab" + strings.Repeat("0", 33), Result: model.UNKNOWN,
		Items: []Item{
			{Kind: ItemCheck, Name: "go-test", Result: model.PASS, Note: "reused receipt, inputs unchanged"},
			{Kind: ItemReview, Name: "L1", Result: model.UNKNOWN, Note: "last verdict bound to tree 9d03e77, content changed"},
			{Kind: ItemDeps, Name: "billing-schema", Result: model.PASS, Note: "aboard"},
		},
		Remedy: []string{"train review billing-retry"},
	}
	want := "UNKNOWN  unit billing-retry @ tree 4f1c2ab\n" +
		"  check   go-test         PASS     reused receipt, inputs unchanged\n" +
		"  review  L1              UNKNOWN  last verdict bound to tree 9d03e77, content changed\n" +
		"  deps    billing-schema  PASS     aboard\n" +
		"remedy:\n" +
		"  train review billing-retry\n"
	if got := v.Text(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestTextNamesLogsAndTheJudgeRef(t *testing.T) {
	v := Verdict{
		Gate: GateUnit, Subject: model.UnitSubject("u1"), Result: model.FAIL,
		Items: []Item{
			{Kind: ItemCheck, Name: "go-test", Result: model.FAIL, Note: "failed (exit 1)", Log: "/l/go-test.log"},
			{Kind: ItemCheck, Name: "lint", Result: model.PASS, Log: "/l/lint.log"},
		},
		JudgeRef: "v0.2.0", JudgeRefAt: head,
	}
	want := "FAIL  unit u1 @ tree (unknown)\n" +
		"  check  go-test  FAIL  failed (exit 1) (log: /l/go-test.log)\n" +
		"  check  lint     PASS\n" +
		"judge_ref v0.2.0 (policy at aaaaaaa)\n"
	if got := v.Text(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestVerdictJSONFields(t *testing.T) {
	in := unitInput()
	in.JudgeRef, in.JudgeRefAt = "v1", head
	delete(receipts(&in), tree+" go-test")
	b, err := json.Marshal(Evaluate(in))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"gate", "subject", "content", "result", "items", "remedy", "judge_ref", "judge_ref_at"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("no %q in %s", k, b)
		}
	}
	if fmt.Sprint(got["result"]) != "UNKNOWN" || fmt.Sprint(got["judge_ref"]) != "v1" {
		t.Fatalf("%s", b)
	}
}
