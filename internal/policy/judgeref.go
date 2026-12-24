package policy

import (
	"errors"
	"os"
	"strings"
)

// judge_ref.
//
// judge_ref names the train version whose judge decides a change. It is
// read from the policy of the merge base / trunk commit, never from the
// working tree, so a change to train or to the policy cannot approve itself.
// The caller reads `git show <base>:.train/policy` and hands the reader here;
// this package does no git.

// LoadFrom parses the policy that read returns for Path. A missing file
// (read returns an error wrapping os.ErrNotExist) gives the defaults.
func LoadFrom(read func(rel string) ([]byte, error), source string, strict bool) (*Policy, error) {
	data, err := read(Path)
	if errors.Is(err, os.ErrNotExist) {
		p := Default()
		p.Source = source + " (no policy)"
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	return Parse(data, source, strict)
}

func (p *Policy) validateJudgeRef(pr *problems) {
	if strings.ContainsAny(p.JudgeRef, " \t\n") {
		pr.add("judge_ref", "%q is not a git ref", p.JudgeRef)
	}
}
