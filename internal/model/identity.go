package model

import (
	"fmt"
	"regexp"
	"strings"
)

// IdentityKind classifies a caller.
type IdentityKind int

const (
	// Unidentified: no --as, TRAIN_AS or GTRAIN_NOTIFY_AS. Events record
	// ActorUnidentified, as the legacy writer records "unidentified".
	Unidentified IdentityKind = iota
	// Agent: "agent:<tool>-<first 8 chars of the session id>".
	Agent
	// Human: any other label. Legacy state accepts free text, so a
	// person may keep calling themselves "tester" or "human:tester".
	Human
)

// Identity is who runs a command. Label is exactly what the caller said.
type Identity struct {
	Label  string
	Kind   IdentityKind
	Source string // "--as", "TRAIN_AS", "GTRAIN_NOTIFY_AS", or "" when unidentified
}

var agentLabel = regexp.MustCompile(`^agent:([A-Za-z0-9._-]+)-([A-Za-z0-9]{8})$`)

// IdentifyHint is printed wherever an identity is missing or malformed.
// The program name is filled in by the caller.
const IdentifyHint = "say who you are with `--as agent:<tool>-<first 8 of your session id>` (or export TRAIN_AS)"

// ParseIdentity validates a label. Agent labels must match the agent form;
// any other non-reserved label is a human.
func ParseIdentity(label string) (Identity, error) {
	label = strings.TrimSpace(label)
	switch {
	case label == "":
		return Identity{Kind: Unidentified}, nil
	case strings.HasPrefix(label, "agent:"):
		if !agentLabel.MatchString(label) {
			return Identity{}, fmt.Errorf("identity %q is not agent:<tool>-<first 8 of your session id>", label)
		}
		return Identity{Label: label, Kind: Agent}, nil
	case label == ActorSystem, label == ActorUnidentified, strings.HasPrefix(label, "import:"), strings.HasPrefix(label, "review:"):
		return Identity{}, fmt.Errorf("identity %q is reserved", label)
	case strings.ContainsAny(label, " \t\n"):
		return Identity{}, fmt.Errorf("identity %q contains whitespace", label)
	}
	return Identity{Label: label, Kind: Human}, nil
}

// Identified reports whether actor names a person or an agent: not empty,
// not unidentified and not one of the reserved labels.
func Identified(actor string) bool {
	switch {
	case actor == "", actor == ActorSystem, actor == ActorUnidentified, strings.HasPrefix(actor, "import:"), strings.HasPrefix(actor, "review:"):
		return false
	}
	return true
}

// ResolveIdentity applies the precedence --as → TRAIN_AS → GTRAIN_NOTIFY_AS.
// An empty value at one level falls through to the next.
func ResolveIdentity(flag string, getenv func(string) string) (Identity, error) {
	for _, src := range []struct{ name, val string }{
		{"--as", flag},
		{"TRAIN_AS", getenv("TRAIN_AS")},
		{"GTRAIN_NOTIFY_AS", getenv("GTRAIN_NOTIFY_AS")},
	} {
		if strings.TrimSpace(src.val) == "" {
			continue
		}
		id, err := ParseIdentity(src.val)
		if err != nil {
			return Identity{}, fmt.Errorf("%s: %w", src.name, err)
		}
		id.Source = src.name
		return id, nil
	}
	return Identity{Kind: Unidentified}, nil
}

// Known reports whether the caller said who they are.
func (i Identity) Known() bool { return i.Kind != Unidentified }

// IsAgent reports whether the caller is an agent session.
func (i Identity) IsAgent() bool { return i.Kind == Agent }

// Actor is the string recorded in events.
func (i Identity) Actor() string {
	if !i.Known() {
		return ActorUnidentified
	}
	return i.Label
}

// Tool and Session split an agent label; both are empty for other kinds.
func (i Identity) Tool() string {
	if m := agentLabel.FindStringSubmatch(i.Label); m != nil {
		return m[1]
	}
	return ""
}

func (i Identity) Session() string {
	if m := agentLabel.FindStringSubmatch(i.Label); m != nil {
		return m[2]
	}
	return ""
}
