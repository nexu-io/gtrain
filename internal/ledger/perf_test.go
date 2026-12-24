package ledger

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nexu-io/gtrain/internal/model"
	"github.com/nexu-io/gtrain/internal/state"
)

// A fresh Ledger for every write models separate short-lived CLI invocations.
// Repeated updates retain a bounded projection as the event history grows.
func BenchmarkWriteWithHistory(b *testing.B) {
	for _, op := range []string{"append", "update"} {
		b.Run(op, func(b *testing.B) {
			dir := b.TempDir()
			l, _ := Open(dir)
			events := []model.Event{started("train/t")}
			reason := strings.Repeat("x", 2500)
			for range 3000 {
				ev := model.MustNew(model.TrainSubject("train/t"), model.TrainStale{Reason: reason})
				ev.Actor = agent
				events = append(events, ev)
			}
			if _, err := l.AppendAll(events, nil); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				l, _ := Open(dir)
				var err error
				if op == "append" {
					_, err = l.Append(unitCreated(fmt.Sprintf("u%d", i)), nil)
				} else {
					_, err = l.Update(func(s *state.State) (*model.Event, error) {
						ev := unitCreated(fmt.Sprintf("u%d", s.Seq))
						return &ev, nil
					}, nil)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
