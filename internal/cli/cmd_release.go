package cli

// `release`: name a release when it ships, never when its train
// starts. The number is one PATCH past the highest <prefix>MAJOR.MINOR.PATCH
// tag on the remote, and pushing the new tag is the lock: a push that finds
// the tag taken reads the tags again and takes the next number. `land` runs
// it for the commit the train landed as when policy release.tag_prefix is set.

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/nexu-io/gtrain/internal/admission"
	"github.com/nexu-io/gtrain/internal/delivery"
	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
)

// relAttempts bounds how often a release retries after another session took
// the number it chose.
const relAttempts = 5

func init() {
	register(Command{
		Name:    "release",
		Group:   GroupDelivery,
		Summary: "tag a commit on the base with the next release number (land does this for a train)",
		Spec: Spec{Flags: []Flag{
			{Name: "commit", Kind: Value, Metavar: "REF", Help: "Commit that ships, e.g. origin/main after a hotfix PR merged (required)"},
			{Name: "version", Kind: Value, Metavar: "X.Y.Z", Help: "Take this number instead of the next PATCH (it must be free and above the latest)"},
			{Name: "base", Kind: Value, Help: "Base the commit must be on (default: origin/main)"},
			{Name: "prefix", Kind: Value, Help: "Tag prefix when the policy sets none (policy release.tag_prefix)"},
			{Name: "dry-run", Kind: Bool, Help: "Print the number the commit would get without pushing a tag"},
		}},
		Run: func(c *Ctx) error {
			ref := strings.TrimSpace(c.Args.String("commit"))
			if ref == "" {
				return Failf("`release` needs --commit <ref>: the commit that ships (e.g. origin/main after a hotfix merged)")
			}
			pol, err := c.Policy()
			if err != nil {
				return err
			}
			g := c.Git()
			if b, ok := strings.CutPrefix(ref, pol.Forge.Remote+"/"); ok {
				_, _ = g.WithTimeout(dlvFetchTimeout).Run("fetch", pol.Forge.Remote, b)
			}
			sha, err := g.RevParse(ref)
			if err != nil || sha == "" {
				return Failf("cannot resolve %s to a commit", ref)
			}
			base := c.Args.String("base")
			if base == "" {
				base = pol.Forge.Remote + "/main"
			}
			prefix := c.Args.String("prefix")
			if prefix == "" {
				prefix = relPrefix(c, g, sha, base)
			}
			if prefix == "" {
				return Failf("release tags are off for this repository: set release.tag_prefix in .train/policy, or pass --prefix")
			}
			r, err := dlvRelease(c, g, prefix, pol.Forge.Remote, base, sha, c.Args.String("version"), c.Args.Bool("dry-run"), model.RepoSubject())
			if err != nil {
				return err
			}
			dlvReleaseReport(c, dlvOut(c), r)
			if c.JSON {
				return c.PrintJSON(map[string]any{"version": r.Version, "tag": r.Tag, "commit": r.Commit, "existing": r.Existing, "dry_run": r.DryRun})
			}
			return nil
		},
	})
}

// relResult is the release a commit has or got.
type relResult struct {
	Version, Tag, Commit string
	Existing             bool // the commit already carried a release tag
	DryRun               bool
}

// dlvRelease tags sha with the next release (or want) on remote and records
// release.tagged on subj. A commit that already carries a release tag keeps
// it: landing or releasing twice never mints a second number.
func dlvRelease(c *Ctx, g *gitx.Git, prefix, remote, base, sha, want string, dry bool, subj model.Subject) (relResult, error) {
	var wanted delivery.Version
	if want != "" {
		v, ok := delivery.ParseVersion(want)
		if !ok || v.Letter != "" {
			return relResult{}, Failf("--version must be MAJOR.MINOR.PATCH, got %q", want)
		}
		wanted = v
	}
	rg := g.WithTimeout(dlvFetchTimeout)
	// Only what reached the base ships: a tag push would upload any commit.
	if b, ok := strings.CutPrefix(base, remote+"/"); ok {
		_, _ = rg.Run("fetch", remote, b) // offline: judge against what we have
	}
	if in, err := g.IsAncestor(sha, base); err != nil || !in {
		return relResult{}, Failf("%s is not on %s: only a commit that reached the base gets a release number (fetch, or merge it first)", delivery.Short(sha), base)
	}
	for attempt := 0; attempt < relAttempts; attempt++ {
		tags, err := relRemoteTags(rg, remote, prefix)
		if err != nil {
			return relResult{}, Failf("reading release tags from %s: %v", remote, err)
		}
		names := make([]string, 0, len(tags))
		for n := range tags {
			names = append(names, n)
		}
		versions := delivery.ReleaseTags(names, prefix)
		var have *relResult
		for n, v := range versions {
			if tags[n] == sha && (have == nil || versions[have.Tag].Less(v)) {
				have = &relResult{Version: v.String(), Tag: n, Commit: sha, Existing: true}
			}
		}
		if have != nil {
			return *have, nil
		}
		next, latest, ok := delivery.NextRelease(versions)
		if ok {
			if top := tags[prefix+latest.String()]; top != "" && top != sha {
				if !g.Verify(top + "^{commit}") {
					_, _ = rg.Run("fetch", "--no-tags", remote, "refs/tags/"+prefix+latest.String())
				}
				if !g.Verify(top + "^{commit}") {
					return relResult{}, Failf("cannot read the commit of the latest release %s%s from %s, so cannot tell whether %s already ships in it", prefix, latest, remote, delivery.Short(sha))
				}
				if in, _ := g.IsAncestor(sha, top); in {
					return relResult{}, Failf("%s already ships in release %s (%s%s at %s): a newer release holds it, so it gets no number of its own", delivery.Short(sha), latest, prefix, latest, delivery.Short(top))
				}
			}
		}
		switch {
		case want != "":
			if _, taken := tags[prefix+wanted.String()]; taken {
				return relResult{}, Failf("%s%s already exists on %s", prefix, wanted, remote)
			}
			if ok && !latest.Less(wanted) {
				return relResult{}, Failf("--version %s is not above the latest release %s", wanted, latest)
			}
			next = wanted
		case !ok:
			return relResult{}, Failf("%s has no %sMAJOR.MINOR.PATCH tag yet: name the first release with --version", remote, prefix)
		}
		r := relResult{Version: next.String(), Tag: prefix + next.String(), Commit: sha, DryRun: dry}
		if dry {
			return r, nil
		}
		if _, err := rg.Run("push", remote, sha+":refs/tags/"+r.Tag); err != nil {
			var ge *gitx.Error
			if errors.As(err, &ge) && !ge.TimedOut && relTaken(ge.Stderr) && want == "" {
				continue // another session took this number first
			}
			return relResult{}, Failf("pushing %s to %s: %v", r.Tag, remote, err)
		}
		if _, err := rg.Run("fetch", "--no-tags", remote, "refs/tags/"+r.Tag+":refs/tags/"+r.Tag); err != nil {
			fmt.Fprintf(c.Stderr, "  warning: %s is on %s but not fetched here: %v\n", r.Tag, remote, err)
		}
		if _, err := c.Commit(model.MustNew(subj, model.ReleaseTagged{Version: r.Version, Tag: r.Tag, Commit: sha})); err != nil {
			fmt.Fprintf(c.Stderr, "  warning: %s is pushed but not recorded: %v\n", r.Tag, err)
		}
		return r, nil
	}
	return relResult{}, Failf("other sessions took %d release numbers in a row; run `%s` again", relAttempts, c.Remedy("release", "--commit", sha))
}

// relTaken reports whether a rejected push found the tag already there.
func relTaken(stderr string) bool {
	return strings.Contains(stderr, "already exists") || strings.Contains(stderr, "[rejected]")
}

// relRemoteTags lists remote tags under prefix: name -> commit, peeled for
// annotated tags.
func relRemoteTags(g *gitx.Git, remote, prefix string) (map[string]string, error) {
	lines, err := g.Lines("ls-remote", "--tags", remote, "refs/tags/"+prefix+"*")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, l := range lines {
		sha, ref, ok := strings.Cut(l, "\t")
		if !ok {
			continue
		}
		name := strings.TrimPrefix(ref, "refs/tags/")
		if base, peeled := strings.CutSuffix(name, "^{}"); peeled {
			out[base] = sha
		} else if _, seen := out[name]; !seen {
			out[name] = sha
		}
	}
	return out, nil
}

func dlvReleaseReport(c *Ctx, out io.Writer, r relResult) {
	short := delivery.Short(r.Commit)
	switch {
	case r.Existing:
		fmt.Fprintf(out, "%s is already release %s (%s).\n", short, r.Version, r.Tag)
	case r.DryRun:
		fmt.Fprintf(out, "%s would be release %s (%s); nothing pushed.\n", short, r.Version, r.Tag)
	default:
		fmt.Fprintf(out, "Release %s: tagged %s at %s. Ship it with this number.\n", r.Version, r.Tag, short)
	}
}

// dlvLandedCommit finds the commit of base that a landed train shipped as:
// the tip itself when it is on base's first-parent line (fast-forward or a
// rebase that kept it), the merge commit that brought it in, or the newest
// recent first-parent commit with the tip's tree (a rebase that rewrote it).
// "" when none of these holds.
func dlvLandedCommit(g *gitx.Git, tip, base string) string {
	line, err := g.Lines("rev-list", "--first-parent", "-n", "500", base)
	if err != nil || tip == "" {
		return ""
	}
	for _, s := range line {
		if s == tip {
			return tip
		}
	}
	if in, _ := g.IsAncestor(tip, base); in {
		if m, err := g.Lines("rev-list", "--first-parent", "--ancestry-path", "--reverse", tip+".."+base); err == nil && len(m) > 0 {
			return m[0]
		}
	}
	tree, err := g.Tree(tip)
	if err != nil || tree == "" {
		return ""
	}
	// The oldest match: a later commit can restore the same tree (a revert).
	match := ""
	for i, s := range line {
		if i >= 50 {
			break
		}
		if t, _ := g.Tree(s); t == tree {
			match = s
		}
	}
	if match != "" {
		return match
	}
	// A rebase onto a base that moved rewrote the commits and the tree: the
	// rewritten tip is the newest recent base commit outside the train with
	// the tip's own change.
	want := relPatchID(g, tip)
	if want == "" {
		return ""
	}
	recent, err := g.Lines("rev-list", "--first-parent", "-n", "50", base, "^"+tip)
	if err != nil {
		return ""
	}
	for _, s := range recent {
		if relPatchID(g, s) == want {
			return s
		}
	}
	return ""
}

// relPatchID is the stable patch ID of rev's own change ("" for a merge or
// an empty change).
func relPatchID(g *gitx.Git, rev string) string {
	diff, err := g.Run("diff-tree", "-p", "--root", "--no-commit-id", rev)
	if err != nil || strings.TrimSpace(diff) == "" {
		return ""
	}
	out, err := g.RunInput(diff, "patch-id", "--stable")
	if err != nil {
		return ""
	}
	id, _, _ := strings.Cut(strings.TrimSpace(out), " ")
	return id
}

// relPrefix is the release tag prefix in force: the policy committed at the
// first of revs that sets one (the commit that ships, then the base), else
// the main checkout's. The committed policy comes first, so the train that
// turns release tags on is tagged although the main checkout may still hold
// the old file.
func relPrefix(c *Ctx, g *gitx.Git, revs ...string) string {
	for _, rev := range revs {
		if rev == "" || !g.Verify(rev) {
			continue
		}
		if p, err := admission.PolicyAt(g, rev); err == nil && p.Release.Enabled() {
			return p.Release.TagPrefix
		}
	}
	if p, err := c.Policy(); err == nil {
		return p.Release.TagPrefix
	}
	return ""
}
