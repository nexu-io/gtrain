// Package cli is the command surface: the argparse-compatible parser, the
// command registry, the per-invocation Ctx and the notes banner.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/adapter/forge"
	"github.com/nexu-io/gtrain/internal/adapter/plan"
	"github.com/nexu-io/gtrain/internal/adapter/runner"
	"github.com/nexu-io/gtrain/internal/adapter/sink"
	"github.com/nexu-io/gtrain/internal/adapter/upstream"
	"github.com/nexu-io/gtrain/internal/judge"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/proc"
)

// Description is the top-level help line.
const Description = "Speculative release-train CLI: worktree parallelism + per-unit L1 review + ordered integration."

// Options configure one in-process invocation. Zero values mean the real
// thing; tests inject fakes.
type Options struct {
	Prog    string // program name for usage and remedies; default basename(os.Args[0])
	Env     []string
	Dir     string // working directory; default os.Getwd()
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	Context context.Context
	Now     func() time.Time

	Judge  judge.Judge
	Forge  forge.Forge
	Runner runner.Runner
	Syncer upstream.Syncer
	Sink   sink.Sink
	Plan   func(dir string, files []string, level string) ([]plan.Step, error)
	// SlotDir holds the machine-wide slot locks of check steps; "" is the
	// account's own directory, shared by every gtrain on the machine.
	SlotDir string
}

var globalSpec = Spec{Flags: []Flag{
	{Name: "repo", Short: "C", Kind: Value, Metavar: "REPO", Help: "repository path, or a repository name under ~/code"},
	{Name: "train-name", Short: "T", Kind: Value, Metavar: "NAME", Help: "bind this invocation to a train (exported as TRAIN_NAME)"},
	{Name: "as", Kind: Value, Metavar: "LABEL", Help: "caller identity, e.g. agent:<tool>-<first 8 of your session id>"},
	{Name: "json", Kind: Bool, Help: "print JSON (field names as in the event log)"},
}}

// commandSpec adds --as and --json, accepted after the command too.
func commandSpec(c *Command) Spec {
	s := c.Spec
	s.Flags = append([]Flag(nil), c.Spec.Flags...)
	for _, g := range globalSpec.Flags {
		if g.Name != "as" && g.Name != "json" {
			continue
		}
		dup := false
		for _, f := range s.Flags {
			dup = dup || f.Name == g.Name
		}
		if !dup {
			g.Hidden = true
			s.Flags = append(s.Flags, g)
		}
	}
	return s
}

// Run executes one invocation in-process with the real adapters.
func Run(args []string, env []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return Main(Options{Env: env, Stdin: stdin, Stdout: stdout, Stderr: stderr}, args)
}

func (o *Options) defaults() {
	if o.Prog == "" {
		o.Prog = filepath.Base(os.Args[0])
	}
	if o.Env == nil {
		o.Env = os.Environ()
	}
	if o.Dir == "" {
		o.Dir, _ = os.Getwd()
	}
	if o.Stdin == nil {
		o.Stdin = strings.NewReader("")
	}
	if o.Stdout == nil {
		o.Stdout = io.Discard
	}
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	if o.Context == nil {
		o.Context = context.Background()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Judge == nil {
		o.Judge = judge.Default
	}
}

// Main parses args (without the program name) and runs the command.
func Main(o Options, args []string) int {
	o.defaults()
	prog := o.Prog
	top, rest, err := globalSpec.parse(args, true)
	if err == errHelp {
		fmt.Fprint(o.Stdout, topHelp(prog))
		return model.ExitOK
	}
	if err == nil && len(rest) == 0 {
		err = usagef("the following arguments are required: command")
	}
	if err != nil {
		fmt.Fprintf(o.Stderr, "%s\n%s: error: %s\n", topUsage(prog), prog, err)
		return model.ExitUsage
	}
	cmd := Lookup(rest[0])
	if cmd == nil {
		fmt.Fprintf(o.Stderr, "%s\n%s: error: argument command: invalid choice: '%s'\n", topUsage(prog), prog, rest[0])
		return model.ExitUsage
	}
	cprog := prog + " " + cmd.Name
	spec := commandSpec(cmd)
	sub, err := spec.Parse(rest[1:])
	if err == errHelp {
		fmt.Fprint(o.Stdout, spec.Help(cprog, cmd.Summary))
		return model.ExitOK
	}
	if err != nil {
		fmt.Fprintf(o.Stderr, "%s\n%s: error: %s\n", spec.Usage(cprog), cprog, err)
		return model.ExitUsage
	}

	env := append([]string(nil), o.Env...)
	home, _ := proc.Getenv(env, "HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	path, _ := proc.Getenv(env, "PATH")
	env = proc.Setenv(env, "PATH", proc.ToolPath(home, path))
	if top.Has("train-name") {
		env = proc.Setenv(env, "TRAIN_NAME", top.String("train-name"))
	}
	label := top.String("as")
	if sub.Has("as") {
		label = sub.String("as")
	}
	getenv := func(k string) string { v, _ := proc.Getenv(env, k); return v }
	id, err := model.ResolveIdentity(label, getenv)
	if err != nil {
		fmt.Fprintf(o.Stderr, "%s error: %s; %s\n", prog, err, model.IdentifyHint)
		return model.ExitUsage
	}
	if !id.Known() && dlvIsTerminal(o.Stdin) {
		if user := strings.TrimSpace(getenv("USER")); user != "" {
			if parsed, perr := model.ParseIdentity("human:" + user); perr == nil {
				parsed.Source = "tty"
				id = parsed
			}
		}
	}
	c := &Ctx{
		Prog: prog, Cmd: cmd, Args: sub, Env: env, Dir: o.Dir, Home: home,
		Stdin: o.Stdin, Stdout: o.Stdout, Stderr: o.Stderr, Context: o.Context, Now: o.Now,
		JSON: top.Bool("json") || sub.Bool("json"), Identity: id,
		Session: strings.TrimSpace(getenv("TRAIN_NAME")), Judge: o.Judge, opts: o,
	}
	err = c.openRepo(top.String("repo"))
	if err == nil {
		err = importHook(c)
	}
	if err == nil {
		if cmd.NoNotes == nil || !cmd.NoNotes(sub) {
			c.deliverNotes()
		}
		err = cmd.Run(c)
	}
	code, msg := exitCode(err)
	if msg != "" {
		if _, usage := err.(*UsageError); usage {
			fmt.Fprintf(o.Stderr, "%s\n%s: error: %s\n", spec.Usage(cprog), cprog, msg)
		} else {
			fmt.Fprintf(o.Stderr, "%s error: %s\n", prog, msg)
		}
	}
	return code
}

func topUsage(prog string) string {
	return "usage: " + prog + " [-h] [-C REPO] [-T NAME] [--as LABEL] [--json] <command> ..."
}

var groupOrder = []string{GroupTrain, GroupBase, GroupUnit, GroupCollab, GroupGate, GroupTrouble, GroupDelivery, GroupVerdict, GroupLedger, GroupCase, GroupPolicy}

func topHelp(prog string) string {
	var b strings.Builder
	b.WriteString(topUsage(prog) + "\n\n" + Description + "\n\ncommands:\n")
	for _, g := range groupOrder {
		for _, c := range Commands() {
			if c.Group != g {
				continue
			}
			name := c.Name
			if len(c.Aliases) > 0 {
				name += " (" + strings.Join(c.Aliases, ", ") + ")"
			}
			fmt.Fprintf(&b, "  %-16s %-16s %s\n", g, name, c.Summary)
		}
	}
	b.WriteString("\noptions:\n")
	fmt.Fprintf(&b, "  %-24s %s\n", "-h, --help", "show this help message and exit")
	for _, f := range globalSpec.Flags {
		fmt.Fprintf(&b, "  %-24s %s\n", f.spelling(), f.Help)
	}
	return b.String()
}
