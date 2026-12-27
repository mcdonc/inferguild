package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// EventPlausibility is the member event a flagged job leaves for
// the node operator (#336): the measured delivery rate exceeded
// the model's band ceiling. The credit is not denied — the spend
// posted as earned — so the event is a conversation, not a
// verdict. The operator checks the node's config, and the founder
// reviews flagged jobs and reverses a real problem by hand.
const EventPlausibility = "plausibility"

// EventReversal is the member event a manual reversal leaves for the
// node operator (#339): the founder reversed the credit the flagged
// job earned, and the groats went back to the requester. It closes
// the conversation EventPlausibility opened — the operator hears
// what became of the job they were notified about.
const EventReversal = "reversal"

// AddMemberEvent appends one visible member event. member_events
// is append-only and the tab renders whatever kinds it carries, so
// a writer only supplies the member, the kind, and the detail. The
// relay uses this to surface a flagged job to the node operator.
func (s *Store) AddMemberEvent(
	ctx context.Context, member, kind, detail string,
) error {
	if member == "" || kind == "" {
		return fmt.Errorf("ledger: a member event needs a member and a kind")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	params := queries.InsertMemberEventParams{
		Ts:     formatTS(time.Now()),
		Member: member,
		Kind:   kind,
		Detail: detail,
	}
	if _, err := s.q.InsertMemberEvent(ctx, params); err != nil {
		return fmt.Errorf("ledger: member event for %s: %w", member, err)
	}
	return nil
}
