package cli

import (
	"time"

	"github.com/nexu-io/gtrain/internal/importer"
	"github.com/nexu-io/gtrain/internal/model"
)

// `log` lists events of the log, root and derived, in seq order,
// including the legacy history an import has not appended yet. Read-only.

func init() {
	register(Command{
		Name:     "log",
		Group:    GroupLedger,
		Summary:  "query the event log",
		ReadOnly: true,
		Spec: Spec{Flags: []Flag{
			{Name: "type", Kind: List, Metavar: "TYPE", Help: "event type, or a domain such as review (repeatable)"},
			{Name: "unit", Kind: List, Metavar: "UNIT", Help: "events about this unit (repeatable)"},
			{Name: "train", Kind: Value, Metavar: "TRAIN", Help: "events about this train, including units boarding it"},
			{Name: "actor", Kind: Value, Metavar: "ACTOR", Help: "events caused by this identity (import:python, system, ...)"},
			{Name: "since", Kind: Value, Metavar: "TIME", Help: "events at or after TIME (RFC 3339 or YYYY-MM-DD)"},
			{Name: "until", Kind: Value, Metavar: "TIME", Help: "events at or before TIME (RFC 3339 or YYYY-MM-DD)"},
			{Name: "limit", Kind: Value, Metavar: "N", Help: "only the last N matching events"},
			{Name: "json", Kind: Bool, Help: "print the events as a JSON array"},
		}},
		Run: runLog,
	})
}

func runLog(c *Ctx) error {
	f := importer.Filter{Types: c.Args.Strings("type"), Units: c.Args.Strings("unit"), Train: c.Args.String("train"), Actor: c.Args.String("actor")}
	var err error
	if f.Limit, err = c.Args.Int("limit", 0); err != nil {
		return err
	}
	if f.Limit < 0 {
		return Usagef("argument --limit: must not be negative")
	}
	for _, t := range []struct {
		name string
		dst  *time.Time
		end  bool
	}{{"since", &f.Since, false}, {"until", &f.Until, true}} {
		if s := c.Args.String(t.name); s != "" {
			if *t.dst, err = importer.ParseTime(s, t.end); err != nil {
				return Usagef("argument --%s: %v", t.name, err)
			}
		}
	}
	events, err := currentEvents(c)
	if err != nil {
		return err
	}
	sel := f.Select(importer.Visible(importer.Flatten(events)))
	if c.JSON {
		if sel == nil {
			sel = []model.Event{}
		}
		return c.PrintJSON(sel)
	}
	for _, ev := range sel {
		c.Printf("%s\n", importer.Line(ev))
	}
	return nil
}
