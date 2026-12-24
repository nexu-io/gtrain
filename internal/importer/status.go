package importer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/nexu-io/gtrain/internal/gitx"
	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// StatusView is what `status` reads.
// It runs only read-only git commands.
type StatusView struct {
	State        *state.State
	Repo         string // repository name (basename of the main checkout)
	Main         string // main checkout
	WorktreeBase string // ~/code/.worktree/<repo>
	Session      string // TRAIN_NAME, "" when unset
	Me           string // caller identity label, "" when unidentified
	Prog         string // program name in the printed hints
	Now          time.Time
	Git          func(dir string) *gitx.Git
}

// reviewRunningMax is how long a background review counts as running.
const reviewRunningMax = 30 * time.Minute

// shortSHA is a compact commit ID: the first 10 characters, "-" when empty.
func shortSHA(sha string) string {
	if sha == "" {
		return "-"
	}
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func formatShortDur(d time.Duration) string {
	if d < time.Minute {
		return "<1m"
	}
	d = d.Round(time.Minute)
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	if h == 0 {
		return fmt.Sprintf("%dm", m)
	}
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%02dm", h, m)
}

// gitErr renders a failed git call in the legacy format.
func gitErr(dir string, args []string, err error) error {
	var ge *gitx.Error
	msg := err.Error()
	if errors.As(err, &ge) {
		msg = strings.TrimSpace(ge.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(ge.Stdout)
		}
	}
	return fmt.Errorf("git %s failed in %s: %s", strings.Join(args, " "), dir, msg)
}

// resolveSHA is a revision lookup: a commit or an error.
func (v *StatusView) resolveSHA(dir, ref string) (string, error) {
	sha, err := v.Git(dir).RevParse(ref)
	if err != nil {
		return "", fmt.Errorf("cannot resolve git commit ref: %s", ref)
	}
	return sha, nil
}

func (v *StatusView) refExists(ref string) bool { return v.Git(v.Main).Verify(ref) }

func pathExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

// resolvePath is Python's non-strict Path.resolve.
func resolvePath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return filepath.Clean(p)
}

// sessionBranch resolves TRAIN_NAME in this order: the name, train/<name>, or
// the raw value when neither is a train.
func sessionBranch(st *state.State, sess string) string {
	if sess == "" {
		return ""
	}
	if _, ok := st.Trains[sess]; ok {
		return sess
	}
	if _, ok := st.Trains["train/"+sess]; ok {
		return "train/" + sess
	}
	return sess
}

func (v *StatusView) untracked() []string {
	managed := map[string]bool{}
	for _, u := range v.State.Units {
		if u.Worktree != "" {
			managed[resolvePath(u.Worktree)] = true
		}
	}
	entries, err := os.ReadDir(v.WorktreeBase)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		p := filepath.Join(v.WorktreeBase, e.Name())
		if strings.HasPrefix(e.Name(), ".") || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			continue
		}
		if !managed[resolvePath(p)] {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// JSON prints `status --json` in the legacy format: the raw records of
// legacy-managed trains and units, byte-for-byte in the legacy layout.
func (v *StatusView) JSON(w io.Writer) error {
	st := v.State
	var b bytes.Buffer
	str := func(s string) {
		if s == "" {
			b.WriteString("null")
			return
		}
		j, _ := json.Marshal(s)
		b.Write(j)
	}
	b.WriteString(`{"repo":`)
	str(v.Repo)
	b.WriteString(`,"main_root":`)
	str(v.Main)
	b.WriteString(`,"active_train":`)
	str(st.ActiveTrain)
	b.WriteString(`,"session_train":`)
	str(sessionBranch(st, v.Session))
	b.WriteString(`,"trains":{`)
	for i, name := range st.TrainNames() {
		if i > 0 {
			b.WriteByte(',')
		}
		str(name)
		b.WriteByte(':')
		if err := writeRecord(&b, st.Trains[name].Raw, v.withL2(st.Trains[name])); err != nil {
			return err
		}
	}
	b.WriteString(`},"units":{`)
	for i, name := range st.UnitNames() {
		if i > 0 {
			b.WriteByte(',')
		}
		str(name)
		b.WriteByte(':')
		if err := writeRecord(&b, st.Units[name].Raw, st.Units[name]); err != nil {
			return err
		}
	}
	b.WriteString(`},"untracked_worktrees":[`)
	for i, p := range v.untracked() {
		if i > 0 {
			b.WriteByte(',')
		}
		str(p)
	}
	b.WriteString(`]}`)
	out, err := PyIndent(b.Bytes())
	if err != nil {
		return err
	}
	out = append(out, '\n')
	_, err = w.Write(out)
	return err
}

// withL2 returns t with coupling.result filled in: the L2 evidence of the
// branch's head, bound by its tree as the gates bind it. It stays empty
// when the last review is of other content or undecided.
func (v *StatusView) withL2(t *state.Train) *state.Train {
	out := *t
	out.Coupling.Result = ""
	if r := v.l2(t); r != model.UNKNOWN {
		out.Coupling.Result = r
	}
	return &out
}

// l2 is the L2 evidence of t at the head of its branch: UNKNOWN when the
// branch is gone or the last review is of another tree.
func (v *StatusView) l2(t *state.Train) model.Result {
	if t.Coupling.Verdict == "" {
		return model.UNKNOWN
	}
	g := v.Git(v.Main)
	head, err := g.RevParse(t.Branch)
	if err != nil {
		return model.UNKNOWN
	}
	tree, _ := g.Tree(head)
	if !t.Coupling.BoundTo(tree, head) {
		return model.UNKNOWN
	}
	return v.State.L2Status(t)
}

func writeRecord(b *bytes.Buffer, raw json.RawMessage, v any) error {
	if raw != nil {
		b.Write(raw)
		return nil
	}
	j, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b.Write(j)
	return nil
}

// Text prints the status table in the legacy layout.
func (v *StatusView) Text(w io.Writer) error {
	st := v.State
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	p("Repository : %s (%s)", v.Repo, v.Main)
	sess := sessionBranch(st, v.Session)
	if sess != "" {
		p("Session    : TRAIN_NAME=%s (-> %s)", v.Session, sess)
	}
	var open []*state.Train
	for _, name := range st.TrainNames() {
		if t := st.Trains[name]; !t.Closed() {
			open = append(open, t)
		}
	}
	if len(open) == 0 {
		p("Trains     : (none active — start one with `%s start`)", v.Prog)
	} else {
		p("Trains     :")
		for _, t := range open {
			if err := v.trainLines(&b, t, sess); err != nil {
				return err
			}
		}
	}

	var units []*state.Unit
	for _, name := range st.UnitNames() {
		if u := st.Units[name]; u.Status == state.UnitOpen || u.Status == state.UnitEvicted {
			units = append(units, u)
		}
	}
	if len(units) > 0 {
		p("\nUnits      :")
	} else {
		p("\nUnits      : (no open unboarded units)")
	}
	for _, u := range units {
		line, err := v.unitLine(u)
		if err != nil {
			return err
		}
		p("%s", line)
	}

	for _, t := range open {
		ps := t.PendingSync
		if ps == nil {
			continue
		}
		left := len(ps.Conflicts)
		if pathExists(ps.Worktree) {
			paths, _ := v.Git(ps.Worktree).Unmerged()
			left = len(paths)
		}
		todo := fmt.Sprintf("all conflicts resolved in %s — verify, then", ps.Worktree)
		if left > 0 {
			todo = fmt.Sprintf("%d conflict(s) left — resolve in %s, then", left, ps.Worktree)
		}
		p("\nPaused     : upstream sync of %s: %s `%s sync --continue` (or `--abort`)", t.Branch, todo, v.Prog)
	}
	if r := st.PendingReplay; r != nil {
		p("\nPaused     : replay of %s — resolve in %s, then `%s restack --continue` (or `--abort`)", r.Train, r.Worktree, v.Prog)
	}
	v.overrideLines(&b)

	if wts := v.untracked(); len(wts) > 0 {
		p("\nUnmanaged worktrees in %s (%d):", v.WorktreeBase, len(wts))
		for _, wt := range wts {
			name := filepath.Base(wt)
			if !pathExists(filepath.Join(wt, ".git")) {
				p("  ! %-22s (stale non-git directory — remove or inspect)", name)
				continue
			}
			br, _ := v.Git(wt).Run("rev-parse", "--abbrev-ref", "HEAD")
			if br = strings.TrimSpace(br); br == "" {
				br = "?"
			}
			p("  ? %-22s branch=%s  (adopt via `%s adopt %s`)", name, br, v.Prog, name)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func (v *StatusView) trainLines(b *strings.Builder, t *state.Train, sess string) error {
	st := v.State
	active := st.ActiveTrain
	marker := "  "
	switch {
	case t.Branch == sess && t.Branch == active:
		marker = "*@"
	case t.Branch == sess:
		marker = " @"
	case t.Branch == active:
		marker = " *"
	}
	tip := "missing"
	g := v.Git(v.Main)
	full, err := g.RevParse(t.Branch)
	tree := ""
	if err == nil {
		tip = shortSHA(full)
		tree, _ = g.Tree(full)
	} else {
		full = ""
	}
	chk := "-"
	if full != "" && t.CheckBoundTo(tree, full) {
		chk = "PASS"
	}
	// Bound by the head's tree, as the gates bind it; open blockers decide,
	// as for L1: a BLOCK without one passes (`status --json` carries the
	// same answer as coupling.result).
	coup := "-"
	switch v.l2(t) {
	case model.PASS:
		coup = "PASS"
	case model.FAIL:
		coup = "BLOCK"
	}
	stack := fmt.Sprintf(" [base %s]", t.Base)
	if t.ParentTrain != "" {
		stack = fmt.Sprintf(" [stacked on %s, target %s]", t.ParentTrain, t.Base)
	}
	extra := ""
	if t.PR.Number != 0 {
		extra = fmt.Sprintf(" PR=#%d", t.PR.Number)
	}
	if p := t.Squash; p != nil {
		done := 0
		for done < len(p.Steps) && p.Steps[done].Merged != "" {
			done++
		}
		extra += fmt.Sprintf(" squash=%d/%d", done, len(p.Steps))
		if done < len(p.Steps) {
			extra += fmt.Sprintf(" next #%d", p.Steps[done].Number)
			if p.Steps[done].Queued {
				extra += " queued"
			}
		}
	}
	if t.Sync != nil {
		extra += " sync=" + shortSHA(t.Sync.VendorSHA)
	} else if t.PendingSync != nil {
		extra += " sync=OPEN"
	}
	stale, err := v.staleReason(t)
	if err != nil {
		return err
	}
	if stale != "" {
		extra += fmt.Sprintf(" STALE (%s; replayed before its next check)", stale)
	}
	phase := t.Status
	if t.Sealed() && t.Status == state.TrainAssembling {
		phase = "sealed"
	}
	if t.Sealed() && phase != "sealed" {
		extra += " sealed"
	}
	if t.Sealed() && (t.SealReason == "schedule" || t.SealReason == "capacity") {
		extra += fmt.Sprintf(" (%s)", t.SealReason)
	}
	if !t.Closed() && !t.Sealed() {
		if sealAt, ok := t.SealTime(); ok {
			if !v.Now.Before(sealAt) {
				extra += fmt.Sprintf(" DUE(%s)", sealAt.Local().Format("15:04"))
			} else {
				extra += fmt.Sprintf(" closes=%s(%s)", sealAt.Local().Format("15:04"), formatShortDur(sealAt.Sub(v.Now)))
			}
		}
	}
	fmt.Fprintf(b, " %s %-28s %-11s tip=%s units=%d check=%s L2=%s%s%s\n", marker, t.Branch, phase, tip, len(t.Units), chk, coup, stack, extra)
	for i, e := range t.Units {
		shas := make([]string, len(e.TrainSHAs))
		for j, s := range e.TrainSHAs {
			shas[j] = shortSHA(s)
		}
		fix := ""
		if e.Fix {
			fix = " (fix)"
		}
		fmt.Fprintf(b, "      %d. %-22s [%s] %s%s%s\n", i+1, e.Name, strings.Join(shas, ","), e.Summary, fix, originTag(st.Units[e.Name], v.Me))
	}
	return nil
}

// staleReason explains why a parent changed; a Go-managed train
// also shows the reason a rule recorded.
func (v *StatusView) staleReason(t *state.Train) (string, error) {
	parent := t.ParentTrain
	if parent == "" || t.Status == state.TrainLanded {
		return "", nil
	}
	if pt := v.State.Trains[parent]; pt != nil && pt.Status == state.TrainLanded {
		return parent + " landed", nil
	}
	if !v.refExists(parent) {
		return t.StaleReason, nil
	}
	tip, err := v.resolveSHA(v.Main, parent)
	if err != nil {
		return "", err
	}
	if tip == t.BaseSHA {
		return t.StaleReason, nil
	}
	if ok, err := v.Git(v.Main).IsAncestor(t.BaseSHA, tip); err == nil && ok {
		args := []string{"rev-list", "--count", t.BaseSHA + ".." + tip}
		n, err := v.Git(v.Main).Out(args...)
		if err != nil {
			return "", gitErr(v.Main, args, err)
		}
		return fmt.Sprintf("%s commit(s) behind %s", strings.TrimSpace(n), parent), nil
	}
	return parent + " was rewritten", nil
}

// originTag summarizes other contacts and open notes.
func originTag(u *state.Unit, me string) string {
	if u == nil {
		return ""
	}
	tag := ""
	if others := contactsByAt(u, me, false); len(others) > 0 {
		tag = " <- " + others[len(others)-1]
	}
	if n := len(u.OpenNotes()); n == 1 {
		tag += " [1 note]"
	} else if n > 1 {
		tag += fmt.Sprintf(" [%d notes]", n)
	}
	return tag
}

// contactsByAt lists contact labels (except me) ordered by their last `at`,
// ties in key order's stable sort over a sorted-key dict.
func contactsByAt(u *state.Unit, me string, desc bool) []string {
	labels := make([]string, 0, len(u.Contacts))
	for l := range u.Contacts {
		if me == "" || l != me {
			labels = append(labels, l)
		}
	}
	sort.Strings(labels)
	sort.SliceStable(labels, func(i, j int) bool {
		a, b := u.Contacts[labels[i]].At, u.Contacts[labels[j]].At
		if desc {
			return a > b
		}
		return a < b
	})
	return labels
}

func (v *StatusView) unitLine(u *state.Unit) (string, error) {
	head, ahead := "", "?"
	if pathExists(u.Worktree) {
		var err error
		if head, err = v.resolveSHA(u.Worktree, "HEAD"); err != nil {
			return "", err
		}
		args := []string{"rev-list", "--count", u.ForkPoint + "..HEAD"}
		out, err := v.Git(u.Worktree).Out(args...)
		if err != nil {
			return "", gitErr(u.Worktree, args, err)
		}
		ahead = strings.TrimSpace(out)
	}
	chk := "-"
	if c := u.Check; c != nil {
		switch {
		case head != "" && c.SHA != head:
			chk = "STALE"
		case c.OK:
			chk = "PASS"
		default:
			chk = "FAIL"
		}
	}
	rev := "-"
	r := u.Review
	switch {
	case head != "" && (r == nil || r.SHA != head) && v.reviewInFlight(u, head):
		rev = "RUN"
	case r == nil:
	case head != "" && r.SHA != head:
		rev = "STALE"
	case r.Verdict != "":
		rev = strings.ToUpper(r.Verdict)
	}
	scopes := strings.Join(u.Scopes, ",")
	if scopes == "" {
		scopes = "-"
	}
	moved := map[string]bool{}
	if u.Status == state.UnitOpen {
		for _, d := range sortedKeys(u.DepHeads) {
			at := u.DepHeads[d]
			tip, err := v.unitTip(d)
			if err != nil {
				return "", err
			}
			if tip == "" {
				tip = at
			}
			moved[d] = tip != at
		}
	}
	deps := ""
	if len(u.DependsOn) > 0 {
		names := make([]string, len(u.DependsOn))
		for i, d := range u.DependsOn {
			names[i] = d
			if moved[d] {
				names[i] += "(moved)"
			}
		}
		deps = " built-on=" + strings.Join(names, ",")
	}
	return fmt.Sprintf("  - %-22s %-7s head=%s ahead=%-2s check=%-5s L1=%-5s scopes=%s%s%s",
		u.Name, u.Status, shortSHA(head), ahead, chk, rev, scopes, deps, originTag(u, v.Me)), nil
}

// reviewInFlight: a background
// review of sha started less than 30 minutes ago whose process is alive.
func (v *StatusView) reviewInFlight(u *state.Unit, sha string) bool {
	job := u.ReviewRunning
	if job == nil || (sha != "" && job.SHA != sha) {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, job.At)
	if err != nil || v.Now.Sub(at) >= reviewRunningMax {
		return false
	}
	return pidAlive(job.PID)
}

// pidAlive tests process existence: kill(pid, 0) succeeds or fails with
// anything but "no such process".
func pidAlive(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// unitTip: the head of a unit's own
// commits, "" when unknown.
func (v *StatusView) unitTip(name string) (string, error) {
	u := v.State.Units[name]
	if u == nil {
		return "", nil
	}
	if (u.Status == state.UnitOpen || u.Status == state.UnitEvicted) && pathExists(u.Worktree) {
		return v.resolveSHA(u.Worktree, "HEAD")
	}
	ref := "refs/train/units/" + name
	if v.refExists(ref) {
		return v.resolveSHA(v.Main, ref)
	}
	for _, tn := range v.State.TrainNames() {
		for _, e := range v.State.Trains[tn].Units {
			if e.Name == name && v.refExists(e.SourceHead) {
				return e.SourceHead, nil
			}
		}
	}
	return "", nil
}

// overrideLines lists overrides on trains and units that have not landed
// including overrides that let a unit proceed despite a failed check.
func (v *StatusView) overrideLines(b *strings.Builder) {
	st := v.State
	var lines []string
	for _, o := range st.Overrides {
		switch o.Subject.Kind {
		case model.KindTrain, model.KindContract:
			if t := st.Train(o.Subject.Name); t != nil && t.Closed() {
				continue
			}
		case model.KindUnit:
			if u := st.Units[o.Subject.Name]; u != nil && u.Closed() {
				continue
			}
		}
		content := ""
		if o.Content != "" {
			content = " @ " + shortSHA(o.Content)
		}
		lines = append(lines, fmt.Sprintf("  ! %s %s%s %s by %s at %s: %s", o.Gate, o.Subject, content, o.Result, o.Actor, model.PyTime(o.At), o.Reason))
	}
	if len(lines) == 0 {
		return
	}
	b.WriteString("\nOverrides  :\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
}
