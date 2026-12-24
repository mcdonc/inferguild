package ledger_test

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/reliability"
)

// The store satisfies the tracker's persistence seam (#270).
var _ reliability.Store = (*ledger.Store)(nil)

// TestReliabilityBucketsRoundTrip pins the tracker's storage duty:
// a bucket saves, reloads from the since bound, and survives the
// reopen. The upsert replaces the row whole — the tracker's
// in-memory totals are authoritative.
func TestReliabilityBucketsRoundTrip(t *testing.T) {
	path := storePath(t)
	s, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	b := reliability.Bucket{
		Node:         "n1",
		Start:        time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC),
		AdvertisedMs: 1800000,
		OfferedMs:    1800000,
		Completed:    3,
		Interrupted:  1,
		Transitions:  2,
	}
	if err := s.ReliabilitySave(b); err != nil {
		t.Fatalf("ReliabilitySave: %v", err)
	}
	// The second save replaces the row: the flush loop banks a
	// bucket's whole total, never a delta.
	b.Completed = 9
	if err := s.ReliabilitySave(b); err != nil {
		t.Fatalf("ReliabilitySave (upsert): %v", err)
	}

	got, err := s.ReliabilityLoad(b.Start.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ReliabilityLoad: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("loaded %d buckets, want 1", len(got))
	}
	if !sameBucket(got[0], b) {
		t.Errorf("loaded bucket = %+v, want %+v", got[0], b)
	}

	// The since bound excludes the bucket: the window's edge.
	got, err = s.ReliabilityLoad(b.Start.Add(time.Hour))
	if err != nil {
		t.Fatalf("ReliabilityLoad (since): %v", err)
	}
	if len(got) != 0 {
		t.Errorf("loaded %d buckets past the bucket, want 0", len(got))
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s2, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	got, err = s2.ReliabilityLoad(b.Start.Add(-time.Hour))
	if err != nil {
		t.Fatalf("reload after reopen: %v", err)
	}
	if len(got) != 1 || !sameBucket(got[0], b) {
		t.Errorf("bucket did not survive the reopen: %+v", got)
	}
}

// TestReliabilityPrune pins the window's fade at the store's end:
// the buckets before the cutoff leave, and the rest stay.
func TestReliabilityPrune(t *testing.T) {
	s := openStore(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 3 {
		b := reliability.Bucket{
			Node:  "n1",
			Start: base.Add(time.Duration(i) * time.Hour),
		}
		if err := s.ReliabilitySave(b); err != nil {
			t.Fatalf("ReliabilitySave #%d: %v", i, err)
		}
	}

	n, err := s.ReliabilityPruneBefore(base.Add(2 * time.Hour))
	if err != nil {
		t.Fatalf("ReliabilityPruneBefore: %v", err)
	}
	if n != 2 {
		t.Errorf("pruned %d buckets, want 2", n)
	}
	got, err := s.ReliabilityLoad(base)
	if err != nil {
		t.Fatalf("ReliabilityLoad: %v", err)
	}
	if len(got) != 1 || !got[0].Start.Equal(base.Add(2*time.Hour)) {
		t.Errorf("remaining buckets = %+v, want the 02:00 bucket alone", got)
	}

	n, err = s.ReliabilityPruneBefore(base.Add(10 * time.Hour))
	if err != nil {
		t.Fatalf("ReliabilityPruneBefore (all): %v", err)
	}
	if n != 1 {
		t.Errorf("pruned %d buckets, want 1", n)
	}
}

// sameBucket compares two buckets field by field; the instants are
// compared with Equal, so a UTC round-trip through the store's
// fixed-width shape compares clean.
func sameBucket(a, b reliability.Bucket) bool {
	return a.Node == b.Node && a.Start.Equal(b.Start) &&
		a.AdvertisedMs == b.AdvertisedMs &&
		a.OfferedMs == b.OfferedMs &&
		a.Completed == b.Completed &&
		a.Interrupted == b.Interrupted &&
		a.Transitions == b.Transitions
}
