// Package reliability is the guildhall's commitment tracker (#270):
// the capacity ad is a commitment, and this package measures it.
//
// A node's capacity ad claims capacity the member's machine will
// serve. Taking the GPU back is legitimate — owner sovereignty is a
// tenet — so the tracker does not judge the take-back. It measures
// the overclaim: capacity advertised that was not really on offer.
// Users get caught out by capacity that disappears; the measure is
// how often a node's claim outlived the node.
//
// The measure, per node, over a rolling window:
//
//   - Advertised time: time the node's ad was up — connected with a
//     capacity advertisement, any state. The ad is the node's claim
//     of presence.
//   - Offered time: of the advertised time, time the ad said active
//     — the node was actually accepting and serving. A paused,
//     draining, or unhealthy ad is an honest withdrawal from the
//     claim, and the gap between the two is the overclaim: time the
//     ad claimed a node that was not there.
//   - Receipts and interruptions: the jobs the node completed
//     (stream.done) beside the in-flight jobs its own session end
//     cut. The interruption rate is the share of the node's
//     finished work its session ends cut.
//
// Ad churn rides along: every state flip and every session end
// counts a transition, so a node that flaps its advertisement reads
// high without ever being unreachable for long. #269 weighs these
// numbers for placement; this package produces them.
//
// The window is thirty days and the buckets are hours: a busy month
// fades with the window and no mark is permanent. The tracker is fed
// only by what the guildhall already observes — the hub's capacity
// ads and session ends, the relay's receipts and killed jobs — no
// new signaling. The buckets live in the ledger's
// node_reliability table (operational state, like the absence
// doorbell's memory): a restart reloads the window from the store,
// and the flush loop banks the open era's elapsed time as it goes.
// A crash therefore loses the time since the last flush and the gap
// from the crash to the node's next ad — eras live in memory, and a
// guildhall that is down observes nothing.
package reliability

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

const (
	// Window is the rolling window (#270): thirty days. A busy month
	// fades with the window; no permanent marks. The board's groats
	// window is ninety days (#267); the commitment's clock is its
	// own, because the measure answers "is this node on offer", and
	// a month of evidence is enough to answer it.
	Window = 30 * 24 * time.Hour

	// BucketSize is the accumulation granularity: one hour. The
	// window is hourly-granular — a bucket counts whole or not at
	// all, keyed by its opening instant — so the window's edge error
	// is one hour against a thirty-day measure.
	BucketSize = time.Hour

	// FlushEvery is how often the open era's elapsed time banks into
	// the store. A crash loses the open era's time since the last
	// flush, plus the counters banked after it.
	FlushEvery = time.Minute
)

// Bucket is one node's totals for one hour (#270) — the window's
// atomic unit and the store's row. Times are milliseconds, not
// seconds: the flush loop banks sub-second intervals, and seconds
// would truncate every flush and drift a month's totals by hours.
type Bucket struct {
	Node         string
	Start        time.Time // the bucket's opening instant
	AdvertisedMs int64     // ad-up time in the bucket
	OfferedMs    int64     // ad-said-active time in the bucket
	Completed    int64     // jobs the node finished (stream.done)
	Interrupted  int64     // in-flight jobs the node's session end cut
	Transitions  int64     // ad state flips and session ends (churn)
}

// Store is the tracker's persistence seam (#270): the window's
// buckets, saved and reloaded across restarts. *ledger.Store
// satisfies it; nil to the Tracker means memory-only — the measure
// runs, nothing survives the process. All methods must be safe for
// concurrent use.
type Store interface {
	// ReliabilityLoad returns every bucket opening at or after
	// since — the tracker's window reload at Start.
	ReliabilityLoad(since time.Time) ([]Bucket, error)
	// ReliabilitySave upserts one bucket's totals. The tracker's
	// in-memory totals are authoritative; a save replaces the row
	// whole.
	ReliabilitySave(b Bucket) error
	// ReliabilityPruneBefore deletes every bucket opening before t
	// and returns how many it removed — the window's fade at the
	// store's end.
	ReliabilityPruneBefore(t time.Time) (int64, error)
}

// Totals is one node's window sums (#270): the Snapshot's unit, and
// the shape #269's placement weighs. Uptime while advertised is
// OfferedMs over AdvertisedMs; the interruption rate is Interrupted
// over the sum of Completed and Interrupted.
type Totals struct {
	Node         string
	AdvertisedMs int64
	OfferedMs    int64
	Completed    int64
	Interrupted  int64
	Transitions  int64
}

// Config tunes a Tracker. Every timing is injectable so tests run
// in milliseconds instead of the window's thirty days. The zero
// value is completed by the package defaults in New.
type Config struct {
	// Store persists the window's buckets. nil: memory-only —
	// the measure runs, a restart starts it over.
	Store Store
	// Window is the rolling window; default Window (thirty days).
	Window time.Duration
	// BucketSize is the accumulation granularity; default
	// BucketSize (one hour).
	BucketSize time.Duration
	// FlushEvery is the flush loop's cadence; default FlushEvery
	// (one minute). Zero or negative: no loop — the caller drives
	// Flush by hand.
	FlushEvery time.Duration
	// Now is the clock; default time.Now. It must never run
	// backwards: an era's elapsed time is banked forward-only. It
	// must not call back into the tracker: Interrupted reads it
	// while holding the tracker's lock.
	Now func() time.Time
	// Log is the operator's log; default: discard.
	Log *slog.Logger
}

func (c *Config) setDefaults() {
	if c.Window <= 0 {
		c.Window = Window
	}
	if c.BucketSize <= 0 {
		c.BucketSize = BucketSize
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
}

// Tracker measures the commitment from the guildhall's own
// observations. Feed it with Advertised (the hub's capacity ads),
// Disconnected (the relay's session-end hook), Served and
// Interrupted (the relay's job paths); read the window with
// Snapshot. Start loads the persisted window and begins the flush
// loop; Close stops the loop and banks the last elapsed time.
//
// The feeds are called on the hub's session read goroutines and the
// relay's job paths: they take one mutex and never block on the
// store — a store write happens on the flush loop's goroutine, so a
// slow database never stalls a node's frames.
type Tracker struct {
	cfg   Config
	store Store // nil: memory-only
	log   *slog.Logger

	mu      sync.Mutex
	nodes   map[string]*era       // node id → the ad era in progress
	buckets map[bucketKey]*Bucket // (node, hour) → the banked totals
	dirty   map[bucketKey]bool    // buckets the flush loop must save
	loaded  bool
	started bool

	// loadFailed marks a window load that errored. The run then
	// refuses to persist its buckets: a partial history must never
	// overwrite the stored rows it failed to read. In-memory
	// measuring continues; nothing is written to the store.
	loadFailed bool

	// stopCountingInterruptions is set at shutdown. Session ends are
	// then the guildhall's, not the node's, so they are not counted
	// as interruptions (guildhall/shutdown.go). Disconnected still
	// banks elapsed time — the ad was up until the guildhall went
	// down.
	stopCountingInterruptions bool

	// lastPrune is the store prune's last run. The prune is throttled
	// to the bucket size: the DELETE scans the table, and the fade
	// only needs to keep up with the window, not with every flush.
	lastPrune time.Time

	// saveMu serializes store writes: the flush loop's saves and
	// Close's final flush never interleave, so an older snapshot
	// cannot land after a newer one.
	saveMu sync.Mutex

	// weights is the published placement read (#269, placement.go):
	// the window's per-node weights, recomputed by Flush and published
	// atomically so the dispatch path reads them lock-free instead of
	// scanning the window under mu. nil until the first publication.
	weights atomic.Pointer[map[string]float64]

	stopCh chan struct{}
	doneCh chan struct{} // closed when the flush loop exits

	closeOnce sync.Once
}

// era is one node's uninterrupted advertisement spell: the ad was
// up from start until the state flipped, the session ended, or the
// tracker closed. flushed is the accumulation boundary — elapsed
// time before it is already banked into buckets, so a mid-era flush
// and an era close never double-count the same span.
type era struct {
	open    bool
	state   string    // the ad state that opened the era
	flushed time.Time // elapsed before this instant is banked
}

// bucketKey is one (node, hour) pair. The hour is the bucket's
// opening instant in Unix seconds — a map key, not a timestamp:
// the bucket's own Bucket.Start carries the time.Time.
type bucketKey struct {
	node   string
	hourAt int64
}

// New builds a Tracker, completing cfg's zero fields with the
// package defaults. Call Start before feeding: Start loads the
// persisted window.
func New(cfg Config) *Tracker {
	cfg.setDefaults()
	return &Tracker{
		cfg:     cfg,
		store:   cfg.Store,
		log:     cfg.Log,
		nodes:   make(map[string]*era),
		buckets: make(map[bucketKey]*Bucket),
		dirty:   make(map[bucketKey]bool),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
}

// Start loads the persisted window (once) and begins the flush
// loop at cfg.FlushEvery. A store that fails the load logs the
// error and leaves the window empty: the tracker keeps measuring
// in memory, but the run persists nothing — a partial history must
// never overwrite the stored rows it failed to read. FlushEvery
// zero or negative starts no loop — the caller drives Flush by
// hand.
func (t *Tracker) Start() {
	t.mu.Lock()
	if t.started {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.mu.Unlock()
	t.load()
	// Publish the placement weights (#269) once after the load, so
	// the dispatch path has a map to read before the first flush.
	t.publishWeights()
	if t.cfg.FlushEvery <= 0 {
		return
	}
	go t.flushLoop()
}

// Close stops the flush loop and banks the last elapsed time. Safe
// to call more than once, and safe to call without Start. Feeds
// (Advertised, Disconnected, Served, Interrupted) must stop before
// Close: the guildhall's shutdown joins the hub first, so the last
// session ends bank their churn before the final flush. A feed
// after Close mutates state that will never be saved again.
func (t *Tracker) Close() {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		started := t.started && t.cfg.FlushEvery > 0
		t.mu.Unlock()
		if started {
			close(t.stopCh)
			<-t.doneCh
		}
		t.Flush()
	})
}

// Flush banks every open era's elapsed time into the window's
// buckets, prunes the buckets the window has aged out, and saves
// the dirty ones to the store. The flush loop calls it on its
// cadence; Close calls it once at the end; tests drive it by hand
// with FlushEvery zero.
func (t *Tracker) Flush() {
	t.saveMu.Lock()
	defer t.saveMu.Unlock()

	now := t.cfg.Now()
	cutoff := now.Add(-t.cfg.Window)
	t.mu.Lock()
	for id, e := range t.nodes {
		if e.open && now.After(e.flushed) {
			t.accumulateLocked(id, e.flushed, now, e.state == protocol.NodeStateActive)
			e.flushed = now
		}
	}
	// The aged-out buckets leave memory here; the store's rows leave
	// below, outside the mutex — a slow database must never stall a
	// feed.
	for k := range t.buckets {
		if time.Unix(k.hourAt, 0).Before(cutoff) {
			delete(t.buckets, k)
			delete(t.dirty, k)
		}
	}
	dirty := make([]Bucket, 0, len(t.dirty))
	for k := range t.dirty {
		if b, ok := t.buckets[k]; ok {
			dirty = append(dirty, *b)
		}
	}
	t.dirty = make(map[bucketKey]bool)
	// Publish the placement weights (#269) from the window as it now
	// stands: the dispatch path reads the published map, not this
	// scan, so the cadence of the publish is the cadence of the
	// refresh.
	totals := t.totalsLocked()
	t.mu.Unlock()

	weights := weightsFrom(totals)
	t.weights.Store(&weights)

	if t.store == nil {
		return
	}
	// The store prune is throttled to the bucket size: the DELETE
	// scans the table, and the fade only needs to keep up with the
	// window, not with every flush. It runs even when the window
	// load failed — it deletes aged-out rows the window has already
	// forgotten, never in-window data.
	if now.Sub(t.lastPrune) >= t.cfg.BucketSize {
		if n, err := t.store.ReliabilityPruneBefore(cutoff); err != nil {
			t.log.Error("reliability bucket prune failed", "err", err)
		} else {
			// The clock advances only on success: a failed DELETE
			// retries on the next flush, not a bucket size later.
			t.lastPrune = now
			if n > 0 {
				t.log.Debug("reliability window pruned", "buckets", n)
			}
		}
	}
	// A window load that failed leaves this run's history partial.
	// Persisting those buckets would overwrite the stored rows they
	// failed to read, so the run measures in memory and persists
	// nothing. The load's error is already logged.
	if t.loadFailed {
		return
	}
	for _, b := range dirty {
		if err := t.store.ReliabilitySave(b); err != nil {
			// The save failed: the bucket stays dirty, and the next
			// flush retries it. The measure keeps running — a
			// database hiccup is not a reason to stop measuring.
			t.log.Error("reliability bucket save failed; will retry",
				"node_id", b.Node, "err", err)
			t.mu.Lock()
			t.dirty[keyOf(b.Node, b.Start)] = true
			t.mu.Unlock()
		}
	}
}

// Advertised records one capacity advertisement (#270's feed, the
// hub's OnCapacity hook). The hub validates the frame before it
// fires, so the state is one of §3's four words and the node id is
// a hello-authenticated one.
//
// The first ad opens the node's era. An ad whose state equals the
// open era's changes nothing — the era runs on. A state change
// flips the era: the old era's elapsed time banks as advertised
// (and, when the old state was active, as offered), the flip counts
// as churn, and the new state opens a fresh era.
func (t *Tracker) Advertised(nodeID, state string) {
	now := t.cfg.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	e, ok := t.nodes[nodeID]
	if !ok {
		e = &era{}
		t.nodes[nodeID] = e
	}
	switch {
	case !e.open:
		// The first ad, or the first after a session end: the era
		// opens. Opening is not churn — the node simply arrived.
		e.open = true
		e.state = state
		e.flushed = now
	case e.state != state:
		// The flip banks the old era and counts as churn, then the
		// new state opens its era.
		t.closeEraLocked(nodeID, e, now)
		e.state = state
		e.flushed = now
	}
}

// Disconnected records the end of the node's session (#270's feed,
// the relay's node-down hook — which also fires for a replaced
// session, so a reconnect's churn counts). An open era banks its
// elapsed time and closes; the session end counts as churn. The
// node's next ad reopens the era. An unknown node or a closed era
// changes nothing.
func (t *Tracker) Disconnected(nodeID string) {
	now := t.cfg.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	if e, ok := t.nodes[nodeID]; ok && e.open {
		t.closeEraLocked(nodeID, e, now)
		e.open = false
		e.state = ""
	}
}

// Served records one job the node completed: a stream.done for a job
// the relay still tracks (#270's feed, the relay's frame hook). The
// receipt lands in the node's current hour bucket.
func (t *Tracker) Served(nodeID string) {
	t.countLocked(nodeID, 1, 0)
}

// Interrupted records count in-flight jobs the node's own session
// end cut (#270's feed, the relay's node-down hook). The node ended
// the work — a drain that ran out of grace, a death mid-stream, a
// reconnect's abandoned session — and the guild's clients saw
// capacity disappear under them. At shutdown the feed is ignored
// (StopCountingInterruptions): the guildhall, not the node, ended
// the work.
func (t *Tracker) Interrupted(nodeID string, count int) {
	if count <= 0 {
		return
	}
	// The check and the count are one atomic operation, so no
	// observer can see the gate flip between them. The gate exists
	// because an interruption caused by the guildhall's own shutdown
	// is not the node's failure.
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopCountingInterruptions {
		return
	}
	t.countUnlocked(nodeID, 0, int64(count))
}

// StopCountingInterruptions marks the tracker as shutting down:
// subsequent Interrupted feeds are ignored. The guildhall's
// shutdown halts every session, so the session ends that follow are
// the guildhall's, not the node's — counting them would mark every
// busy member's node as interrupted on every restart. Disconnected
// still banks elapsed time and counts churn: the ad was up until
// the guildhall went down, and the session did end.
func (t *Tracker) StopCountingInterruptions() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopCountingInterruptions = true
}

// Snapshot returns the window's per-node totals, one entry per node
// with a bucket inside the window. It is the read surface for the
// board's side column and for #269's placement.
func (t *Tracker) Snapshot() map[string]Totals {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.totalsLocked()
}

// totalsLocked sums the in-window buckets per node. t.mu must be
// held.
func (t *Tracker) totalsLocked() map[string]Totals {
	now := t.cfg.Now()
	out := make(map[string]Totals)
	cutoff := now.Add(-t.cfg.Window)
	for k, b := range t.buckets {
		if time.Unix(k.hourAt, 0).Before(cutoff) {
			continue
		}
		tot := out[k.node]
		tot.Node = k.node
		tot.AdvertisedMs += b.AdvertisedMs
		tot.OfferedMs += b.OfferedMs
		tot.Completed += b.Completed
		tot.Interrupted += b.Interrupted
		tot.Transitions += b.Transitions
		out[k.node] = tot
	}
	return out
}

// countLocked adds completed and interrupted to the node's current
// hour bucket.
func (t *Tracker) countLocked(nodeID string, completed, interrupted int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.countUnlocked(nodeID, completed, interrupted)
}

// countUnlocked adds completed and interrupted to the node's current
// hour bucket. t.mu must be held.
func (t *Tracker) countUnlocked(nodeID string, completed, interrupted int64) {
	now := t.cfg.Now()
	b := t.bucketLocked(nodeID, now)
	b.Completed += completed
	b.Interrupted += interrupted
}

// closeEraLocked banks the open era's unbanked elapsed time into
// the window and counts the era's end as churn. from is the era's
// accumulation boundary, to the closing instant, active reports
// whether the era's state was active. t.mu must be held.
func (t *Tracker) closeEraLocked(nodeID string, e *era, to time.Time) {
	t.accumulateLocked(nodeID, e.flushed, to, e.state == protocol.NodeStateActive)
	b := t.bucketLocked(nodeID, to)
	b.Transitions++
	t.dirty[keyOf(nodeID, to)] = true
}

// accumulateLocked banks [from, to) into the buckets it crosses:
// advertised time for every instant, offered time for instants when
// the ad said active. The span is split at bucket boundaries — the
// walk starts at from itself, never at from's bucket opening, so a
// mid-bucket from never re-banks time the previous walk already
// banked — and an empty or backwards span banks nothing. t.mu must
// be held.
func (t *Tracker) accumulateLocked(
	nodeID string, from, to time.Time, active bool,
) {
	if !to.After(from) {
		return
	}
	bs := t.cfg.BucketSize
	for cur := from; cur.Before(to); {
		// end is the next bucket boundary after cur — cur's own
		// bucket opening plus one bucket, which lands past cur
		// whether cur sits on a boundary or mid-bucket.
		end := cur.Truncate(bs).Add(bs)
		if end.After(to) {
			end = to
		}
		b := t.bucketLocked(nodeID, cur.Truncate(bs))
		span := end.Sub(cur)
		b.AdvertisedMs += span.Milliseconds()
		if active {
			b.OfferedMs += span.Milliseconds()
		}
		cur = end
	}
}

// bucketLocked returns the node's bucket for the instant t, opening
// one when absent. t.mu must be held.
func (t *Tracker) bucketLocked(nodeID string, t0 time.Time) *Bucket {
	k := keyOf(nodeID, t0.Truncate(t.cfg.BucketSize))
	b, ok := t.buckets[k]
	if !ok {
		b = &Bucket{
			Node:  nodeID,
			Start: t0.Truncate(t.cfg.BucketSize),
		}
		t.buckets[k] = b
	}
	t.dirty[k] = true
	return b
}

// load reloads the persisted window. A failed load logs and leaves
// the window empty: the tracker keeps measuring, and the next flush
// banks over the gap.
func (t *Tracker) load() {
	t.mu.Lock()
	if t.loaded {
		t.mu.Unlock()
		return
	}
	t.loaded = true
	t.mu.Unlock()
	if t.store == nil {
		return
	}
	since := t.cfg.Now().Add(-t.cfg.Window)
	rows, err := t.store.ReliabilityLoad(since)
	if err != nil {
		// The window is partial: mark the run so Flush refuses to
		// persist its buckets, which would overwrite the stored
		// rows this failed read. Measuring continues in memory.
		t.mu.Lock()
		t.loadFailed = true
		t.mu.Unlock()
		t.log.Error("reliability window load failed; "+
			"not persisting this run's buckets", "err", err)
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, b := range rows {
		k := keyOf(b.Node, b.Start.Truncate(t.cfg.BucketSize))
		t.buckets[k] = &b
	}
}

// flushLoop banks the open eras on cfg.FlushEvery's cadence until
// Close stops it.
func (t *Tracker) flushLoop() {
	defer close(t.doneCh)
	tick := time.NewTicker(t.cfg.FlushEvery)
	defer tick.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-tick.C:
			t.Flush()
		}
	}
}

// keyOf is the bucket map key for a node and a bucket opening.
func keyOf(nodeID string, start time.Time) bucketKey {
	return bucketKey{nodeID, start.Unix()}
}
