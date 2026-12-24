package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/admission"
	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

type squashForge interface {
	forge.Forge
	Squash(ctx context.Context, number int, head, base, parent string, waiting bool) (queued bool, err error)
}

func squashRemote(c *Ctx, t *state.Train) (squashForge, error) {
	pol, err := c.Policy()
	if err != nil {
		return nil, err
	}
	if !pol.Forge.PerPRSquash || t.PR.Number != 0 || t.Sync != nil || t.ParentTrain != "" || len(t.Units) == 0 || t.Status == state.TrainLanded {
		return nil, Failf("per_pr_squash requires a live, unstacked unit train without sync or a train PR")
	}
	if c.Args.String("remote") != "" || c.Args.Bool("merge-commit") || c.Args.Bool("override") || c.Args.String("pr") != "" || c.Args.Bool("ready") {
		return nil, Failf("per_pr_squash requires ready PRs and the policy remote, without overrides")
	}
	timeout, err := dlvTimeout(c)
	if err != nil {
		return nil, err
	}
	f, err := dlvForge(c, "", timeout)
	if err != nil {
		return nil, err
	}
	sf, ok := f.(squashForge)
	if !ok || f.Repo().Kind != forge.GitHub {
		return nil, Failf("per_pr_squash requires GitHub, got %s", f.Repo().Kind)
	}
	if !strings.HasPrefix(t.Base, f.Repo().Remote+"/") {
		return nil, Failf("expected a remote-tracking base on %s", f.Repo().Remote)
	}
	return sf, nil
}

func squashBase(c *Ctx, f squashForge, base string) (string, error) {
	ref := "refs/heads/" + base
	dest := "refs/remotes/" + f.Repo().Remote + "/" + base
	if _, err := c.Git().WithTimeout(dlvFetchTimeout).Run("fetch", "--no-tags", f.Repo().Remote, "+"+ref+":"+dest); err != nil {
		return "", Failf("fetch %s: %v", base, err)
	}
	return c.Git().RevParse(dest)
}

func squashGate(c *Ctx, t *state.Train, tip string) error {
	pol, err := admission.PolicyAt(c.Git(), t.BaseSHA)
	if err != nil {
		return err
	}
	if !pol.Forge.PerPRSquash || tip == "" || t.CheckedSHA != tip {
		return Failf("enable per_pr_squash on the base and retest the exact train tip")
	}
	v, err := c.Verdict(judge.GateDispatch, model.TrainSubject(t.Branch))
	if err != nil {
		return err
	}
	if v.Result != model.PASS {
		return dlvRefuse(c, v, "squash dispatch gate blocked")
	}
	return nil
}

func recordPlan(c *Ctx, t *state.Train, p *model.SquashPlan) error {
	ev := model.MustNew(model.TrainSubject(t.Branch), model.TrainDispatched{Head: p.Tip, Remote: strings.TrimSuffix(t.Base, "/"+p.Base), Squash: p})
	ev.Content = p.Steps[len(p.Steps)-1].Tree
	_, err := c.Commit(ev)
	return err
}

func dispatchSquash(c *Ctx, t *state.Train, tip string) error {
	f, err := squashRemote(c, t)
	if err != nil {
		return err
	}
	if t.Squash != nil {
		return Failf("batch already dispatched; resume with pr --merge or rebuild and retest remaining PRs on a new train")
	}
	if err := squashGate(c, t, tip); err != nil {
		return err
	}
	p := &model.SquashPlan{Repo: f.Repo().Slug, Base: strings.TrimPrefix(t.Base, f.Repo().Remote+"/"), Parent: t.BaseSHA, Tip: tip}
	base, err := squashBase(c, f, p.Base)
	if err != nil {
		return err
	}
	if base != p.Parent {
		return Failf("target moved; restack and retest")
	}
	prs, err := f.ListOpen(c.Context)
	if err != nil {
		return err
	}
	seen := map[int]bool{}
	prev := base
	for _, u := range t.Units {
		n := 0
		for _, pr := range prs {
			if pr.Head == u.SourceBranch && pr.Base == p.Base {
				if n != 0 {
					return Failf("ambiguous PR for %s", u.Name)
				}
				n = pr.Number
			}
		}
		if n == 0 || seen[n] || u.SourceHead == "" || len(u.TrainSHAs) == 0 {
			return Failf("need one distinct open PR and boarded commits for %s", u.Name)
		}
		seen[n] = true
		s, err := f.Snapshot(c.Context, n)
		if err != nil {
			return err
		}
		if s.State != "OPEN" || s.HeadSHA != u.SourceHead || s.BaseRef != p.Base || s.HeadRef != u.SourceBranch {
			return Failf("PR #%d changed; rebuild and retest", n)
		}
		last := u.TrainSHAs[len(u.TrainSHAs)-1]
		tree, err := c.Git().Tree(last)
		if err != nil {
			return err
		}
		if err := checkSquashTree(c, prev, u.SourceHead, tree); err != nil {
			return err
		}
		prev = last
		p.Steps = append(p.Steps, model.SquashStep{Number: n, Head: u.SourceHead, Tree: tree})
	}
	if prev != tip {
		return Failf("unmapped train commits; rebuild and retest")
	}
	if !c.Args.Bool("dry-run") {
		if err := recordPlan(c, t, p); err != nil {
			return err
		}
	}
	if c.JSON {
		return c.PrintJSON(p)
	}
	c.Printf("Squash order for %s:", t.Branch)
	for _, s := range p.Steps {
		c.Printf(" #%d", s.Number)
	}
	c.Printf("\n")
	return nil
}

func checkSquashTree(c *Ctx, parent, head, tree string) error {
	got, err := c.Git().Out("merge-tree", "--write-tree", parent, head)
	if err != nil || got != tree {
		return Failf("merge preview differs from tested tree %s; rebuild and retest (%v)", tree, err)
	}
	return nil
}

// Apply the existing merge judge to the source PR and its CI receipt. Only
// the transient projection has a PR; a batch never acquires a train PR.
func sourceGate(c *Ctx, t *state.Train, s forge.Snapshot) error {
	if s.Draft || s.ReviewDecision == "REVIEW_REQUIRED" {
		return Failf("PR #%d needs review or is draft", s.Number)
	}
	if err := dlvObserve(c, &dlvCI{train: t, snap: s}); err != nil {
		return err
	}
	st, err := c.State()
	if err != nil {
		return err
	}
	pol, err := admission.PolicyAt(c.Git(), t.BaseSHA)
	if err != nil {
		return err
	}
	tr := st.Train(t.Branch)
	tr.PR = model.PR{Number: s.Number}
	tree, err := c.Git().Tree(s.HeadSHA)
	if err != nil {
		return err
	}
	files, err := c.Git().DiffNames(t.BaseSHA, s.HeadSHA, true)
	if err != nil {
		return err
	}
	if pol.Sensitive.RequireHuman && len(pol.Sensitive.Touched(files)) > 0 && len(delivery.Approvals(s, s.HeadSHA)) == 0 {
		return Failf("PR #%d needs a current human approval", s.Number)
	}
	v := c.Judge.Evaluate(judge.Input{Gate: judge.GateMerge, Subject: model.TrainSubject(t.Branch), Policy: pol, State: st, Receipts: c.Ledger.Receipts(), Content: tree, Prog: c.Prog, Facts: judge.Facts{Head: s.HeadSHA, PRHead: s.HeadSHA, Files: files}})
	if v.Result != model.PASS {
		return dlvRefuse(c, v, fmt.Sprintf("merge gate blocked PR #%d", s.Number))
	}
	return nil
}

func mergeSquash(c *Ctx, t *state.Train) error {
	if err := c.RequireGo(model.TrainSubject(t.Branch), t.Owner); err != nil {
		return err
	}
	f, err := squashRemote(c, t)
	if err != nil {
		return err
	}
	p := t.Squash
	if p == nil || p.Repo != f.Repo().Slug || t.Base != f.Repo().Remote+"/"+p.Base || p.Parent != t.BaseSHA || len(p.Steps) != len(t.Units) {
		return Failf("no matching tested squash batch; dispatch first")
	}
	parent := p.Parent
	for i := range p.Steps {
		st, err := c.State()
		if err != nil {
			return err
		}
		t = st.Train(t.Branch)
		if t == nil || t.Squash == nil || t.Status != state.TrainDispatched || t.BaseSHA != p.Parent || t.Base != f.Repo().Remote+"/"+p.Base || len(t.Units) != len(p.Steps) ||
			t.Squash.Tip != p.Tip || t.Squash.Repo != p.Repo || t.Squash.Base != p.Base || t.Squash.Parent != p.Parent || !slices.Equal(t.Squash.Steps, p.Steps) {
			return Failf("squash plan changed; inspect and retest")
		}
		p = t.Squash
		step := p.Steps[i]
		if step.Merged != "" {
			parent = step.Merged
			continue
		}
		tip, err := c.Git().RevParse(t.Branch)
		if err != nil || tip != p.Tip {
			return Failf("train changed; rebuild and retest")
		}
		if err := squashGate(c, t, tip); err != nil {
			return err
		}
		s, err := f.Snapshot(c.Context, step.Number)
		if err != nil {
			return err
		}
		if s.Number != step.Number || s.HeadSHA != step.Head || s.BaseRef != p.Base {
			return Failf("PR #%d head or target changed; rebuild and retest", step.Number)
		}
		// A queued PR can still land while a local gate is failing. Inspect
		// its live position and base before returning a local refusal.
		if step.Queued && s.State == "OPEN" {
			queued, err := f.Squash(c.Context, step.Number, step.Head, p.Base, parent, true)
			if err != nil {
				return Failf("stopped at PR #%d: %v", step.Number, err)
			}
			if !queued {
				return Failf("PR #%d queue state unknown; inspect before retrying", step.Number)
			}
		}
		if s.State == "OPEN" {
			if err := sourceGate(c, t, s); err != nil {
				return err
			}
			base, err := squashBase(c, f, p.Base)
			if err != nil {
				return err
			}
			if base != parent {
				return Failf("target advanced outside batch before PR #%d; rebuild and retest", step.Number)
			}
			if err := checkSquashTree(c, parent, step.Head, step.Tree); err != nil {
				return err
			}
			queued := step.Queued
			if !queued {
				queued, err = f.Squash(c.Context, step.Number, step.Head, p.Base, parent, false)
				if err != nil {
					return Failf("stopped at PR #%d: %v", step.Number, err)
				}
				if queued {
					p.Steps[i].Queued = true
					if err := recordPlan(c, t, p); err != nil {
						return err
					}
				}
			}
			if queued {
				return Failf("PR #%d queued, not merged; rerun pr --merge after queue processing", step.Number)
			}
			s, err = f.Snapshot(c.Context, step.Number)
			if err != nil {
				return err
			}
		}
		base, err := squashBase(c, f, p.Base)
		if err != nil {
			return err
		}
		if err := verifyStep(c, s, step, parent, p.Base, base); err != nil {
			return err
		}
		parent = s.MergeCommit
		p.Steps[i].Merged = parent
		p.Steps[i].Queued = false
		ev := model.MustNew(model.TrainSubject(t.Branch), model.PRMerged{Number: step.Number, Style: "squash", Head: step.Head, Commit: parent})
		ev.Content = step.Tree
		if _, err := c.Commit(ev); err != nil {
			return err
		}
		fmt.Fprintf(dlvOut(c), "Verified #%d (%d/%d) at %s\n", step.Number, i+1, len(p.Steps), parent)
	}
	return dlvLand(c, t.Branch, true, false, p.Tip, parent)
}

func verifyStep(c *Ctx, s forge.Snapshot, step model.SquashStep, parent, base, tip string) error {
	if s.State != "MERGED" || s.MergeCommit == "" || s.HeadSHA != step.Head || s.BaseRef != base || s.Number != step.Number || step.Merged != "" && s.MergeCommit != step.Merged {
		return Failf("PR #%d has no matching merge; inspect and retest", step.Number)
	}
	line, err := c.Git().Out("show", "-s", "--format=%P %T", s.MergeCommit)
	onBase, ancErr := c.Git().IsAncestor(s.MergeCommit, tip)
	if err != nil || ancErr != nil || !onBase || line != parent+" "+step.Tree {
		return Failf("PR #%d parent, tree or target ancestry mismatch; stop and retest", step.Number)
	}
	return nil
}

func verifySquashLand(c *Ctx, t *state.Train) (string, error) {
	f, err := squashRemote(c, t)
	if err != nil {
		return "", err
	}
	p := t.Squash
	tip, err := c.Git().RevParse(t.Branch)
	if err != nil || tip != p.Tip || t.Base != f.Repo().Remote+"/"+p.Base || p.Repo != f.Repo().Slug || t.BaseSHA != p.Parent || len(p.Steps) != len(t.Units) {
		return "", Failf("squash batch changed; retest")
	}
	base, err := squashBase(c, f, p.Base)
	if err != nil {
		return "", err
	}
	parent := p.Parent
	for _, step := range p.Steps {
		s, err := f.Snapshot(c.Context, step.Number)
		if err != nil {
			return "", err
		}
		if err := verifyStep(c, s, step, parent, p.Base, base); err != nil {
			return "", err
		}
		parent = s.MergeCommit
	}
	return parent, nil
}
