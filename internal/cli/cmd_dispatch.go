package cli

// `dispatch` : the dispatch gate from
// the judge (train check, coupling, open train PRs <= max_open_prs),
// push, create or update the train's single PR, record train.dispatched
// (which seals the train). Also the gate helpers `pr --merge` shares.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/checkrun"
	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/review"
	"github.com/nexu-io/gtrain/internal/state"
)

// Flags of the commands that pass a judge gate.
var dlvGateFlags = []Flag{
	{Name: "override", Kind: Bool, Help: "Go past a gate that is not PASS (needs --reason; recorded and listed in the PR body)"},
	{Name: "reason", Kind: Value, Metavar: "TEXT", Help: "Why the gate is overridden"},
	{Name: "force", Kind: Bool, Hidden: true},
}

func init() {
	flags := []Flag{
		{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "Target train branch"},
		{Name: "remote", Kind: Value, Metavar: "REMOTE", Help: "Git remote (default: policy forge.remote, origin)"},
		{Name: "title", Kind: Value, Metavar: "TITLE", Help: "PR title (English)"},
		{Name: "ready", Kind: Bool, Help: "Open the PR ready for review instead of as a draft"},
		{Name: "allow-extra-pr", Kind: Bool, Help: "Go past the open-PR limit (needs --reason; recorded as an override)"},
		{Name: "allow-stacked-pr", Kind: Bool, Help: "Dispatch a train stacked on an unlanded parent"},
		{Name: "allow-open-units", Kind: Bool, Hidden: true},
		{Name: "dry-run", Kind: Bool, Help: "Print the PR title and body without pushing"},
		{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "Timeout of each forge call (default: policy forge.timeout / forge.mutate_timeout)"},
	}
	register(Command{
		Name:    "dispatch",
		Group:   GroupDelivery,
		Summary: "publish a combined PR or record an ordered squash plan",
		Spec:    Spec{Flags: append(flags, dlvGateFlags...)},
		Run:     runDispatch,
	})
}

// dlvNoForce refuses the removed --force.
func dlvNoForce(c *Ctx) error {
	if c.Args.Bool("force") {
		return Refusef("--force is gone: pass --override --reason \"<why>\" (the override is recorded and listed in the PR body)")
	}
	return nil
}

// dlvBlocking lists the items that keep v from PASS.
func dlvBlocking(v judge.Verdict) []judge.Item {
	var out []judge.Item
	for _, it := range v.Items {
		if it.Result != model.PASS {
			out = append(out, it)
		}
	}
	return out
}

// dlvOnly reports whether every item keeping v from PASS is of kind (and
// there is at least one).
func dlvOnly(v judge.Verdict, kind string) bool {
	b := dlvBlocking(v)
	for _, it := range b {
		if it.Kind != kind {
			return false
		}
	}
	return len(b) > 0
}

// dlvOverride records an override of v with --reason; flag names what
// asked for it.
func dlvOverride(c *Ctx, v judge.Verdict, flag string) error {
	reason := strings.TrimSpace(c.Args.String("reason"))
	if reason == "" {
		return Usagef("%s needs --reason \"<why>\"", flag)
	}
	if !c.Identity.Known() {
		return Refusef("an override needs an identity: %s", model.IdentifyHint)
	}
	if _, err := c.RecordOverride(v, reason); err != nil {
		return err
	}
	fmt.Fprintf(c.Stderr, "  override: %s gate is %s on %s; going past it (recorded): %s\n", v.Gate, v.Result, v.Subject, reason)
	return nil
}

// dlvRefuse prints v and ends the command with its exit code.
func dlvRefuse(c *Ctx, v judge.Verdict, msg string) error {
	if c.JSON {
		if err := c.PrintJSON(v); err != nil {
			return err
		}
	} else {
		fmt.Fprint(c.Stderr, v.Text())
	}
	return &ExitError{Code: v.ExitCode(), Msg: msg}
}

// dlvBranchWorktree checks branch out in a throwaway worktree (Managed acts
// on the checkout); cleanup removes it.
func dlvBranchWorktree(c *Ctx, branch string) (string, func(), error) {
	base := c.WorktreeBase()
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", nil, err
	}
	g := c.Git()
	checkrun.SweepOrphans(g, base)
	dir := filepath.Join(base, fmt.Sprintf(".train-ops-%d-%d", os.Getpid(), c.Now().UnixMilli()))
	if err := g.WorktreeAdd(dir, branch, gitx.WorktreeAddOptions{LockReason: fmt.Sprintf("train pid %d", os.Getpid())}); err != nil {
		return "", nil, Failf("could not create a throwaway worktree for %s: %v", branch, err)
	}
	return dir, func() {
		_ = g.WorktreeRemove(dir, 2)
		_ = g.WorktreePrune()
	}, nil
}

// dlvBody renders the PR body of branch at tip from the current state.
func dlvBody(c *Ctx, branch, tip string) (string, error) {
	st, err := c.State()
	if err != nil {
		return "", err
	}
	pol, err := c.Policy()
	if err != nil {
		return "", err
	}
	t := st.Train(branch)
	tipTree, _ := c.Git().Tree(tip)
	return delivery.Body{
		Train: t, Tip: tip, Content: tipTree, Prog: c.Prog,
		Surface:   review.ComputeSurface(t, pol.Review.Chokepoints),
		Followups: delivery.Followups(st, t),
		Overrides: delivery.Overrides(st, t),
		L2:        delivery.L2At(st, t, tipTree, tip),
	}.Render(), nil
}

func runDispatch(c *Ctx) error {
	if err := dlvNoForce(c); err != nil {
		return err
	}
	if !c.Args.Bool("dry-run") {
		// A stacked train catches up with its parent before it is pushed
		// unless TRAIN_AUTO_RESTACK=0.
		if err := refreshStaleTrain(c, c.Args.String("train"), false); err != nil {
			return err
		}
	}
	st, err := c.State()
	if err != nil {
		return err
	}
	pol, err := c.Policy()
	if err != nil {
		return err
	}
	t, err := c.ResolveTrain(st, c.Args.String("train"))
	if err != nil {
		return err
	}
	branch, subj := t.Branch, model.TrainSubject(t.Branch)
	if err := c.RequireGo(subj, t.Owner); err != nil {
		return err
	}
	if p := t.PendingSync; p != nil {
		return Failf("an upstream sync is open on %s in %s; finish it with `%s` or leave it out with `%s`",
			branch, p.Worktree, c.Remedy("sync", "--continue"), c.Remedy("sync", "--abort"))
	}
	if !t.Reviewable() {
		return Failf("%s has no boarded units to dispatch", branch)
	}
	if t.ParentTrain != "" {
		if parent := st.Train(t.ParentTrain); parent != nil && parent.Status != state.TrainLanded && !c.Args.Bool("allow-stacked-pr") {
			return Failf("%s is stacked on unlanded %s. Wait for %s to land and run `%s`, or pass --allow-stacked-pr.",
				branch, t.ParentTrain, t.ParentTrain, c.Remedy("restack"))
		}
	}
	tip, err := c.Git().RevParse(branch)
	if err != nil {
		return Failf("cannot resolve %s: %v", branch, err)
	}
	var waiting []string
	for _, name := range st.UnitNames() {
		if u := st.Units[name]; u.Status == state.UnitOpen && u.TargetTrain == branch {
			waiting = append(waiting, name)
		}
	}
	if len(waiting) > 0 {
		fmt.Fprintf(c.Stderr, "Not aboard %s: %s. They stay as units and board the next train.\n", branch, strings.Join(waiting, ", "))
	}

	if pol.Forge.PerPRSquash || t.Squash != nil {
		return dispatchSquash(c, t, tip)
	}
	baseBranch := strings.TrimPrefix(t.Base, "origin/")
	title := c.Args.String("title")
	if title == "" {
		title = delivery.Title(t, &pol.Scopes)
	}
	if delivery.HasCJK(title) {
		return Failf("PR title must be in English")
	}
	if c.Args.Bool("dry-run") {
		body, err := dlvBody(c, branch, tip)
		if err != nil {
			return err
		}
		if c.JSON {
			return c.PrintJSON(map[string]any{"train": branch, "base": baseBranch, "head": tip, "title": title, "body": body})
		}
		c.Printf("=== DRY RUN DISPATCH: %s -> %s ===\n", branch, baseBranch)
		c.Printf("Title: %s\n\n%s\n", title, body)
		return nil
	}

	timeout, err := dlvTimeout(c)
	if err != nil {
		return err
	}
	remote := c.Args.String("remote")
	f, err := dlvForge(c, remote, timeout)
	if err != nil {
		return err
	}
	repo := f.Repo()
	if remote == "" {
		remote = repo.Remote
	}
	if repo.Kind == forge.Unknown || repo.Kind == "" {
		return Failf("remote %s (%s) is no known forge, so no PR can be opened; set forge.kind (forgejo, github or managed) in .train/policy", remote, repo.URL)
	}
	out := dlvOut(c)

	// The PR may exist unrecorded: an earlier dispatch created it and
	// stopped before writing its event. Re-entry updates that PR.
	existing := t.PR
	if existing.Number == 0 {
		prs, err := f.ListOpen(c.Context)
		if err != nil { // creating now could open a second PR
			return Failf("cannot look for an existing PR of %s: %v", branch, err)
		}
		for _, p := range prs {
			if p.Head == branch {
				existing = model.PR{Host: string(repo.Kind), Number: p.Number, URL: p.URL, Draft: p.Draft}
				fmt.Fprintf(c.Stderr, "  note: PR #%d for %s already exists; updating it\n", p.Number, branch)
				break
			}
		}
	}

	v, err := c.Verdict(judge.GateDispatch, subj)
	if err != nil {
		return err
	}
	if v.Result != model.PASS {
		for _, item := range v.Items {
			if item.Kind == judge.ItemPRs && item.Result == model.UNKNOWN {
				return dlvRefuse(c, v, "cannot verify open train PRs")
			}
		}
		onlyPRs := dlvOnly(v, judge.ItemPRs)
		switch {
		case onlyPRs && existing.Number != 0:
			// Updating the train's own PR adds no PR.
		case c.Args.Bool("override"):
			if err := dlvOverride(c, v, "--override"); err != nil {
				return err
			}
		case onlyPRs && c.Args.Bool("allow-extra-pr"):
			if err := dlvOverride(c, v, "--allow-extra-pr"); err != nil {
				return err
			}
		default:
			return dlvRefuse(c, v, fmt.Sprintf("dispatch gate is %s on %s @ %s; fix what it lists or pass --override --reason \"<why>\"",
				v.Result, branch, delivery.Short(tip)))
		}
	}

	body, err := dlvBody(c, branch, tip)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.Ledger.LogsDir(), 0o755); err != nil {
		return err
	}
	bodyFile := filepath.Join(c.Ledger.LogsDir(), "pr-body-"+strings.ReplaceAll(t.Short(), "/", "-")+".md")
	if err := os.WriteFile(bodyFile, []byte(body), 0o644); err != nil {
		return err
	}

	dir, cleanup := c.Repo.Main, func() {}
	if repo.Kind == forge.Managed {
		if dir, cleanup, err = dlvBranchWorktree(c, branch); err != nil {
			return err
		}
	}
	defer cleanup()
	if err := f.Push(c.Context, forge.PushRequest{Branch: branch, Number: existing.Number, Dir: dir}); err != nil {
		return Failf("%v", err)
	}

	pr, created := existing, false
	if pr.Number == 0 {
		got, err := f.Create(c.Context, forge.CreateRequest{Head: branch, Base: baseBranch, Title: title, BodyFile: bodyFile, Draft: !c.Args.Bool("ready"), Dir: dir})
		if err != nil {
			return Failf("%v", err)
		}
		pr, created = model.PR{Number: got.Number, URL: got.URL, Draft: got.Draft || !c.Args.Bool("ready")}, true
		fmt.Fprintln(out, pr.URL)
	} else {
		if err := f.UpdateBody(c.Context, pr.Number, bodyFile); err != nil {
			return Failf("%v", err)
		}
		if c.Args.Bool("ready") && pr.Draft {
			fmt.Fprintf(c.Stderr, "  note: PR #%d is still a draft; mark it ready with `%s`\n", pr.Number, c.Remedy("pr", "--ready"))
		}
	}
	pr.Host = string(repo.Kind)

	content, _ := c.Git().Tree(tip)
	wasSealed := t.Sealed()
	ev := model.MustNew(subj, model.TrainDispatched{PR: pr, Head: tip, Remote: remote, Title: title, BodyFile: bodyFile, Created: created})
	ev.Content = content
	if _, err := c.Commit(ev); err != nil {
		return err
	}
	fmt.Fprintf(out, "Dispatched %s (%d units) -> %s\n", branch, len(t.Units), dlvOr(pr.URL, baseBranch))
	if !wasSealed {
		fmt.Fprintf(out, "%s is now sealed: it only takes fixes (`%s board <unit> --fix`) and drops. Collect what comes next with `%s start <name> --stack %s`.\n",
			branch, c.Prog, c.Prog, t.Short())
	}
	if c.JSON {
		return c.PrintJSON(map[string]any{"train": branch, "head": tip, "title": title, "body_file": bodyFile, "pr": pr, "created": created, "sealed": !wasSealed})
	}
	return nil
}
