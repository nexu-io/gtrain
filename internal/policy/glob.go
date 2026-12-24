package policy

import (
	"fmt"
	"path"
	"strings"
)

// Glob semantics used by every path list in the policy:
//   - paths are repository-relative with "/" separators;
//   - "**" matches any number of whole segments, including none;
//   - "*", "?" and "[...]" match within one segment (path.Match);
//   - a pattern without "/" matches the base name at any depth ("*.md");
//   - a trailing "/" means everything below that directory ("docs/").

// Match reports whether path p matches pattern.
func Match(pattern, p string) bool {
	pattern = strings.TrimPrefix(pattern, "/")
	if strings.HasSuffix(pattern, "/") {
		pattern += "**"
	}
	if !strings.Contains(pattern, "/") && pattern != "**" {
		ok, _ := path.Match(pattern, path.Base(p))
		return ok
	}
	return matchSegs(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

func matchSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			rest := pat[1:]
			for i := 0; i <= len(segs); i++ {
				if matchSegs(rest, segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], segs[0]); !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// MatchAny reports whether p matches any of patterns.
func MatchAny(patterns []string, p string) bool {
	for _, pat := range patterns {
		if Match(pat, p) {
			return true
		}
	}
	return false
}

// AnyFileMatches reports whether any of files matches any of patterns.
func AnyFileMatches(patterns, files []string) bool {
	for _, f := range files {
		if MatchAny(patterns, f) {
			return true
		}
	}
	return false
}

// ValidGlob reports a malformed pattern.
func ValidGlob(pattern string) error {
	if strings.TrimSpace(pattern) == "" {
		return fmt.Errorf("empty pattern")
	}
	for _, seg := range strings.Split(strings.Trim(pattern, "/"), "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("bad pattern %q: %w", pattern, err)
		}
	}
	return nil
}

func validGlobs(pr *problems, section string, patterns []string) {
	for _, p := range patterns {
		if err := ValidGlob(p); err != nil {
			pr.add(section, "%v", err)
		}
	}
}
