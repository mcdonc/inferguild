package relay_test

import (
	"context"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// waitMemberEvent polls the store for one member event of a kind.
// flagPlausibility writes the plausibility event after the spend
// entry lands, so a test waits for the event, not the entry.
func waitMemberEvent(t *testing.T, s *ledger.Store) ledger.Event {
	t.Helper()
	return waitMemberEventCount(t, s, "op", ledger.EventPlausibility, 1)[0]
}

// waitMemberEventCount polls the store until a member carries n
// events of one kind.
func waitMemberEventCount(
	t *testing.T, s *ledger.Store, member, kind string, n int,
) []ledger.Event {
	ctx := context.Background()
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		events, err := s.Events(ctx, member)
		if err != nil {
			t.Fatalf("events for %s: %v", member, err)
		}
		var matched []ledger.Event
		for _, e := range events {
			if e.Kind == kind {
				matched = append(matched, e)
			}
		}
		if len(matched) >= n {
			return matched
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("member %s never got %d %q events", member, n, kind)
	return nil
}
