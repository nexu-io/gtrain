package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/nexu-io/gtrain/internal/admission"
	"github.com/nexu-io/gtrain/internal/model"
)

//

func init() {
	register(Command{
		Name:    "admit",
		Group:   GroupCase,
		Summary: "admit an acceptance case after proving it can fail",
		Spec: Spec{
			Flags: []Flag{
				{Name: "unit", Kind: Value, Metavar: "UNIT", Help: "the unit whose head declares and passes the case (default: the unit of this worktree)"},
				{Name: "observed", Kind: Bool, Help: "prove it by a failure on the unit's fork point (or --at) with only the case's declaration and harness taken from the unit, instead of the declared faults"},
				{Name: "at", Kind: Value, Metavar: "COMMIT", Help: "with --observed: an ancestor of the fork point to observe the failure on"},
				{Name: "timeout", Kind: Value, Metavar: "DURATION", Help: "bound for one run of the case (default: the case's timeout, else checks.timeout)"},
			},
			Positionals: []Positional{{Name: "case", Nargs: One, Help: "acceptance case id (acceptance.cases in .train/policy at the unit head)"}},
		},
		Run: runAdmit,
	})
}

func runAdmit(c *Ctx) error {
	if c.Args.Has("at") && !c.Args.Bool("observed") {
		return Usagef("--at applies only with --observed")
	}
	timeout, err := c.Args.Duration("timeout", 0)
	if err != nil {
		return err
	}
	st, err := c.State()
	if err != nil {
		return err
	}
	name := c.Args.String("unit")
	if name == "" {
		u := c.UnitHere(st)
		if u == nil {
			return Failf("specify --unit <unit> or run inside a registered unit worktree")
		}
		name = u.Name
	}
	u := st.Units[name]
	if u == nil {
		return Failf("unit '%s' not found in state", name)
	}
	if err := c.RequireGo(model.UnitSubject(u.Name), u.Owner); err != nil {
		return err
	}
	var progress io.Writer = c.Stdout
	if c.JSON {
		progress = c.Stderr
	}
	res, err := admission.Admit(c.Context, admission.AdmitDeps{
		State: st, Receipts: c.Ledger.Receipts(), Git: c.Git(), Env: c.Env, LogDir: c.Ledger.LogsDir(),
		Actor: c.Identity.Actor(), Now: c.Now, Out: progress, Timeout: timeout,
	}, admission.AdmitRequest{Case: c.Args.String("case"), Unit: u.Name, Observed: c.Args.Bool("observed"), At: c.Args.String("at")})
	if err != nil {
		return Failf("%s", err)
	}
	if res.Event != nil {
		cm, err := c.Commit(*res.Event)
		if err != nil {
			return err
		}
		res.Event = &cm.Events[0]
	}
	var remedy []string
	if res.Setup != "" {
		again := []string{"admit", res.Case, "--unit", res.Unit}
		if c.Args.Bool("observed") {
			again = append(again, "--observed")
		}
		if at := c.Args.String("at"); at != "" {
			again = append(again, "--at", at)
		}
		remedy = []string{c.Remedy(again...)}
	}
	code := admitExit(res)
	if c.JSON {
		out := admitJSON(res)
		out.Remedy = remedy
		if err := c.PrintJSON(out); err != nil {
			return err
		}
		return Exit(code)
	}
	c.Printf("%s", admitText(res, remedy))
	return Exit(code)
}

func admitExit(r *admission.AdmitResult) int {
	switch {
	case r.Admitted():
		return model.ExitOK
	case r.Run.Result == model.UNKNOWN, r.Setup != "":
		return model.ExitUnknown
	}
	return model.ExitFail
}

type admitOutput struct {
	Case        string              `json:"case"`
	Unit        string              `json:"unit"`
	Head        string              `json:"head"`
	Content     string              `json:"content"`
	CaseHash    string              `json:"case_hash"`
	HarnessHash string              `json:"harness_hash"`
	Admitted    bool                `json:"admitted"`
	Already     bool                `json:"already,omitempty"`
	Run         *model.Receipt      `json:"run"`
	Admission   *model.CaseAdmitted `json:"admission,omitempty"`
	Event       string              `json:"event,omitempty"`
	// Setup: a proof run failed for another reason than the case failing.
	Setup  string   `json:"setup,omitempty"`
	Remedy []string `json:"remedy,omitempty"`
}

func admitJSON(r *admission.AdmitResult) admitOutput {
	out := admitOutput{Case: r.Case, Unit: r.Unit, Head: r.Head, Content: r.Content, CaseHash: r.CaseHash,
		HarnessHash: r.HarnessHash, Admitted: r.Admitted(), Already: r.Already != nil, Run: r.Run, Admission: r.Admission, Setup: r.Setup}
	if r.Already != nil {
		out.Admission, out.Event = &r.Already.CaseAdmitted, r.Already.Event
	} else if r.Event != nil {
		out.Event = r.Event.ID
	}
	return out
}

func admitText(r *admission.AdmitResult, remedy []string) string {
	var b strings.Builder
	head := admitShort(r.Head)
	switch {
	case r.Run.Result != model.PASS:
		what := "fails"
		if r.Run.Result == model.UNKNOWN {
			what = "has no observable result"
		}
		fmt.Fprintf(&b, "case %s %s on unit '%s' at %s; it must pass on the unit before it is admitted", r.Case, what, r.Unit, head)
		if r.Run.Log != "" {
			fmt.Fprintf(&b, " (log: %s)", r.Run.Log)
		}
		b.WriteString("\n")
	case r.Setup != "":
		fmt.Fprintf(&b, "case %s not admitted: setup failure %s\n"+
			"  a run that fails for another reason than the case failing proves nothing; make the files its run\n"+
			"  needs part of its harness, or declare its failing exits and output (fail_exit_codes, fail_output)\n"+
			"  in .train/policy, then rerun:\n", r.Case, r.Setup)
		for _, line := range remedy {
			fmt.Fprintf(&b, "  %s\n", line)
		}
	case r.Already != nil:
		fmt.Fprintf(&b, "case %s is already admitted (%s, %s) for its current definition and harness; it passes at %s\n",
			r.Case, r.Already.Method, r.Already.At, head)
	case r.Admission.OK && r.Admission.Method == model.AdmitObserved:
		fmt.Fprintf(&b, "admitted case %s: it fails on %s and passes at %s\n", r.Case, admitShort(r.Admission.ObservedCommit), head)
	case r.Admission.OK:
		fmt.Fprintf(&b, "admitted case %s: it catches %d injected fault(s) and passes at %s\n", r.Case, len(r.Admission.Faults), head)
	case r.Admission.Method == model.AdmitObserved:
		fmt.Fprintf(&b, "case %s not admitted: it passes on %s, so nothing proves it can fail "+
			"(observe it on an older ancestor with --at, or declare faults for it)\n", r.Case, admitShort(r.Admission.ObservedCommit))
	default:
		fmt.Fprintf(&b, "case %s not admitted:\n", r.Case)
		for _, f := range r.Admission.Faults {
			if !f.Caught {
				fmt.Fprintf(&b, "  fault %s not caught: %s\n", f.Fault, f.Reason)
			}
		}
	}
	return b.String()
}

func admitShort(h string) string {
	if len(h) > 7 {
		return h[:7]
	}
	return h
}
