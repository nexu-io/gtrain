package cli

import (
	"fmt"
	"strings"

	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/policy"
)

// `policy check`: validate the checkout's .train/policy strictly
// (unknown keys are errors) and print the check plan it builds.

func init() {
	register(Command{
		Name:     "policy",
		Group:    GroupPolicy,
		Summary:  "`policy check`: validate .train/policy and print the merged check plan",
		ReadOnly: true,
		Spec: Spec{
			Flags: []Flag{
				{Name: "quick", Kind: Bool, Help: "print the quick-level plan"},
				{Name: "train", Kind: Bool, Help: "print the train-level plan (default: the unit-level plan)"},
				{Name: "file", Kind: List, Metavar: "PATH", Help: "a changed file to plan for (repeatable)"},
				{Name: "diff", Kind: Value, Metavar: "REV", Help: "plan for the files changed in REV...HEAD"},
			},
			Positionals: []Positional{{Name: "action", Choices: []string{"check"}, Help: "check: validate the policy and print the plan"}},
			Exclusive:   [][]string{{"file", "diff"}, {"quick", "train"}},
		},
		Run: runPolicyCheck,
	})
}

type policyJSON struct {
	Source   string      `json:"source"`
	Warnings []string    `json:"warnings,omitempty"`
	Level    string      `json:"level"`
	Files    []string    `json:"files"`
	Steps    []plan.Step `json:"steps"`
}

func runPolicyCheck(c *Ctx) error {
	dir := c.Repo.Top
	pol, err := policy.Load(dir, c.Ledger.Dir, true)
	if err != nil {
		return Failf("invalid policy: %v", err)
	}
	level := model.LevelUnit
	if c.Args.Bool("quick") {
		level = plan.LevelQuick
	} else if c.Args.Bool("train") {
		level = model.LevelTrain
	}
	files, from, err := policyFiles(c)
	if err != nil {
		return err
	}
	steps, err := plan.Build(dir, files, level, pol)
	if err != nil {
		return err
	}
	if c.JSON {
		if files == nil {
			files = []string{}
		}
		if steps == nil {
			steps = []plan.Step{}
		}
		return c.PrintJSON(policyJSON{Source: pol.Source, Warnings: pol.Warnings, Level: level, Files: files, Steps: steps})
	}
	c.Printf("Policy: %s (valid)\n", pol.Source)
	for _, w := range pol.Warnings {
		c.Printf("  warning: %s\n", w)
	}
	c.Printf("%s-level plan for %d changed files (%s): %d steps\n", strings.ToUpper(level[:1])+level[1:], len(files), from, len(steps))
	for i, s := range steps {
		var tags []string
		if s.Lane != "" && !s.Exclusive {
			tags = append(tags, "lane "+s.Lane)
		} else {
			tags = append(tags, "alone")
		}
		tags = append(tags, "reuse "+s.Reuse, "timeout "+s.Timeout.String(), s.Origin)
		c.Printf("  %d. %s  [%s]\n     $ %s\n", i+1, s.Name, strings.Join(tags, ", "), s.Run)
	}
	return nil
}

// policyFiles returns the changed files to plan for and where they came
// from: --file, --diff REV...HEAD, or the unit whose worktree this is.
func policyFiles(c *Ctx) ([]string, string, error) {
	if files := c.Args.Strings("file"); len(files) > 0 {
		return files, "--file", nil
	}
	g := c.GitAt(c.Repo.Top)
	if rev := c.Args.String("diff"); rev != "" {
		files, err := g.DiffNames(rev, "HEAD", true)
		if err != nil {
			return nil, "", Failf("cannot diff %s...HEAD: %v", rev, err)
		}
		return files, rev + "...HEAD", nil
	}
	st, err := c.State()
	if err != nil {
		return nil, "", err
	}
	if u := c.UnitHere(st); u != nil {
		files, err := g.DiffNames(u.ForkPoint, "HEAD", true)
		if err != nil {
			return nil, "", err
		}
		return files, fmt.Sprintf("unit '%s' since its fork point", u.Name), nil
	}
	return nil, "none given; pass --file or --diff", nil
}
