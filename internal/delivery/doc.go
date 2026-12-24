// Package delivery implements dispatch, ci, pr and land: the PR body,
// forge observations as ci.observed and human.confirmed events, merges and
// log retention.
//
// The functions here are pure or touch only the paths they are given; the
// commands in internal/cli/cmd_{dispatch,ci,pr,land}.go do the I/O (git,
// forge, ledger) around them.
package delivery

// Short is a compact commit ID: the first 10 characters, "-" when empty.
func Short(sha string) string {
	if sha == "" {
		return "-"
	}
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}
