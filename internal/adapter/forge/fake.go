package forge

import (
	"context"
	"fmt"
	"sync"
)

// Fake is an in-memory forge for tests. stable contract, additive changes
// by any unit.
type Fake struct {
	mu        sync.Mutex
	R         Repo
	PRs       map[int]*PR
	Snapshots map[int]Snapshot
	Pushed    []PushRequest
	Merged    []MergeRequest
	Reruns    []string
	OnRerun   func(number int, headSHA string)
	Calls     []string
	// Err, when set, fails every call whose name it maps.
	Err  map[string]error
	next int
}

// NewFake returns an empty fake of the given kind.
func NewFake(kind Kind) *Fake {
	return &Fake{R: Repo{Kind: kind, Slug: "demo/sample", Remote: "origin"}, PRs: map[int]*PR{}, Snapshots: map[int]Snapshot{}, next: 1}
}

func (f *Fake) call(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, name)
	return f.Err[name]
}

func (f *Fake) Repo() Repo { return f.R }

func (f *Fake) ListOpen(ctx context.Context) ([]PR, error) {
	if err := f.call("list"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []PR
	for n := 1; n < f.next; n++ {
		if pr := f.PRs[n]; pr != nil {
			out = append(out, *pr)
		}
	}
	return out, nil
}

func (f *Fake) Push(ctx context.Context, req PushRequest) error {
	if err := f.call("push"); err != nil {
		return err
	}
	f.mu.Lock()
	f.Pushed = append(f.Pushed, req)
	f.mu.Unlock()
	return nil
}

func (f *Fake) Create(ctx context.Context, req CreateRequest) (PR, error) {
	if err := f.call("create"); err != nil {
		return PR{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	pr := &PR{Number: f.next, Title: req.Title, Head: req.Head, Base: req.Base, Draft: req.Draft,
		URL: fmt.Sprintf("https://forge.test/%s/pulls/%d", f.R.Slug, f.next)}
	f.PRs[pr.Number] = pr
	f.next++
	return *pr, nil
}

func (f *Fake) UpdateBody(ctx context.Context, number int, bodyFile string) error {
	return f.call("update")
}

func (f *Fake) Snapshot(ctx context.Context, number int) (Snapshot, error) {
	if err := f.call("snapshot"); err != nil {
		return Snapshot{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.Snapshots[number]
	if !ok {
		return Snapshot{}, fmt.Errorf("fake forge: no snapshot for #%d", number)
	}
	return s, nil
}

func (f *Fake) Ready(ctx context.Context, number int) error {
	if err := f.call("ready"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if pr := f.PRs[number]; pr != nil {
		pr.Draft = false
	}
	return nil
}

func (f *Fake) Merge(ctx context.Context, req MergeRequest) error {
	if err := f.call("merge"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Merged = append(f.Merged, req)
	delete(f.PRs, req.Number)
	return nil
}

func (f *Fake) RerunFailed(ctx context.Context, number int, headSHA string) (int, error) {
	if err := f.call("rerun"); err != nil {
		return 0, err
	}
	f.mu.Lock()
	f.Reruns = append(f.Reruns, fmt.Sprintf("#%d@%s", number, headSHA))
	hook := f.OnRerun
	f.mu.Unlock()
	if hook != nil {
		hook(number, headSHA)
	}
	return 1, nil
}
