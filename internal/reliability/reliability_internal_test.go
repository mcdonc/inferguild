package reliability

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/testutil"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeStore is the tracker's persistence seam in memory. fails
// makes the next n saves fail, so the dirty-retry path has a test.
// failLoad makes the window load error, so the refusal-to-persist
// path has a test. failPrune makes the prune fail, so the
// prune-retry path has a test.
type fakeStore struct {
	mu        sync.Mutex
	rows      map[bucketKey]Bucket
	fails     int
	failLoad  bool
	failPrune bool
	pruned    []time.Time
}

func newFakeStore() *fakeStore {
	return &fakeStore{rows: make(map[bucketKey]Bucket)}
}

func (s *fakeStore) ReliabilityLoad(
	_ context.Context, since time.Time,
) ([]Bucket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failLoad {
		return nil, errFakeLoad
	}
	var out []Bucket
	for _, b := range s.rows {
		if !b.Start.Before(since) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (s *fakeStore) ReliabilitySave(_ context.Context, b Bucket) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fails > 0 {
		s.fails--
		return errFakeSave
	}
	s.rows[keyOf(b.Node, b.Start)] = b
	return nil
}

func (s *fakeStore) ReliabilityPruneBefore(
	_ context.Context, t time.Time,
) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failPrune {
		return 0, errFakePrune
	}
	s.pruned = append(s.pruned, t)
	var n int64
	for k, b := range s.rows {
		if b.Start.Before(t) {
			delete(s.rows, k)
			n++
		}
	}
	return n, nil
}

func (s *fakeStore) row(t *testing.T, node string, at time.Time) Bucket {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[keyOf(node, at.Truncate(BucketSize))]
}

func (s *fakeStore) count(t *testing.T) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}

func (s *fakeStore) pruneCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pruned)
}

var errFakeSave = &fakeSaveError{}

type fakeSaveError struct{}

func (*fakeSaveError) Error() string { return "fake save failure" }

var errFakeLoad = &fakeLoadError{}

type fakeLoadError struct{}

func (*fakeLoadError) Error() string { return "fake load failure" }

var errFakePrune = &fakePruneError{}

type fakePruneError struct{}

func (*fakePruneError) Error() string { return "fake prune failure" }

func base() time.Time {
	return time.Date(2026, 1, 1, 10, 30, 0, 0, time.UTC)
}

func newTestTracker(t *testing.T, store Store) (*Tracker, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: base()}
	tr := New(Config{
		Store:      store,
		Now:        clock.Now,
		FlushEvery: -1,
	})
	tr.Start()
	return tr, clock
}

func TestEraBanksAdvertisedAndOffered(t *testing.T) {
	tr, clock := newTestTracker(t, nil)
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(90 * time.Second)
	tr.Advertised("n1", "paused")
	clock.Advance(60 * time.Second)
	tr.Disconnected("n1")

	tot := tr.Snapshot()["n1"]
	if tot.Node != "n1" {
		t.Fatalf("snapshot node = %q, want n1", tot.Node)
	}
	if tot.AdvertisedMs != 150_000 {
		t.Errorf("advertised = %dms, want 150000", tot.AdvertisedMs)
	}
	if tot.OfferedMs != 90_000 {
		t.Errorf("offered = %dms, want 90000 — the active era only",
			tot.OfferedMs)
	}
	if tot.Transitions != 2 {
		t.Errorf("transitions = %d, want 2 — flip + session end",
			tot.Transitions)
	}
}

func TestFirstAdIsNotChurn(t *testing.T) {
	tr, clock := newTestTracker(t, nil)
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(300 * time.Second)
	tr.Disconnected("n1")

	tot := tr.Snapshot()["n1"]
	if tot.Transitions != 1 {
		t.Errorf("transitions = %d, want 1 — the end, not the opening",
			tot.Transitions)
	}
	if tot.AdvertisedMs != 300_000 || tot.OfferedMs != 300_000 {
		t.Errorf("advertised/offered = %d/%dms, want 300000/300000",
			tot.AdvertisedMs, tot.OfferedMs)
	}
}

func TestReconnectChurn(t *testing.T) {
	tr, clock := newTestTracker(t, nil)
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(60 * time.Second)
	tr.Disconnected("n1")
	tr.Advertised("n1", "active")
	clock.Advance(60 * time.Second)
	tr.Disconnected("n1")

	tot := tr.Snapshot()["n1"]
	if tot.Transitions != 2 {
		t.Errorf("transitions = %d, want 2", tot.Transitions)
	}
	if tot.AdvertisedMs != 120_000 {
		t.Errorf("advertised = %dms, want 120000", tot.AdvertisedMs)
	}
}

func TestBucketSplit(t *testing.T) {
	store := newFakeStore()
	tr, clock := newTestTracker(t, store)
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(75 * time.Minute)
	tr.Disconnected("n1")

	hour10 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	hour11 := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)
	tr.Flush()

	b10 := store.row(t, "n1", hour10)
	if b10.AdvertisedMs != 30*60_000 || b10.OfferedMs != 30*60_000 {
		t.Errorf("10:00 bucket = %d/%dms, want 1800000/1800000",
			b10.AdvertisedMs, b10.OfferedMs)
	}
	b11 := store.row(t, "n1", hour11)
	if b11.AdvertisedMs != 45*60_000 || b11.OfferedMs != 45*60_000 {
		t.Errorf("11:00 bucket = %d/%dms, want 2700000/2700000",
			b11.AdvertisedMs, b11.OfferedMs)
	}
}

func TestMidEraFlushNoDoubleCount(t *testing.T) {
	tr, clock := newTestTracker(t, nil)
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(60 * time.Second)
	tr.Flush()
	clock.Advance(30 * time.Second)
	tr.Flush()
	clock.Advance(60 * time.Second)
	tr.Disconnected("n1")

	tot := tr.Snapshot()["n1"]
	if tot.AdvertisedMs != 150_000 {
		t.Errorf("advertised = %dms, want 150000 — no double-count",
			tot.AdvertisedMs)
	}
}

func TestCountersLandInCurrentBucket(t *testing.T) {
	tr, clock := newTestTracker(t, nil)
	defer tr.Close()

	tr.Served("n1")
	tr.Served("n1")
	tr.Interrupted("n1", 3)
	clock.Advance(time.Hour)
	tr.Served("n2")
	tr.Interrupted("n2", 0)

	tot1 := tr.Snapshot()["n1"]
	if tot1.Completed != 2 || tot1.Interrupted != 3 {
		t.Errorf("n1 = %d completed / %d interrupted, want 2/3",
			tot1.Completed, tot1.Interrupted)
	}
	tot2 := tr.Snapshot()["n2"]
	if tot2.Completed != 1 || tot2.Interrupted != 0 {
		t.Errorf("n2 = %d completed / %d interrupted, want 1/0",
			tot2.Completed, tot2.Interrupted)
	}
}

// TestStoreRoundTrip pins the restart: the first tracker's window
// saves through the store, the second tracker loads it, and the
// measure survives the process.
func TestStoreRoundTrip(t *testing.T) {
	store := newFakeStore()

	first, clock := newTestTracker(t, store)
	first.Advertised("n1", "active")
	clock.Advance(10 * time.Minute)
	first.Advertised("n1", "paused")
	first.Served("n1")
	first.Interrupted("n1", 2)
	first.Flush()
	first.Close()

	second := New(Config{
		Store:      store,
		Now:        clock.Now,
		FlushEvery: -1,
	})
	second.Start()
	defer second.Close()

	tot := second.Snapshot()["n1"]
	if tot.AdvertisedMs != 600_000 || tot.OfferedMs != 600_000 {
		t.Errorf("reloaded advertised/offered = %d/%dms, want 600000/600000",
			tot.AdvertisedMs, tot.OfferedMs)
	}
	if tot.Completed != 1 || tot.Interrupted != 2 || tot.Transitions != 1 {
		t.Errorf("reloaded counters = %d/%d/%d, want 1/2/1",
			tot.Completed, tot.Interrupted, tot.Transitions)
	}
}

func TestWindowFade(t *testing.T) {
	store := newFakeStore()
	clock := &fakeClock{t: base()}
	tr := New(Config{
		Store:      store,
		Now:        clock.Now,
		Window:     2 * time.Hour,
		BucketSize: time.Hour,
		FlushEvery: -1,
	})
	tr.Start()
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(15 * time.Minute)
	tr.Disconnected("n1")
	tr.Flush()
	if store.count(t) != 1 {
		t.Fatalf("store rows after first flush = %d, want 1", store.count(t))
	}

	clock.Advance(48 * time.Hour)
	tr.Advertised("n2", "active")
	clock.Advance(10 * time.Minute)
	tr.Disconnected("n2")
	tr.Flush()

	if _, ok := tr.Snapshot()["n1"]; ok {
		t.Error("aged-out node n1 still in the snapshot")
	}
	if store.count(t) != 1 {
		t.Errorf("store rows after prune = %d, want 1 — aged bucket gone",
			store.count(t))
	}
	if len(store.pruned) == 0 {
		t.Error("the store's prune never ran")
	}
}

func TestSaveFailureStaysDirty(t *testing.T) {
	store := newFakeStore()
	store.fails = 1
	tr, clock := newTestTracker(t, store)
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(60 * time.Second)
	tr.Disconnected("n1")
	tr.Flush()
	if store.count(t) != 0 {
		t.Fatalf("store rows after failed save = %d, want 0", store.count(t))
	}

	tr.Flush()
	if store.count(t) != 1 {
		t.Errorf("store rows after retry = %d, want 1", store.count(t))
	}
}

func TestPruneRetry(t *testing.T) {
	store := newFakeStore()
	tr, _ := newTestTracker(t, store)
	defer tr.Close()

	store.failPrune = true
	tr.Advertised("n1", "active")
	tr.Flush()

	if store.pruneCount() != 0 {
		t.Fatalf("prunes recorded after a failed prune = %d, want 0",
			store.pruneCount())
	}

	store.failPrune = false
	tr.Flush()

	if store.pruneCount() != 1 {
		t.Errorf("prunes recorded after the retry = %d, want 1",
			store.pruneCount())
	}
}

func TestFlushLoopBanksWithoutHandDriving(t *testing.T) {
	store := newFakeStore()
	clock := &fakeClock{t: base()}
	tr := New(Config{
		Store:      store,
		Now:        clock.Now,
		FlushEvery: 5 * time.Millisecond,
	})
	tr.Start()

	tr.Advertised("n1", "active")
	testutil.Poll(t, "the flush loop to bank the open era", 2*time.Second,
		func() bool {
			clock.Advance(10 * time.Millisecond)
			return store.count(t) > 0
		})
	tr.Close()

	if store.count(t) == 0 {
		t.Fatal("the flush loop never banked the open era")
	}
	tot := tr.Snapshot()["n1"]
	if tot.AdvertisedMs <= 0 {
		t.Errorf("advertised = %dms, want more than 0", tot.AdvertisedMs)
	}
}

// TestConcurrentFeeds is the race harness: feeds from many
// goroutines beside a flush loop, under -race. The assertions are
// the smoke — a clean run is the point.
func TestConcurrentFeeds(t *testing.T) {
	store := newFakeStore()
	clock := &fakeClock{t: base()}
	tr := New(Config{
		Store:      store,
		Now:        clock.Now,
		FlushEvery: time.Millisecond,
	})
	tr.Start()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := "n" + string(rune('a'+i))
			for j := range 200 {
				tr.Advertised(id, "active")
				tr.Served(id)
				if j%10 == 0 {
					tr.Interrupted(id, 1)
				}
				if j%50 == 0 {
					tr.Disconnected(id)
					tr.Advertised(id, "paused")
				}
			}
		}(i)
	}
	wg.Wait()
	tr.Close()

	totals := tr.Snapshot()
	if len(totals) != 8 {
		t.Errorf("snapshot has %d nodes, want 8", len(totals))
	}
}

// TestLoadFailureRefusesToPersist pins #270's review fix: when the
// window load errors, the run's history is partial, and persisting
// its buckets would overwrite the stored rows it failed to read. The
// run keeps measuring in memory; the store keeps what it had.
func TestLoadFailureRefusesToPersist(t *testing.T) {
	store := newFakeStore()
	store.failLoad = true
	hour := base().Truncate(BucketSize)

	store.rows[keyOf("n1", hour)] = Bucket{
		Node: "n1", Start: hour,
		AdvertisedMs: 111, OfferedMs: 222,
		Completed: 99, Interrupted: 7, Transitions: 3,
	}

	tr, clock := newTestTracker(t, store) // Start → the load fails
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(90 * time.Second)
	tr.Flush()

	got := store.row(t, "n1", base())
	if got.OfferedMs != 222 || got.Completed != 99 || got.Interrupted != 7 {
		t.Errorf("stored row was overwritten by a partial history: %+v", got)
	}

	if snap := tr.Snapshot(); snap["n1"].AdvertisedMs != 90_000 {
		t.Errorf("in-memory AdvertisedMs = %d, want 90000",
			snap["n1"].AdvertisedMs)
	}
	// The prune still runs under a load failure: it deletes only
	// aged-out rows the window has forgotten, never in-window data.
	if store.pruneCount() == 0 {
		t.Errorf("the store prune never ran under a load failure")
	}
}

func TestStopCountingInterruptions(t *testing.T) {
	tr, clock := newTestTracker(t, nil)
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(60 * time.Second)
	tr.StopCountingInterruptions()

	tr.Interrupted("n1", 3)
	tr.Served("n1")
	tr.Disconnected("n1")

	snap := tr.Snapshot()
	tot := snap["n1"]
	if tot.Interrupted != 0 {
		t.Errorf("Interrupted = %d, want 0 — the shutdown gate did not hold",
			tot.Interrupted)
	}
	if tot.Completed != 1 {
		t.Errorf("Completed = %d, want 1 — Served should not be gated",
			tot.Completed)
	}
	if tot.Transitions != 1 {
		t.Errorf("Transitions = %d, want 1 — Disconnected should still churn",
			tot.Transitions)
	}
	if tot.AdvertisedMs != 60_000 {
		t.Errorf("AdvertisedMs = %d, want 60000 — Disconnected should still bank",
			tot.AdvertisedMs)
	}
}

// TestStartTwiceLoadsOnce pins the idempotence: a second Start
// returns without re-loading the window from the store.
func TestStartTwiceLoadsOnce(t *testing.T) {
	store := newFakeStore()
	clock := &fakeClock{t: base()}
	tr := New(Config{
		Store:      store,
		Now:        clock.Now,
		Window:     2 * time.Hour,
		BucketSize: time.Hour,
		FlushEvery: -1,
	})
	tr.Start()
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(10 * time.Minute)
	tr.Disconnected("n1")
	tr.Flush()
	if store.count(t) != 1 {
		t.Fatalf("store rows = %d, want 1", store.count(t))
	}

	tr.Start()
	if got := len(tr.Snapshot()); got != 1 {
		t.Fatalf("snapshot after re-start = %d nodes, want 1", got)
	}
}

// TestSnapshotSkipsAgedBucketsInMemory pins the read's own window:
// a bucket the flush has not pruned yet is already invisible.
func TestSnapshotSkipsAgedBucketsInMemory(t *testing.T) {
	clock := &fakeClock{t: base()}
	tr := New(Config{
		Now:        clock.Now,
		Window:     2 * time.Hour,
		BucketSize: time.Hour,
		FlushEvery: -1,
	})
	tr.Start()
	defer tr.Close()

	tr.Advertised("n1", "active")
	clock.Advance(10 * time.Minute)
	tr.Disconnected("n1")
	clock.Advance(48 * time.Hour)
	tr.Advertised("n2", "active")
	clock.Advance(10 * time.Minute)
	tr.Disconnected("n2")

	snap := tr.Snapshot()
	if _, ok := snap["n1"]; ok {
		t.Error("the aged bucket is still in the snapshot")
	}
	if _, ok := snap["n2"]; !ok {
		t.Error("the current bucket is missing from the snapshot")
	}
}
