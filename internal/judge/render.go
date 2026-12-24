package judge

import (
	"fmt"
	"strings"

	"github.com/nexu-io/gtrain/internal/model"
)

// Text renders a verdict for terminal output.
//
//	UNKNOWN  unit billing-retry @ tree 4f1c2ab
//	  check   go-test         PASS     reused receipt, inputs unchanged
//	  review  L1              UNKNOWN  last verdict bound to tree 9d03e77, content changed
//	  deps    billing-schema  PASS     aboard
//	remedy:
//	  train review billing-retry
//
// A failed or unknown item with a log names it after its note. A unit's
// phase and the pinned judge_ref, when the policy sets one, are printed
// before the remedies.
func (v Verdict) Text() string {
	var b strings.Builder
	content := short(v.Content)
	if content == "" {
		content = "(unknown)"
	}
	fmt.Fprintf(&b, "%s  %s %s @ tree %s\n", v.Result, v.Subject.Kind, v.Subject.Name, content)
	var wk, wn, wr int
	for _, it := range v.Items {
		wk, wn, wr = max(wk, len(it.Kind)), max(wn, len(it.Name)), max(wr, len(it.Result))
	}
	for _, it := range v.Items {
		note := it.Note
		if it.Log != "" && it.Result != model.PASS {
			if note != "" {
				note += " "
			}
			note += "(log: " + it.Log + ")"
		}
		line := fmt.Sprintf("  %-*s  %-*s  %-*s  %s", wk, it.Kind, wn, it.Name, wr, it.Result, note)
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	if v.Phase != "" {
		fmt.Fprintf(&b, "phase %s\n", v.Phase)
	}
	if v.JudgeRef != "" {
		fmt.Fprintf(&b, "judge_ref %s (policy at %s)\n", v.JudgeRef, short(v.JudgeRefAt))
	}
	if len(v.Remedy) > 0 {
		b.WriteString("remedy:\n")
		for _, r := range v.Remedy {
			fmt.Fprintf(&b, "  %s\n", r)
		}
	}
	return b.String()
}
