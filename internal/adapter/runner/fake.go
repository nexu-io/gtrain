package runner

import (
	"context"
	"os"
	"sync"
)

// Fake answers sessions from a function. stable contract, additive changes
// by any unit.
type Fake struct {
	mu       sync.Mutex
	Requests []Request
	// Respond returns the result for a request; nil answers an empty PASS
	// report with exit 0.
	Respond func(Request) (Result, error)
}

func (f *Fake) Run(ctx context.Context, req Request) (Result, error) {
	f.mu.Lock()
	f.Requests = append(f.Requests, req)
	f.mu.Unlock()
	res := Result{Label: req.Backend.Label(), Report: "Review completed\nVERDICT: PASS\n", Log: req.LogPath}
	var err error
	if f.Respond != nil {
		res, err = f.Respond(req)
	}
	if err == nil && req.ReportPath != "" && res.Report != "" {
		err = os.WriteFile(req.ReportPath, []byte(res.Report), 0o644)
	}
	return res, err
}
