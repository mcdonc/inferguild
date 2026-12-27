package ledger_test

import (
	"context"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/reliability"
)

var _ reliability.Store = (*ledger.Store)(nil)

func TestReliabilityBucketsRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := storePath(t)
	s, err := ledger.Open(ctx, path)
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
	if err := s.ReliabilitySave(ctx, b); err != nil {
		t.Fatalf("ReliabilitySave: %v", err)
	}

	b.Completed = 9
	if err := s.ReliabilitySave(ctx, b); err != nil {
		t.Fatalf("ReliabilitySave (upsert): %v", err)
	}

	got, err := s.ReliabilityLoad(ctx, b.Start.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ReliabilityLoad: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("loaded %d buckets, want 1", len(got))
	}
	if !sameBucket(got[0], b) {
		t.Errorf("loaded bucket = %+v, want %+v", got[0], b)
	}

	got, err = s.ReliabilityLoad(ctx, b.Start.Add(time.Hour))
	if err != nil {
		t.Fatalf("ReliabilityLoad (since): %v", err)
	}
	if len(got) != 0 {
		t.Errorf("loaded %d buckets past the bucket, want 0", len(got))
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s2, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	got, err = s2.ReliabilityLoad(ctx, b.Start.Add(-time.Hour))
	if err != nil {
		t.Fatalf("reload after reopen: %v", err)
	}
	if len(got) != 1 || !sameBucket(got[0], b) {
		t.Errorf("bucket did not survive the reopen: %+v", got)
	}
}

func TestReliabilityPrune(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 3 {
		b := reliability.Bucket{
			Node:  "n1",
			Start: base.Add(time.Duration(i) * time.Hour),
		}
		if err := s.ReliabilitySave(ctx, b); err != nil {
			t.Fatalf("ReliabilitySave #%d: %v", i, err)
		}
	}

	n, err := s.ReliabilityPruneBefore(ctx, base.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("ReliabilityPruneBefore: %v", err)
	}
	if n != 2 {
		t.Errorf("pruned %d buckets, want 2", n)
	}
	got, err := s.ReliabilityLoad(ctx, base)
	if err != nil {
		t.Fatalf("ReliabilityLoad: %v", err)
	}
	if len(got) != 1 || !got[0].Start.Equal(base.Add(2*time.Hour)) {
		t.Errorf("remaining buckets = %+v, want the 02:00 bucket alone", got)
	}

	n, err = s.ReliabilityPruneBefore(ctx, base.Add(10*time.Hour))
	if err != nil {
		t.Fatalf("ReliabilityPruneBefore (all): %v", err)
	}
	if n != 1 {
		t.Errorf("pruned %d buckets, want 1", n)
	}
}

func sameBucket(a, b reliability.Bucket) bool {
	return a.Node == b.Node && a.Start.Equal(b.Start) &&
		a.AdvertisedMs == b.AdvertisedMs &&
		a.OfferedMs == b.OfferedMs &&
		a.Completed == b.Completed &&
		a.Interrupted == b.Interrupted &&
		a.Transitions == b.Transitions
}
