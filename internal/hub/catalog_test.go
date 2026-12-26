package hub_test

import (
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

type fakeCatalog struct {
	mu      sync.Mutex
	version int
	cat     protocol.Catalog
	sig     string
}

func (f *fakeCatalog) Snapshot() (int, protocol.Catalog, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// The Models slice is copied like the real service's Snapshot
	// copies the body: the hub marshals what Snapshot returns
	// outside this lock, and set() mutates the entry in place —
	// sharing the backing array would race the marshal.
	cat := f.cat
	cat.Models = append([]protocol.ModelEntry(nil), f.cat.Models...)
	return f.version, cat, f.sig
}

// set moves the fake to a new version — the catalog service's
// reload, as OnChange would report it. Guarded like the real
// service: the hub's handshake catch-up re-reads the catalog
// beside the test's edit.
func (f *fakeCatalog) set(v int, sig string, outPer1k int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.version = v
	f.sig = sig
	f.cat.Models[0].Price.OutPer1k = outPer1k
}

func newFakeCatalog(v int) *fakeCatalog {
	return &fakeCatalog{
		version: v,
		sig:     "ed25519:test-sig",
		cat: protocol.Catalog{Models: []protocol.ModelEntry{{
			ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
			Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			TierMin: "t1",
			Files: []protocol.ModelFile{
				{
					Name:   "mock-8b-q4.gguf",
					SHA256: "abc",
					Bytes:  1,
					URL:    "http://127.0.0.1:8080/w/x",
				},
			},
		}}},
	}
}

// catalogUpdateBudget is how long expectCatalogUpdate waits for the
// broadcast frame. The frame reaches the test asynchronously: the hub
// writes it to the socket, and the client's reader goroutine decodes
// it into c.frames. Under a loaded CI runner that reader can be
// starved past the 2s the other frame waits use, and a frame that
// normally lands in milliseconds trips the deadline (#346). A budget
// this generous means a wait that reaches it is a real failure, not
// load.
const catalogUpdateBudget = 30 * time.Second

func expectCatalogUpdate(
	t *testing.T,
	c *testClient,
	f *fakeCatalog,
) *protocol.CatalogUpdate {
	t.Helper()
	msg := c.recvFrame(t, catalogUpdateBudget)
	u, ok := msg.(*protocol.CatalogUpdate)
	if !ok {
		t.Fatalf("want catalog.update, got %T", msg)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if u.CatalogVersion != f.version {
		t.Errorf("catalog_version = %d, want %d", u.CatalogVersion, f.version)
	}
	if u.Signature != f.sig {
		t.Errorf("signature = %q, want the catalog's %q", u.Signature, f.sig)
	}
	if len(u.Catalog.Models) != 1 || u.Catalog.Models[0].ID != "mock-8b-q4" {
		t.Errorf(
			"catalog.models = %+v, want the one-model Book of Rates",
			u.Catalog.Models,
		)
	}
	return u
}

func TestCatalogOnConnect(t *testing.T) {
	f := newFakeCatalog(14)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Catalog = f
	})
	_ = h
	c := dialNode(t, srv, true)

	c.send(t, testHello(testNodeID, testToken))
	w := expectWelcome(t, c)
	if w.CatalogVersion != 14 {
		t.Errorf(
			"welcome.catalog_version = %d, want 14 — welcome names the held catalog",
			w.CatalogVersion,
		)
	}
	expectCatalogUpdate(t, c, f)
}

func TestNoCatalogNoUpdate(t *testing.T) {
	h, srv := startTestHub(t, nil)
	_ = h
	c := dialNode(t, srv, true)

	c.send(t, testHello(testNodeID, testToken))
	w := expectWelcome(t, c)
	if w.CatalogVersion != 0 {
		t.Errorf(
			"welcome.catalog_version = %d, want 0 — no catalog configured",
			w.CatalogVersion,
		)
	}
	c.recvNothing(t, 200*time.Millisecond)
}

func TestCatalogRepublishes(t *testing.T) {
	f := newFakeCatalog(1)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Catalog = f
	})
	a := dialNode(t, srv, true)
	a.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, a)
	expectCatalogUpdate(t, a, f)

	f.set(2, "ed25519:test-sig-2", 4)
	h.PublishCatalog()
	expectCatalogUpdate(t, a, f)

	b := dialNode(t, srv, true)
	b.send(t, testHello("n_other", "ntok_other_node"))
	w := expectWelcome(t, b)
	if w.CatalogVersion != 2 {
		t.Fatalf(
			"late node's welcome.catalog_version = %d, want 2",
			w.CatalogVersion,
		)
	}
	expectCatalogUpdate(t, b, f)
}

// TestPublishCatalogWithoutCatalog pins the no-op: a hub without a
// catalog publishes nothing and crashes nothing.
func TestPublishCatalogWithoutCatalog(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)
	h.PublishCatalog()
	c.recvNothing(t, 200*time.Millisecond)
}

// heldCatalog is a catalog fake whose first Snapshot call parks
// until the test releases it: a handshake can be held between its
// register and its welcome write, deterministically. The first
// call's answer is frozen before the park, so a version bump
// while the handshake is held does not leak into the handshake's
// own frames — the bump reaches the session only through the
// catch-up re-read that follows the ready close.
type heldCatalog struct {
	mu      sync.Mutex
	version int
	cat     protocol.Catalog
	sig     string
	held    bool
	parked  chan struct{}
	release chan struct{}
	relOnce sync.Once
}

func newHeldCatalog(v int) *heldCatalog {
	return &heldCatalog{
		version: v,
		sig:     "ed25519:held-sig",
		cat:     newFakeCatalog(v).cat,
		parked:  make(chan struct{}),
		release: make(chan struct{}),
	}
}

// unhold releases the parked handshake exactly once — the test's
// way out on both the happy path and a failure: a session parked
// in Snapshot blocks hub.Close, so every test that holds a
// handshake must let it go again.
func (h *heldCatalog) unhold() {
	h.relOnce.Do(func() { close(h.release) })
}

// bump moves the held catalog to a new version — the publish that
// lands while a handshake is parked on the first Snapshot. Only
// the version and signature move: the body is content-blind to
// the hub, and the test asserts version and signature.
func (h *heldCatalog) bump(v int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.version = v
	h.sig = "ed25519:held-sig-2"
}

func (h *heldCatalog) Snapshot() (int, protocol.Catalog, string) {
	h.mu.Lock()
	if h.held {
		// Every call after the first reads the current state.
		v, cat, sig := h.version, h.cat, h.sig
		h.mu.Unlock()
		return v, cat, sig
	}
	h.held = true
	v, cat, sig := h.version, h.cat, h.sig // the frozen answer
	h.mu.Unlock()
	close(h.parked)
	<-h.release
	return v, cat, sig
}

// waitParked blocks until a handshake's Snapshot call has begun.
func (h *heldCatalog) waitParked(t *testing.T) {
	t.Helper()
	select {
	case <-h.parked:
	case <-time.After(2 * time.Second):
		t.Fatal("the handshake's catalog snapshot never began")
	}
}

// TestHandshakeCatchesUpConcurrentPublish pins the window a057138
// circled: a publish that lands between a handshake's Snapshot read
// and its ready close is skipped by PublishCatalog (the session is
// not ready), and without a catch-up the node holds the
// pre-publish catalog until the next change or its next reconnect —
// a reconnecting node can hold a stale Book of Rates indefinitely.
// The handshake re-reads the catalog once it is publishable and
// sends the newer version itself.
func TestHandshakeCatchesUpConcurrentPublish(t *testing.T) {
	held := newHeldCatalog(1)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Catalog = held
	})
	_ = h
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	// The cleanup goes in before the park wait: a waitParked
	// timeout must not leave the park holding the session
	// goroutine — hub.Close would hang the whole suite.
	t.Cleanup(held.unhold)
	held.waitParked(t)
	held.bump(2) // the publish lands mid-handshake
	held.unhold()

	w := expectWelcome(t, c)
	if w.CatalogVersion != 1 {
		t.Fatalf(
			"welcome.catalog_version = %d, want 1 — welcome names the "+
				"version the handshake froze",
			w.CatalogVersion,
		)
	}
	msg := c.recvFrame(t, catalogUpdateBudget)
	u, ok := msg.(*protocol.CatalogUpdate)
	if !ok {
		t.Fatalf("want catalog.update, got %T", msg)
	}
	if u.CatalogVersion != 1 {
		t.Fatalf(
			"on-connect update carries version %d, want the frozen 1",
			u.CatalogVersion,
		)
	}
	// The catch-up: the publish the handshake raced still reaches
	// the node.
	msg = c.recvFrame(t, catalogUpdateBudget)
	u, ok = msg.(*protocol.CatalogUpdate)
	if !ok {
		t.Fatalf("want the catch-up catalog.update, got %T", msg)
	}
	if u.CatalogVersion != 2 {
		t.Fatalf(
			"catch-up update carries version %d, want 2 — the handshake "+
				"must not leave the node on the pre-publish catalog",
			u.CatalogVersion,
		)
	}
	if u.Signature != "ed25519:held-sig-2" {
		t.Errorf("catch-up signature = %q, want the bumped one", u.Signature)
	}
}
