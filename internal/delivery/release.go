package delivery

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Release numbers. A release is named when it lands: one PATCH
// past the highest <prefix>MAJOR.MINOR.PATCH tag. Tags written before this
// scheme may carry a hotfix letter (v2.3.12a); they order after their
// MAJOR.MINOR.PATCH and are never minted again.

var releaseVersion = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)([a-z]?)$`)

// Version is a parsed release number.
type Version struct {
	Core   [3]uint64
	Letter string // legacy hotfix letter, "" for every new release
}

// ParseVersion parses MAJOR.MINOR.PATCH with an optional legacy letter.
func ParseVersion(s string) (Version, bool) {
	m := releaseVersion.FindStringSubmatch(s)
	if m == nil {
		return Version{}, false
	}
	var v Version
	for i := range v.Core {
		n, err := strconv.ParseUint(m[i+1], 10, 64)
		if err != nil {
			return Version{}, false
		}
		v.Core[i] = n
	}
	v.Letter = m[4]
	return v, true
}

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d%s", v.Core[0], v.Core[1], v.Core[2], v.Letter)
}

// Less orders releases: by MAJOR.MINOR.PATCH, then the letter (none first).
func (v Version) Less(w Version) bool {
	if v.Core != w.Core {
		for i := range v.Core {
			if v.Core[i] != w.Core[i] {
				return v.Core[i] < w.Core[i]
			}
		}
	}
	return v.Letter < w.Letter
}

// NextPatch is the release after v: PATCH+1, without a letter.
func (v Version) NextPatch() Version {
	return Version{Core: [3]uint64{v.Core[0], v.Core[1], v.Core[2] + 1}}
}

// ReleaseTags picks the release tags among tag names (without refs/tags/):
// version -> tag name, for names <prefix><version>.
func ReleaseTags(names []string, prefix string) map[string]Version {
	out := map[string]Version{}
	for _, n := range names {
		rest, ok := strings.CutPrefix(n, prefix)
		if !ok {
			continue
		}
		if v, ok := ParseVersion(rest); ok {
			out[n] = v
		}
	}
	return out
}

// NextRelease returns the release after the highest of tags (from
// ReleaseTags) and that highest one; ok is false when there is none.
func NextRelease(tags map[string]Version) (next, latest Version, ok bool) {
	for _, v := range tags {
		if !ok || latest.Less(v) {
			latest, ok = v, true
		}
	}
	if !ok {
		return Version{}, Version{}, false
	}
	return latest.NextPatch(), latest, true
}
