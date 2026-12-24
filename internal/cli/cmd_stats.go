package cli

import (
	"github.com/nexu-io/gtrain/internal/importer"
)

// `stats` computes review and delivery metrics from the event log
// (including the legacy history an import has not appended yet), printing
// "no data" for a metric the log cannot answer. Read-only.

func init() {
	register(Command{
		Name:     "stats",
		Group:    GroupLedger,
		Summary:  "print metrics from the event log",
		ReadOnly: true,
		Spec: Spec{Flags: []Flag{
			{Name: "unit", Kind: Value, Metavar: "UNIT", Help: "show L1 blocker histories of this unit"},
			{Name: "tune", Kind: Bool, Help: "print reviewer tuning recommendations (max 3) and a PASS audit sample"},
			{Name: "json", Kind: Bool, Help: "print the metrics as JSON (null: no data)"},
		}},
		Run: runStats,
	})
}

func runStats(c *Ctx) error {
	events, err := currentEvents(c)
	if err != nil {
		return err
	}
	flat := importer.WithLegacyReports(importer.Flatten(events), c.Ledger.Dir, c.Args.String("unit"))
	if c.Args.Bool("tune") {
		tr := importer.ComputeTune(flat, c.Now())
		if c.JSON {
			return c.PrintJSON(tr)
		}
		return tr.Text(c.Stdout)
	}
	if unit := c.Args.String("unit"); unit != "" {
		report := importer.UnitBlockers(flat, unit)
		if c.JSON {
			return c.PrintJSON(report)
		}
		return report.Text(c.Stdout)
	}
	s := importer.ComputeStats(flat, c.Now())
	if c.JSON {
		return c.PrintJSON(s)
	}
	return s.Text(c.Stdout)
}
