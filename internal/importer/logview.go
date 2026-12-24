package importer

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nexu-io/gtrain/internal/model"
)

// Filter selects events for `log`. Zero fields select everything.
type Filter struct {
	Types []string  // exact type, or a domain: "review" matches review.*
	Units []string  // subject unit:<name>
	Train string    // subject train/contract <branch>, or a payload naming the train
	Actor string    // exact actor
	Since time.Time // at >= Since
	Until time.Time // at <= Until
	Limit int       // keep the last Limit matches (0: all)
}

// Select returns the matching events of a flattened log, in order.
func (f Filter) Select(events []model.Event) []model.Event {
	var out []model.Event
	for _, ev := range events {
		if f.match(ev) {
			out = append(out, ev)
		}
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[len(out)-f.Limit:]
	}
	return out
}

func (f Filter) match(ev model.Event) bool {
	if len(f.Types) > 0 {
		ok := false
		for _, t := range f.Types {
			t = strings.TrimSuffix(t, ".")
			ok = ok || ev.Type == t || strings.HasPrefix(ev.Type, t+".")
		}
		if !ok {
			return false
		}
	}
	if len(f.Units) > 0 {
		ok := false
		for _, u := range f.Units {
			ok = ok || (ev.Subject.Kind == model.KindUnit && ev.Subject.Name == u)
		}
		if !ok {
			return false
		}
	}
	if f.Train != "" && !f.matchTrain(ev) {
		return false
	}
	if f.Actor != "" && ev.Actor != f.Actor {
		return false
	}
	if !f.Since.IsZero() || !f.Until.IsZero() {
		at, err := time.Parse(time.RFC3339Nano, ev.At)
		if err != nil || (!f.Since.IsZero() && at.Before(f.Since)) || (!f.Until.IsZero() && at.After(f.Until)) {
			return false
		}
	}
	return true
}

func (f Filter) matchTrain(ev model.Event) bool {
	want := []string{f.Train, "train/" + f.Train}
	if ev.Subject.Kind == model.KindTrain || ev.Subject.Kind == model.KindContract {
		return ev.Subject.Name == want[0] || ev.Subject.Name == want[1]
	}
	var p struct {
		Train string `json:"train"`
	}
	if json.Unmarshal(ev.Data, &p) == nil && p.Train != "" {
		return p.Train == want[0] || p.Train == want[1]
	}
	return false
}

// ParseTime reads a --since/--until value: RFC 3339, or a date (UTC).
func ParseTime(s string, endOfDay bool) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid time %q (use RFC 3339 or YYYY-MM-DD)", s)
	}
	if endOfDay {
		t = t.Add(24*time.Hour - time.Nanosecond)
	}
	return t, nil
}

// summaryKeys are the payload fields a log line shows, in this order.
var summaryKeys = []string{
	"kind", "name", "level", "verdict", "ok", "result", "gate", "round", "sha", "reviewed_sha", "head",
	"train", "entry.review_rounds", "entry.fix", "reviewer", "p", "where", "class", "resolution",
	"number", "state", "style", "note_id", "budget", "used", "limit", "reason", "title", "summary", "text",
	"report_path", "log_path", "records", "history",
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// Line renders one event as a log line: seq, time, actor, type, subject and
// the payload fields that say what happened.
func Line(ev model.Event) string {
	var data map[string]any
	_ = json.Unmarshal(ev.Data, &data)
	var parts []string
	for _, key := range summaryKeys {
		v, ok := lookup(data, key)
		if !ok {
			continue
		}
		s := ""
		switch x := v.(type) {
		case string:
			if x == "" {
				continue
			}
			s = x
			if fullSHA.MatchString(s) {
				s = s[:10]
			}
			if strings.HasSuffix(key, "_path") {
				s = filepath.Base(s)
			}
			s = truncRunes(strings.Join(strings.Fields(s), " "), 100)
			if strings.ContainsAny(s, " =") {
				s = strconv.Quote(s)
			}
		case bool:
			s = strconv.FormatBool(x)
		case float64:
			if x == 0 {
				continue
			}
			s = strconv.FormatFloat(x, 'f', -1, 64)
		default:
			continue
		}
		parts = append(parts, key+"="+s)
	}
	line := fmt.Sprintf("%6d %s %s %s %s", ev.Seq, model.PyTime(ev.At), ev.Actor, ev.Type, ev.Subject)
	if len(parts) > 0 {
		line += " " + strings.Join(parts, " ")
	}
	return line
}

func lookup(data map[string]any, key string) (any, bool) {
	head, rest, nested := strings.Cut(key, ".")
	v, ok := data[head]
	if !ok || !nested {
		return v, ok
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	return lookup(m, rest)
}
