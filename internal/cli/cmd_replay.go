package cli

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/nexu-io/gtrain/internal/rules"
)

//

func init() {
	register(Command{
		Name:     "replay",
		Group:    GroupLedger,
		Summary:  "re-derive history with another rule set and print the diff",
		ReadOnly: true,
		Spec: Spec{
			Flags: []Flag{
				{Name: "rules", Kind: Value, Required: true, Metavar: "VERSION", Help: "rule-set version to replay the history with"},
			},
		},
		Run: runReplay,
	})
}

func runReplay(c *Ctx) error {
	version, err := c.Args.Int("rules", 0)
	if err != nil {
		return err
	}
	if version < 1 {
		return Usagef("argument --rules: a rule-set version is 1 or more (current: %d)", rules.Current)
	}
	pol, err := c.Policy()
	if err != nil {
		return err
	}
	events, err := c.Ledger.Read()
	if err != nil {
		return err
	}
	d, err := rules.Replay(events, version, pol)
	if err != nil {
		return err
	}
	if c.JSON {
		return c.PrintJSON(d)
	}
	c.Printf("%s", replayText(d))
	return nil
}

func replayText(d rules.Diff) string {
	var b strings.Builder
	from := fmt.Sprint(d.From)
	if d.From == 0 {
		from = "mixed or no"
	}
	fmt.Fprintf(&b, "Replayed %d root event(s) under rules %d (the log was written under %s rules): %d derived event(s) in the log, %d under rules %d.\n",
		d.Roots, d.To, from, d.Derived[0], d.Derived[1], d.To)
	if d.Empty() {
		b.WriteString("No difference.\n")
		return b.String()
	}
	if len(d.Units) > 0 {
		fmt.Fprintf(&b, "\nUnits (%d):\n", len(d.Units))
		for _, u := range d.Units {
			fmt.Fprintf(&b, "  %s\n", u.Unit)
			bv, av := reflect.ValueOf(u.Before), reflect.ValueOf(u.After)
			for i := 0; i < bv.NumField(); i++ {
				if reflect.DeepEqual(bv.Field(i).Interface(), av.Field(i).Interface()) {
					continue
				}
				name := strings.Split(bv.Type().Field(i).Tag.Get("json"), ",")[0]
				fmt.Fprintf(&b, "    %-14s %s -> %s\n", name, summaryValue(bv.Field(i).Interface()), summaryValue(av.Field(i).Interface()))
			}
		}
	}
	if len(d.Events) > 0 {
		fmt.Fprintf(&b, "\nEvents (%d):\n", len(d.Events))
		marks := map[string]string{rules.ChangeAdded: "+", rules.ChangeRemoved: "-", rules.ChangeChanged: "~"}
		for _, e := range d.Events {
			fmt.Fprintf(&b, "  %s %-20s %-28s %s\n", marks[e.Change], e.Type, e.Subj, e.ID)
		}
	}
	if len(d.Refused) > 0 {
		fmt.Fprintf(&b, "\nRefused under rules %d (%d):\n", d.To, len(d.Refused))
		for _, r := range d.Refused {
			fmt.Fprintf(&b, "  %s\n", r)
		}
	}
	return b.String()
}

func summaryValue(v any) string {
	switch x := v.(type) {
	case string:
		if x == "" {
			return "-"
		}
		return x
	case []string:
		if len(x) == 0 {
			return "-"
		}
		return strings.Join(x, ",")
	case map[string]int:
		if len(x) == 0 {
			return "-"
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = fmt.Sprintf("%s=%d", k, x[k])
		}
		return strings.Join(parts, ",")
	}
	return fmt.Sprint(v)
}
