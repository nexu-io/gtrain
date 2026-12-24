// Package admission gathers the facts a gate verdict needs (git, forge,
// check plan) into a judge.Input, and admits acceptance cases.
//
// Input's signature is part of the contract: board, dispatch and pr
// and verdict call it through cli.Ctx.Verdict.
package admission

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/state"
)

// Deps are what gathering may use.
type Deps struct {
	State    *state.State
	Receipts judge.Receipts
	Policy   *policy.Policy
	Git      *gitx.Git   // main checkout
	Forge    forge.Forge // nil when unavailable; forge facts are then unknown
	// Plan returns the merged check plan for a checkout and level.
	Plan func(dir string, files []string, level string) ([]plan.Step, error)
	Prog string

	// Train is the train a unit gate is about (board --train). Empty: the
	// train the unit is boarded on, else its target train, else the active
	// train.
	Train string
}

// Input gathers the judge input for gate on subj: the content (tree of the
// unit head or the train tip), the changed files, the required checks of
// the merged plan for that content, and the gate's outside facts. It reads
// git objects and the forge; it never writes the ledger, the repository's
// index, refs or worktree list. The gate policy and judge_ref come from the
// policy committed at the merge base of the subject with its trunk.
func Input(ctx context.Context, d Deps, gate judge.Gate, subj model.Subject) (judge.Input, error) {
	in := judge.Input{
		Gate: gate, Subject: subj, State: d.State, Receipts: d.Receipts, Policy: d.Policy,
		Facts: judge.Facts{OpenPRs: -1}, Prog: d.Prog,
	}
	if d.State == nil || d.Policy == nil || d.Git == nil || d.Plan == nil {
		return in, errors.New("admission: state, policy, git and plan are required")
	}
	g := *d.Git
	if g.Ctx == nil {
		g.Ctx = ctx
	}
	ga := &gatherer{ctx: ctx, d: d, g: &g, in: &in}
	var err error
	switch gate {
	case judge.GateUnit, judge.GateBoard:
		if subj.Kind != model.KindUnit {
			return in, fmt.Errorf("the %s gate judges a unit, not %s", gate, subj)
		}
		err = ga.unit()
	case judge.GateTrain, judge.GateDispatch, judge.GateMerge:
		if subj.Kind != model.KindTrain {
			return in, fmt.Errorf("the %s gate judges a train, not %s", gate, subj)
		}
		err = ga.train()
	default:
		err = fmt.Errorf("unknown gate %q", gate)
	}
	return in, err
}

type gatherer struct {
	ctx context.Context
	d   Deps
	g   *gitx.Git
	in  *judge.Input
}

func (ga *gatherer) unit() error {
	st, name := ga.d.State, ga.in.Subject.Name
	u := st.Units[name]
	if u == nil {
		return fmt.Errorf("unit '%s' is not registered (use `%s spawn` or `%s adopt`)", name, ga.d.Prog, ga.d.Prog)
	}
	t, err := unitTrain(st, u, ga.d.Train)
	if err != nil {
		return err
	}
	if t != nil {
		ga.in.Train = t.Branch
	} else if ga.in.Gate == judge.GateBoard && (ga.d.Policy == nil || !ga.d.Policy.Schedule.AutoRolloverEnabled()) {
		return fmt.Errorf("no active train. Start one with: %s start <name> [--base origin/main]", ga.d.Prog)
	}
	head, wt, err := UnitHead(ga.g, st, u)
	if err != nil {
		return err
	}
	if u.ForkPoint == "" {
		return fmt.Errorf("unit '%s' has no fork point", name)
	}
	if err := ga.content(head); err != nil {
		return err
	}
	if err := ga.judgeRef(head, t, u.ForkPoint); err != nil {
		return err
	}
	files, err := ga.g.DiffNames(u.ForkPoint, head, true)
	if err != nil {
		return err
	}
	ga.in.Facts.Files, ga.in.Facts.Worktree = files, wt
	dir, done, err := planDir(ga.g, wt, head)
	if err != nil {
		return err
	}
	defer done()
	if err := ga.required(dir, plan.LevelUnit); err != nil {
		return err
	}
	// `check` runs the repro of every blocker fixed with one; the gate
	// requires their receipts too, so a recurrence cannot pass unseen.
	ga.in.Required = append(ga.in.Required, Required(review.RegressionSteps(st, name), nil)...)
	if t != nil {
		ga.in.Facts.ContractInFork = contractInFork(ga.g, st, t, u.ForkPoint)
	}
	return ga.cases(head)
}

// unitTrain resolves the train a unit gate is about.
func unitTrain(st *state.State, u *state.Unit, explicit string) (*state.Train, error) {
	if explicit != "" {
		t := st.Train(explicit)
		if t == nil {
			return nil, fmt.Errorf("train '%s' not found in state", explicit)
		}
		return t, nil
	}
	for _, name := range []string{u.BoardedTrain, u.TargetTrain} {
		if t := st.Train(name); name != "" && t != nil && (t.Status != state.TrainLanded || name == u.BoardedTrain) {
			return t, nil
		}
	}
	if st.ActiveTrain != "" {
		return st.Train(st.ActiveTrain), nil
	}
	return nil, nil
}

func (ga *gatherer) train() error {
	st := ga.d.State
	t := st.Train(ga.in.Subject.Name)
	if t == nil {
		return fmt.Errorf("train '%s' not found in state", ga.in.Subject.Name)
	}
	ga.in.Subject = model.TrainSubject(t.Branch)
	head, err := ga.g.RevParse(t.Branch)
	if err != nil {
		return fmt.Errorf("train branch %s does not resolve: %w", t.Branch, err)
	}
	if err := ga.content(head); err != nil {
		return err
	}
	if err := ga.judgeRef(head, t, t.BaseSHA); err != nil {
		return err
	}
	if t.BaseSHA != "" {
		files, err := ga.g.DiffNames(t.BaseSHA, head, true)
		if err != nil {
			return err
		}
		ga.in.Facts.Files = files
	}
	switch ga.in.Gate {
	case judge.GateMerge:
		ga.prHead(t)
	default:
		sn, err := export(ga.g, head)
		if err != nil {
			return err
		}
		defer sn.remove()
		if err := ga.required(sn.dir, plan.LevelTrain); err != nil {
			return err
		}
		if ga.in.Gate == judge.GateDispatch {
			if ga.in.Policy.Forge.PerPRSquash != ga.d.Policy.Forge.PerPRSquash {
				ga.in.Facts.ForgeError = "per_pr_squash differs from the base policy"
			} else {
				ga.openPRs(t)
			}
		}
	}
	return nil
}

func (ga *gatherer) content(head string) error {
	tree, err := ga.g.Tree(head)
	if err != nil {
		return fmt.Errorf("no tree for %s: %w", head, err)
	}
	ga.in.Content, ga.in.Facts.Head = tree, head
	return nil
}

// required asks the merged plan of the checkout at dir for the steps the
// changed files call for (a step with paths runs only when one matches).
func (ga *gatherer) required(dir, level string) error {
	steps, err := ga.d.Plan(dir, ga.in.Facts.Files, level)
	if err != nil {
		return fmt.Errorf("check plan: %w", err)
	}
	ga.in.Required = Required(steps, ga.in.Facts.Files)
	return nil
}

// Required lists the steps of a plan the changed files call for, with
// their definition hashes.
func Required(steps []plan.Step, files []string) []judge.Required {
	out := []judge.Required{}
	for _, s := range steps {
		if len(s.Paths) > 0 && !policy.AnyFileMatches(s.Paths, files) {
			continue
		}
		h := s.DefHash
		if h == "" {
			h = s.Hash()
		}
		out = append(out, judge.Required{Name: s.Name, DefHash: h, Advisory: s.Advisory})
	}
	return out
}

// contractInFork reports whether the unit forked above the train's sealed
// contract: the sealed commit, or the train's current floor after a
// restack rewrote it, is an ancestor of the fork point. nil: no contract.
func contractInFork(g *gitx.Git, st *state.State, t *state.Train, fork string) *bool {
	c := st.Contracts[t.Branch]
	if c == nil || c.SHA == "" {
		return nil
	}
	in := false
	for _, sha := range []string{c.SHA, t.ContractSHA} {
		if sha == "" {
			continue
		}
		if ok, err := g.IsAncestor(sha, fork); err == nil && ok {
			in = true
			break
		}
	}
	return &in
}

// cases finds the acceptance cases the policy requires for the changed
// files. Which files need one comes from the gate policy (at the merge
// base); the cases themselves are declared in the policy at the unit head,
// since a unit may bring its own case.
func (ga *gatherer) cases(head string) error {
	need := ga.in.Policy.Acceptance.Required(ga.in.Facts.Files)
	if len(need) == 0 {
		return nil
	}
	hp, err := PolicyAt(ga.g, head)
	if err != nil {
		return err
	}
	cases, uncovered := hp.Acceptance.Covering(need)
	ga.in.Facts.Uncovered = uncovered
	for _, c := range cases {
		harness, _, err := HarnessHash(ga.g, head, c.Harness)
		if err != nil {
			return err
		}
		ga.in.Facts.Cases = append(ga.in.Facts.Cases, judge.CaseFact{ID: c.ID, CaseHash: c.Hash(), HarnessHash: harness, Faults: c.FaultIDs()})
	}
	return nil
}

// judgeRef reads the gate policy and its judge_ref from the policy at the
// merge base of head with the trunk the train targets (fallback: the given
// base commit), never from a working tree: a checkout's edits cannot weaken
// a gate. Without a base the caller's policy stays.
func (ga *gatherer) judgeRef(head string, t *state.Train, fallback string) error {
	base := fallback
	if t != nil {
		if t.Base != "" && ga.g.Verify(t.Base) {
			if mb, err := ga.g.MergeBase(head, t.Base); err == nil && mb != "" {
				base = mb
			}
		} else if t.BaseSHA != "" {
			base = t.BaseSHA
		}
	}
	if base == "" {
		return nil
	}
	p, err := PolicyAt(ga.g, base)
	if err != nil {
		return fmt.Errorf("judge_ref: %w", err)
	}
	ga.in.Policy, ga.in.JudgeRef, ga.in.JudgeRefAt = p, p.JudgeRef, base
	return nil
}

// Count only trains registered in this clone, excluding the current train.
func (ga *gatherer) openPRs(t *state.Train) {
	f := ga.d.Forge
	if f == nil {
		ga.in.Facts.ForgeError = "no forge for this repository's remote"
		return
	}
	if f.Repo().Kind == forge.Unknown {
		ga.in.Facts.ForgeError = "the forge kind of this repository's remote is unknown (set forge.kind in " + policy.Path + ")"
		return
	}
	prs, err := f.ListOpen(ga.ctx)
	if err != nil {
		ga.in.Facts.ForgeError = err.Error()
		return
	}
	byNumber := map[int]*state.Train{}
	for _, other := range ga.d.State.Trains {
		if other.PR.Number > 0 {
			byNumber[other.PR.Number] = other
		}
	}
	var names []string
	for _, pr := range prs {
		owner := ga.d.State.Trains[pr.Head]
		known := byNumber[pr.Number]
		if pr.Number <= 0 || strings.TrimSpace(pr.Head) == "" || (known != nil && known != owner) || (owner != nil && owner.PR.Number != 0 && owner.PR.Number != pr.Number) {
			ga.in.Facts.ForgeError = fmt.Sprintf("cannot establish ownership of PR #%d (%s)", pr.Number, pr.Head)
			return
		}
		if owner != nil && owner != t {
			names = append(names, fmt.Sprintf("#%d (%s)", pr.Number, pr.Head))
		}
	}
	ga.in.Facts.OpenPRs, ga.in.Facts.OpenPRList = len(names), names
}

// prHead observes the PR head on the forge; without one the judge falls
// back on the last ci.observed.
func (ga *gatherer) prHead(t *state.Train) {
	if t.PR.Number == 0 {
		return
	}
	if ga.d.Forge == nil {
		ga.in.Facts.ForgeError = "no forge for this repository's remote"
		return
	}
	snap, err := ga.d.Forge.Snapshot(ga.ctx, t.PR.Number)
	if err != nil {
		ga.in.Facts.ForgeError = err.Error()
		return
	}
	ga.in.Facts.PRHead = snap.HeadSHA
}
