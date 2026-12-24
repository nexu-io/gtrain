package policy

import "regexp"

// Release section.
//
// A release number is taken when a train lands, never when it starts: `land`
// tags the commit that reached the base <tag_prefix>MAJOR.MINOR.PATCH, one
// PATCH past the highest such tag on the remote. Pushing a new tag is the
// lock, so two sessions never ship the same number. Train names are then
// labels only (`start` refuses one that looks like a version).
type Release struct {
	// TagPrefix enables release tags ("v" -> v2.3.14). Empty: `land` tags
	// nothing and train names are free.
	TagPrefix string `yaml:"tag_prefix" json:"tag_prefix,omitempty"`
}

// Enabled reports whether landing a train tags a release.
func (r Release) Enabled() bool { return r.TagPrefix != "" }

var tagPrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._/-]*$|^$`)

func (r *Release) validate(pr *problems) {
	if !tagPrefix.MatchString(r.TagPrefix) {
		pr.add("release.tag_prefix", "must start with a letter and hold only letters, digits, '.', '_', '/' or '-'")
	}
}
