package cli

import (
	"fmt"
	"sort"
)

// Command groups.
const (
	GroupTrain    = "train"
	GroupBase     = "base"
	GroupUnit     = "unit"
	GroupCollab   = "collaboration"
	GroupGate     = "gate"
	GroupTrouble  = "troubleshooting"
	GroupDelivery = "delivery"
	GroupVerdict  = "verdict"
	GroupLedger   = "ledger"
	GroupCase     = "case"
	GroupPolicy   = "policy"
)

// Command is one sub-command. Each lives in cmd_<name>.go, owned by one
// unit, which declares its Spec and Run there; Name, Aliases, Group and
// ReadOnly are part of the contract.
type Command struct {
	Name     string
	Aliases  []string
	Group    string
	Summary  string
	ReadOnly bool // takes no lock and writes nothing (notes are shown, not marked)
	Spec     Spec
	// NoNotes reports whether this invocation skips the notes banner
	// (`who`, and `review --at`). nil: the banner runs.
	NoNotes func(*Args) bool
	Run     func(*Ctx) error
}

var commands = map[string]*Command{}
var aliases = map[string]string{}

func register(c Command) {
	if c.Name == "" || c.Run == nil || c.Group == "" {
		panic(fmt.Sprintf("cli: malformed command %q", c.Name))
	}
	if _, dup := commands[c.Name]; dup {
		panic("cli: duplicate command " + c.Name)
	}
	if err := c.Spec.validate(c.Name); err != nil {
		panic("cli: " + err.Error())
	}
	cc := c
	commands[c.Name] = &cc
	for _, a := range c.Aliases {
		if _, dup := aliases[a]; dup {
			panic("cli: duplicate alias " + a)
		}
		aliases[a] = c.Name
	}
}

// Lookup finds a command by name or alias (no abbreviation, as argparse
// sub-parsers).
func Lookup(name string) *Command {
	if c, ok := commands[name]; ok {
		return c
	}
	if n, ok := aliases[name]; ok {
		return commands[n]
	}
	return nil
}

// Commands returns every command sorted by name.
func Commands() []*Command {
	out := make([]*Command, 0, len(commands))
	for _, c := range commands {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// notImplemented is the body of every command stub.
func notImplemented(c *Ctx) error {
	return fmt.Errorf("%s: %w", c.Cmd.Name, ErrNotImplemented)
}
