package upstream

import (
	"errors"
	"testing"
	"time"

	"github.com/nexu-io/gtrain/internal/policy"
)

func TestResolve(t *testing.T) {
	pol := policy.Upstream{SyncCmd: "tools/sync --commit abc", Timeout: policy.Duration(10 * time.Minute)}
	for _, tc := range []struct {
		name string
		pol  policy.Upstream
		o    Override
		want Sync
		err  error
	}{
		{"policy", pol, Override{}, Sync{Cmd: "tools/sync --commit abc", Timeout: 10 * time.Minute, Source: SourcePolicy}, nil},
		{"--cmd wins over policy", pol, Override{Cmd: "make sync"}, Sync{Cmd: "make sync", Timeout: 10 * time.Minute, Source: SourceFlag}, nil},
		{"--ref wins over --cmd", pol, Override{Ref: "upstream/main", Cmd: "make sync"},
			Sync{Cmd: "git merge --no-ff --no-commit upstream/main", Timeout: 10 * time.Minute, Source: SourceFlag}, nil},
		{"--ref is quoted", pol, Override{Ref: "it's"}, Sync{Cmd: `git merge --no-ff --no-commit 'it'"'"'s'`, Timeout: 10 * time.Minute, Source: SourceFlag}, nil},
		{"--timeout", pol, Override{Timeout: time.Minute}, Sync{Cmd: "tools/sync --commit abc", Timeout: time.Minute, Source: SourcePolicy}, nil},
		{"nothing configured", policy.Upstream{SyncCmd: "  "}, Override{}, Sync{}, ErrNotConfigured},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Resolve(tc.pol, tc.o)
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Fatalf("Resolve = %+v, %v; want %+v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{"": "''", "origin/main": "origin/main", "a b": "'a b'", "$(x)": "'$(x)'"} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
