package relay_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/testutil"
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
	var matched []ledger.Event
	testutil.Poll(
		t,
		fmt.Sprintf("member %s to get %d %q events", member, n, kind),
		2*time.Second,
		func() bool {
			events, err := s.Events(ctx, member)
			if err != nil {
				t.Fatalf("events for %s: %v", member, err)
			}
			matched = nil
			for _, e := range events {
				if e.Kind == kind {
					matched = append(matched, e)
				}
			}
			return len(matched) >= n
		},
	)
	return matched
}
