package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
	"github.com/mcdonc/inferguild/internal/reliability"
)

// The commitment tracker's storage (#270): the node_reliability
// buckets — the capacity ad measured per node per hour, across
// restarts. *ledger.Store satisfies reliability.Store, the tracker's
// persistence seam. The table is operational state, not records: the
// tracker rewrites rows in place as eras bank, and the window's fade
// deletes the rows it has aged out. Nothing here answers an audit
// question — the journal and the immutable records do that.

// ReliabilityLoad returns every bucket opening at or after since —
// the tracker's window reload at Start. The bucket instant is the
// store's fixed-width UTC shape, so the load order is the window's
// own order.
func (s *Store) ReliabilityLoad(
	ctx context.Context, since time.Time,
) ([]reliability.Bucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListReliabilityBuckets(
		ctx, formatTS(since),
	)
	if err != nil {
		return nil, fmt.Errorf("ledger: reliability load: %w", err)
	}
	out := make([]reliability.Bucket, 0, len(rows))
	for _, r := range rows {
		at, err := parseTS(r.Bucket)
		if err != nil {
			return nil, fmt.Errorf(
				"ledger: reliability bucket %q: %w", r.Bucket, err,
			)
		}
		out = append(out, reliability.Bucket{
			Node:         r.Node,
			Start:        at,
			AdvertisedMs: r.AdvertisedMs,
			OfferedMs:    r.OfferedMs,
			Completed:    r.Completed,
			Interrupted:  r.Interrupted,
			Transitions:  r.Transitions,
		})
	}
	return out, nil
}

// ReliabilitySave upserts one bucket's totals — the tracker's
// in-memory totals are authoritative, and the row is replaced whole.
func (s *Store) ReliabilitySave(
	ctx context.Context,
	b reliability.Bucket,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.UpsertReliabilityBucket(ctx,
		queries.UpsertReliabilityBucketParams{
			Node:         b.Node,
			Bucket:       formatTS(b.Start),
			AdvertisedMs: b.AdvertisedMs,
			OfferedMs:    b.OfferedMs,
			Completed:    b.Completed,
			Interrupted:  b.Interrupted,
			Transitions:  b.Transitions,
		}); err != nil {
		return fmt.Errorf("ledger: reliability save %s: %w", b.Node, err)
	}
	return nil
}

// ReliabilityPruneBefore deletes every bucket opening before t and
// returns how many it removed — the window's fade at the store's
// end. Zero is a normal answer, the same as every other window read.
func (s *Store) ReliabilityPruneBefore(
	ctx context.Context, t time.Time,
) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.q.DeleteReliabilityBucketsBefore(
		ctx, formatTS(t),
	)
	if err != nil {
		return 0, fmt.Errorf("ledger: reliability prune: %w", err)
	}
	return n, nil
}
