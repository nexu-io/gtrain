package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nexu-io/gtrain/internal/policy"
	"github.com/nexu-io/gtrain/internal/proc"
)

var slugRe = regexp.MustCompile(`(?:[:/])([^/:]+/[^/]+?)(?:\.git)?$`)

// Route decides the forge for a remote URL, honouring
// policy forge.kind; env is used to ask `forge-helper` whether a GitHub slug is
// enrolled in Managed.
//
// Detection without forge.kind: a URL containing "forgejo" is Forgejo, one
// on github.com is Managed when `forge-helper repo list --enabled` lists the slug and
// GitHub otherwise, anything else is Unknown (push only). Configure private hosts in policy.
func Route(remote, url string, pol policy.Forge, env []string) (Repo, error) {
	url = strings.TrimSpace(url)
	repo := Repo{Kind: Unknown, Remote: remote, URL: url, Login: pol.Login, Host: pol.Host}
	if m := slugRe.FindStringSubmatch(url); m != nil {
		repo.Slug = m[1]
	}
	switch {
	case pol.Kind != "":
		repo.Kind = Kind(pol.Kind)
		if repo.Slug == "" {
			return repo, fmt.Errorf("forge.kind is %s but remote %s (%s) names no owner/repository", pol.Kind, remote, url)
		}
	case repo.Slug == "":
	case strings.Contains(url, "forgejo"):
		repo.Kind = Forgejo
	case strings.Contains(url, "github.com"):
		repo.Kind = GitHub
		if managedEnabled(env, pol.Timeout.D())[repo.Slug] {
			repo.Kind = Managed
		}
	}
	if repo.Host == "" {
		repo.Host = webOrigin(url)
	}
	return repo, nil
}

var webOriginRe = regexp.MustCompile(`^(https?)://([^/]+)`)

// webOrigin is the scheme://host of an http(s) remote URL (credentials
// dropped), or "".
func webOrigin(url string) string {
	m := webOriginRe.FindStringSubmatch(url)
	if m == nil {
		return ""
	}
	host := m[2]
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	return m[1] + "://" + host
}

var managedCache = struct {
	sync.Mutex
	byPath map[string]map[string]bool
}{byPath: map[string]map[string]bool{}}

// managedEnabled lists the repositories Managed governs (`forge-helper repo list
// --enabled`), once per process and PATH. No forge-helper: none.
func managedEnabled(env []string, timeout time.Duration) map[string]bool {
	path, _ := proc.Getenv(env, "PATH")
	managedCache.Lock()
	defer managedCache.Unlock()
	if set, ok := managedCache.byPath[path]; ok {
		return set
	}
	set := map[string]bool{}
	managedCache.byPath[path] = set
	if _, err := proc.LookPath("forge-helper", env); err != nil {
		return set
	}
	if timeout <= 0 {
		timeout = policy.DefaultForgeTimeout
	}
	run := execRun(env)
	ctx := context.Background()
	out, err := run(ctx, call{argv: []string{"forge-helper", "repo", "list", "--enabled", "--json"}, timeout: timeout, label: "forge-helper repo list"})
	if err == nil && strings.TrimSpace(out) != "" {
		for _, item := range jsonItems([]byte(out), "repositories") {
			if name := firstOf(item, "full_name", "repo", "nameWithOwner", "slug"); name != "" {
				set[name] = true
			}
		}
	}
	if len(set) == 0 {
		if out, err := run(ctx, call{argv: []string{"forge-helper", "repo", "list", "--enabled"}, timeout: timeout, label: "forge-helper repo list"}); err == nil {
			for _, line := range strings.Split(out, "\n") {
				if f := strings.Fields(line); len(f) > 0 && strings.Contains(f[0], "/") {
					set[f[0]] = true
				}
			}
		}
	}
	return set
}

// New returns the CLI-backed forge for repo; dir is the main checkout and
// env the process environment.
func New(repo Repo, pol policy.Forge, dir string, env []string) (Forge, error) {
	b := base{repo: repo, pol: pol, dir: dir, read: pol.Timeout.D(), mutate: pol.MutateTimeout.D(), run: execRun(env)}
	if b.read <= 0 {
		b.read = policy.DefaultForgeTimeout
	}
	if b.mutate <= 0 {
		b.mutate = policy.DefaultForgeMutateTimeout
	}
	switch repo.Kind {
	case Forgejo:
		return &forgejo{b}, nil
	case GitHub:
		return &github{b}, nil
	case Managed:
		return &managed{b}, nil
	case Unknown, "":
		b.repo.Kind = Unknown
		return &unknown{b}, nil
	}
	return nil, fmt.Errorf("unknown forge kind %q", repo.Kind)
}

// --- JSON helpers shared by the adapters --------------------------------

// jsonItems decodes a list of objects, or an object holding the list under
// one of keys.
func jsonItems(data []byte, keys ...string) []map[string]any {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		v = nil
		for _, k := range keys {
			if l, ok := m[k]; ok {
				v = l
				break
			}
		}
	}
	list, _ := v.([]any)
	var out []map[string]any
	for _, it := range list {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return fmt.Sprintf("%d", int64(x))
	}
	return ""
}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	}
	return true
}

func num(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 0
}

// mergeable renders the forge's mergeable field the way the snapshot keeps
// it: a JSON bool as "true"/"false", a string as given, null as "".
func mergeable(v any) string {
	switch x := v.(type) {
	case bool:
		if x {
			return "true"
		}
		return "false"
	case string:
		return x
	}
	return ""
}

// firstOf returns the first non-empty string among the keys of m.
func firstOf(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := str(m[k]); s != "" {
			return s
		}
	}
	return ""
}

// refOf reads a head/base reference given as a flat key (headRefName),
// {"ref": "name"} or "name".
func refOf(m map[string]any, flat, nested string) string {
	if s := str(m[flat]); s != "" {
		return s
	}
	switch x := m[nested].(type) {
	case map[string]any:
		return str(x["ref"])
	case string:
		return x
	}
	return ""
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// isBot reports whether a reviewer account is a bot: the forge says so
// (user type "Bot", is_bot) or the login carries GitHub's "[bot]" suffix.
func isBot(user map[string]any) bool {
	login := strings.ToLower(str(user["login"]))
	return strings.EqualFold(str(user["type"]), "bot") || truthy(user["is_bot"]) || strings.HasSuffix(login, "[bot]")
}

// automation reports whether a PR head is an automation branch (not a
// business PR).
func automation(head string, prefixes []string) bool {
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(head, p) {
			return true
		}
	}
	return false
}

// checkBucket maps a GitHub-style conclusion/state (upper case) to a bucket;
// Managed also spells them PASS and FAIL.
func checkBucket(conc string, managed bool) string {
	switch conc {
	case "SUCCESS", "NEUTRAL", "SKIPPED":
		return BucketPass
	case "FAILURE", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "ERROR", "STARTUP_FAILURE":
		return BucketFail
	}
	if managed {
		switch conc {
		case "PASS":
			return BucketPass
		case "FAIL":
			return BucketFail
		}
	}
	return BucketPending
}
