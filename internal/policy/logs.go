package policy

import (
	"strings"
	"time"
)

// Logs and sinks sections.

// Logs: subprocess output under <state dir>/logs/go is pruned at `land`,
// keeping the last KeepTrains trains. events.jsonl and receipts are kept.
type Logs struct {
	KeepTrains int `yaml:"keep_trains" json:"keep_trains"`
}

// Sinks forward events to the outside; best-effort, never blocking.
type Sinks struct {
	File     *FileSink     `yaml:"file" json:"file,omitempty"`
	Notifier *NotifierSink `yaml:"notifier" json:"notifier,omitempty"`
}

// FileSink appends every event, one JSON line each, to Path (relative paths
// are relative to the state directory; "~/" is the home directory).
type FileSink struct {
	Path string `yaml:"path" json:"path"`
}

// NotifierSink posts notify-only comments on bound gtrain-notify requests.
type NotifierSink struct {
	Bind  map[string]string `yaml:"bind" json:"bind,omitempty"`   // unit or train → "<board>/<item-id>"
	Types []string          `yaml:"types" json:"types,omitempty"` // event types forwarded
	// Timeout bounds each `gtrain-notify` call of the detached forwarder; the
	// command itself never waits for gtrain-notify.
	Timeout Duration `yaml:"timeout" json:"timeout"`
}

// DefaultNotifierTypes are the event types forwarded when Types is empty
// (finding.raised only for blockers).
var DefaultNotifierTypes = []string{
	"review.finished", "finding.raised", "budget.exhausted", "override.recorded",
	"train.dispatched", "train.landed", "unit.dropped",
}

// DefaultNotifierTimeout bounds one gtrain-notify call.
const DefaultNotifierTimeout = 5 * time.Second

func (l *Logs) setDefaults() {
	if l.KeepTrains == 0 {
		l.KeepTrains = 5
	}
}

func (l *Logs) validate(pr *problems) {
	if l.KeepTrains < 0 {
		pr.add("logs.keep_trains", "must be positive")
	}
}

func (s *Sinks) setDefaults() {
	if s.Notifier != nil {
		if len(s.Notifier.Types) == 0 {
			s.Notifier.Types = append([]string(nil), DefaultNotifierTypes...)
		}
		if s.Notifier.Timeout == 0 {
			s.Notifier.Timeout = Duration(DefaultNotifierTimeout)
		}
	}
}

func (s *Sinks) validate(pr *problems) {
	if s.File != nil && s.File.Path == "" {
		pr.add("sinks.file", "path is required")
	}
	if notify := s.Notifier; notify != nil {
		for subject, ref := range notify.Bind {
			board, id, ok := strings.Cut(ref, "/")
			if subject == "" || !ok || board == "" || id == "" {
				pr.add("sinks.notifier.bind", "%q: want <unit or train>: <board>/<item-id>, got %q", subject, ref)
			}
		}
		if notify.Timeout < 0 {
			pr.add("sinks.notifier.timeout", "negative timeout")
		}
	}
}
