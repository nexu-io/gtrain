package cli

import (
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/state"
)

// The judge prints remedies as commands to run. Every one of them must name
// a command that exists (not a stub) and parse with exactly those flags.

const (
	rmTree   = "cccccccccccccccccccccccccccccccccccccccc"
	rmHead   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rmHead2  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	rmFork   = "ffffffffffffffffffffffffffffffffffffffff"
	rmSealed = "9999999999999999999999999999999999999999"
)

type rmReceipts map[string]*model.Receipt

func (r rmReceipts) Latest(content, check string) (*model.Receipt, error) {
	return r[content+" "+check], nil
}

func (r rmReceipts) Get(content, check, id string) (*model.Receipt, error) {
	if rc := r[content+" "+check]; rc != nil && rc.ID == id {
		return rc, nil
	}
	return nil, nil
}

// rmState: open unit u1 on train/1 (assembling) with nothing recorded,
// built on u0 (aboard) and u9 (not aboard), a dispatched train/2 with a PR,
// an empty train/3.
func rmState() *state.State {
	st := state.New()
	st.Units["u1"] = &state.Unit{Name: "u1", Status: state.UnitOpen, ForkPoint: rmFork, TargetTrain: "train/1", Branch: "unit/u1",
		DependsOn: []string{"u0", "u9"}}
	st.Units["u0"] = &state.Unit{Name: "u0", Status: state.UnitOpen, ForkPoint: rmFork, TargetTrain: "train/1"}
	st.Units["u9"] = &state.Unit{Name: "u9", Status: state.UnitOpen, ForkPoint: rmFork, TargetTrain: "train/1"}
	st.Trains["train/1"] = &state.Train{Branch: "train/1", Status: state.TrainAssembling,
		Units: []model.TrainUnit{{Name: "u0"}}}
	st.Trains["train/2"] = &state.Train{Branch: "train/2", Status: state.TrainDispatched, PR: model.PR{Number: 7},
		Units: []model.TrainUnit{{Name: "u2"}}}
	st.Trains["train/3"] = &state.Train{Branch: "train/3", Status: state.TrainAssembling}
	return st
}

func rmExhaust(st *state.State, id, kind string) map[string]string {
	if st.Budgets == nil {
		st.Budgets = map[string]*state.Budget{}
	}
	st.Budgets[id] = &state.Budget{BudgetExhausted: model.BudgetExhausted{Kind: kind, Limit: 1, Used: 1, Owner: "lead"}}
	return map[string]string{kind: id}
}

// rmScenarios reach every remedy the judge builds.
func rmScenarios() map[string]judge.Input {
	in := func(gate judge.Gate, subj model.Subject, mut func(*judge.Input)) judge.Input {
		i := judge.Input{Gate: gate, Subject: subj, Content: rmTree, State: rmState(), Receipts: rmReceipts{},
			Policy: policy.Default(), Facts: judge.Facts{Head: rmHead, OpenPRs: -1, Worktree: "/w/u1"}, Prog: "gtrain", Train: "train/1"}
		if mut != nil {
			mut(&i)
		}
		return i
	}
	unit, t1, t2, t3 := model.UnitSubject("u1"), model.TrainSubject("train/1"), model.TrainSubject("train/2"), model.TrainSubject("train/3")
	return map[string]judge.Input{
		// check, review, board <dep> --train, contract note with adopt,
		// acceptance cases (admit --observed, admit with faults), policy check.
		"unit with nothing recorded": in(judge.GateBoard, unit, func(i *judge.Input) {
			i.Required = []judge.Required{{Name: "go vet & test", DefHash: "d1"}}
			i.State.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: rmSealed}}
			i.Facts.ContractInFork = new(bool)
			i.Facts.Cases = []judge.CaseFact{{ID: "login-retry", CaseHash: "c1", HarnessHash: "h1"}, {ID: "fault-case", CaseHash: "c2", HarnessHash: "h2", Faults: []string{"f1"}}}
			i.Facts.Uncovered = []string{"billing/new.go"}
			i.State.Units["u1"].Exhausted = rmExhaust(i.State, "ev-1", model.BudgetReviewHeads)
		}),
		"contract note without a worktree": in(judge.GateBoard, unit, func(i *judge.Input) {
			i.State.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: rmSealed}}
			i.Facts.ContractInFork, i.Facts.Worktree = new(bool), ""
		}),
		"contract ancestry unknown": in(judge.GateBoard, unit, func(i *judge.Input) {
			i.State.Contracts = map[string]*state.Contract{"train/1": {Train: "train/1", SHA: rmSealed}}
		}),
		"review in flight":            in(judge.GateUnit, unit, func(i *judge.Input) { i.State.Units["u1"].ReviewRunning = &state.ReviewRunning{SHA: rmHead} }),
		"dep without a target train":  in(judge.GateBoard, unit, func(i *judge.Input) { i.Train = "" }),
		"unregistered unit":           in(judge.GateBoard, model.UnitSubject("ghost"), nil),
		"unit without content":        in(judge.GateUnit, unit, func(i *judge.Input) { i.Content = "" }),
		"unit given to a train gate":  in(judge.GateDispatch, unit, nil),
		"train given to a unit gate":  in(judge.GateUnit, t1, nil),
		"unknown train":               in(judge.GateTrain, model.TrainSubject("train/9"), nil),
		"train without content":       in(judge.GateDispatch, t1, func(i *judge.Input) { i.Content = "" }),
		"train with nothing recorded": in(judge.GateDispatch, t1, func(i *judge.Input) { i.Required = []judge.Required{{Name: "go vet & test", DefHash: "d1"}} }),
		"train budget with units": in(judge.GateDispatch, t1, func(i *judge.Input) {
			i.State.Trains["train/1"].Exhausted = rmExhaust(i.State, "ev-2", model.BudgetAttempts)
		}),
		"empty train budget at dispatch": in(judge.GateDispatch, t3, func(i *judge.Input) {
			i.State.Trains["train/3"].Exhausted = rmExhaust(i.State, "ev-3", model.BudgetAttempts)
		}),
		"empty train budget at merge": in(judge.GateMerge, t3, func(i *judge.Input) {
			i.State.Trains["train/3"].Exhausted = rmExhaust(i.State, "ev-4", model.BudgetAttempts)
		}),
		"merge without a PR":   in(judge.GateMerge, t1, nil),
		"PR head never seen":   in(judge.GateMerge, t2, nil),
		"PR head is not tip":   in(judge.GateMerge, t2, func(i *judge.Input) { i.Facts.PRHead = rmHead2 }),
		"CI pending at tip":    in(judge.GateMerge, t2, func(i *judge.Input) { rmCI(i, model.UNKNOWN, "") }),
		"CI conflict at tip":   in(judge.GateMerge, t2, func(i *judge.Input) { rmCI(i, model.FAIL, "CONFLICTING") }),
		"CI receipt missing":   in(judge.GateMerge, t2, func(i *judge.Input) { rmCI(i, "", "") }),
		"sensitive merge":      in(judge.GateMerge, t2, func(i *judge.Input) { rmCI(i, model.PASS, ""); rmSensitive(i) }),
		"open PRs unknown":     in(judge.GateDispatch, t2, nil),
		"coupling no decision": in(judge.GateTrain, t2, func(i *judge.Input) { i.State.Trains["train/2"].Coupling.Verdict = "incomplete" }),
	}
}

// rmCI records a CI observation of PR #7 at the tip and, unless res is
// empty, its receipt.
func rmCI(i *judge.Input, res model.Result, mergeable string) {
	i.Facts.PRHead = rmHead
	i.State.Trains["train/2"].CI = &state.CIState{CIObserved: model.CIObserved{Number: 7, State: "OPEN", Mergeable: mergeable, HeadSHA: rmHead,
		Checks: []model.CICheck{{Name: "ci/test", Bucket: "pending"}}, Receipt: "rc"}}
	if res != "" {
		i.Receipts.(rmReceipts)[rmTree+" "+model.CIReceiptCheck] = &model.Receipt{ID: "rc", Kind: model.ReceiptCI, Check: model.CIReceiptCheck,
			Content: rmTree, Commit: rmHead, Subject: model.TrainSubject("train/2"), Result: res, Problems: []string{"why"}}
	}
}

func rmSensitive(i *judge.Input) {
	i.Policy.Sensitive = policy.Sensitive{Paths: []string{"billing/**"}, RequireHuman: true}
	i.Facts.Files = []string{"billing/retry.go"}
}

var rmBackticked = regexp.MustCompile("`(gtrain [^`]*)`")

// rmCommands are the commands a verdict tells someone to run: its remedies,
// the commands a note remedy's text asks for, and the commands quoted in
// item notes. "gtrain spawn" is quoted by name, as a hint.
func rmCommands(t *testing.T, v judge.Verdict) []string {
	var out []string
	for _, r := range v.Remedy {
		out = append(out, r)
		argv, err := rmSplit(r)
		if err != nil {
			t.Fatalf("remedy %q: %v", r, err)
		}
		if len(argv) > 2 && argv[1] == "note" {
			for _, text := range argv[3:] {
				if i := strings.Index(text, "gtrain "); i >= 0 {
					out = append(out, text[i:])
				}
			}
		}
	}
	for _, it := range v.Items {
		for _, m := range rmBackticked.FindAllStringSubmatch(it.Note, -1) {
			if m[1] != "gtrain spawn" {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// rmSplit splits a command line the way the judge quotes it (POSIX single
// quotes, '\” for a quote).
func rmSplit(line string) ([]string, error) {
	var out []string
	var cur strings.Builder
	in, started := false, false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		switch {
		case in && ch == '\'':
			in = false
		case in:
			cur.WriteByte(ch)
		case ch == '\'':
			in, started = true, true
		case ch == '\\' && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
			started = true
		case ch == ' ':
			if started {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			if strings.ContainsRune("\"$`|&;<>()*?[]#~!{}", rune(ch)) {
				return nil, fmt.Errorf("unquoted shell character %q", ch)
			}
			cur.WriteByte(ch)
			started = true
		}
	}
	if in {
		return nil, fmt.Errorf("unterminated quote")
	}
	if started {
		out = append(out, cur.String())
	}
	return out, nil
}

// rmParse parses one command line through the real CLI parser, as Main
// does: global options, the command, its options.
func rmParse(line string) error {
	argv, err := rmSplit(line)
	if err != nil {
		return err
	}
	if len(argv) < 2 || argv[0] != "gtrain" {
		return fmt.Errorf("does not run gtrain")
	}
	_, rest, err := globalSpec.parse(argv[1:], true)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return fmt.Errorf("no command")
	}
	cmd := Lookup(rest[0])
	if cmd == nil {
		return fmt.Errorf("no command %q", rest[0])
	}
	if reflect.ValueOf(cmd.Run).Pointer() == reflect.ValueOf(notImplemented).Pointer() {
		return fmt.Errorf("%s is a stub", cmd.Name)
	}
	spec := commandSpec(cmd)
	_, err = spec.Parse(rest[1:])
	return err
}

func TestEveryJudgeRemedyParses(t *testing.T) {
	seen, seenLine := map[string]bool{}, map[string]bool{}
	scenarios := rmScenarios()
	names := make([]string, 0, len(scenarios))
	for n := range scenarios {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		v := judge.Evaluate(scenarios[name])
		if v.Result == model.PASS {
			t.Errorf("%s: PASS, the scenario reaches no remedy", name)
		}
		for _, line := range rmCommands(t, v) {
			t.Logf("%s: %s", name, line)
			if err := rmParse(line); err != nil {
				t.Errorf("%s: %q does not parse: %v", name, line, err)
			}
			argv, _ := rmSplit(line)
			seen[argv[1]], seenLine[line] = true, true
		}
	}
	// The scenarios reach every command the judge names, in every form.
	for _, form := range []string{"gtrain board u9 --train 1", "gtrain board u9", "gtrain adopt u1 --base " + rmSealed + " --train 1"} {
		if !seenLine[form] {
			t.Errorf("no scenario reaches %q", form)
		}
	}
	var got []string
	for c := range seen {
		got = append(got, c)
	}
	sort.Strings(got)
	want := []string{"admit", "adopt", "board", "check", "ci", "coupling", "dispatch", "note", "policy", "pr", "rebase", "restack", "review", "status", "verdict"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("commands reached %v, want %v", got, want)
	}
}

// The parser refuses what a remedy must never print, so the test above
// would notice a wrong flag.
func TestRemedyParserRefusesBadCommands(t *testing.T) {
	for _, line := range []string{"gtrain ci --merge", "gtrain nosuch", "gtrain spawn", "gtrain verdict --gate nope", "train status"} {
		if rmParse(line) == nil {
			t.Errorf("%q parsed", line)
		}
	}
}
