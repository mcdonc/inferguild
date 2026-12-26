package hub_test

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #42: the catalog on the wire — §1's welcome version, §4's
// --- full snapshot on connect and on change.

// fakeCatalog implements hub.Catalog: a snapshot the test can bump
// between publishes, the way the real service reloads.
type fakeCatalog struct {
	version int
	cat     protocol.Catalog
	sig     string
}

// Snapshot implements hub.Catalog.
func (f *fakeCatalog) Snapshot() (int, protocol.Catalog, string) {
	return f.version, f.cat, f.sig
}

// newFakeCatalog builds a one-model catalog at version v.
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

// expectCatalogUpdate reads one frame and pins it as a
// catalog.update for the fake's current state.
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

// TestCatalogOnConnect pins §4's connect half: welcome carries the
// catalog's version (no longer the placeholder 0), and the full
// signed snapshot follows the welcome — the same body and
// signature the catalog holds.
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

// TestNoCatalogNoUpdate pins the absence: without a catalog,
// welcome carries 0 and nothing follows it — the first
// steady-state frame is whatever the node sends, not a publish.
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

// TestCatalogRepublishes pins §4's change half: PublishCatalog
// sends the current snapshot to every connected node; a node that
// connects after the change gets it at connect instead.
func TestCatalogRepublishes(t *testing.T) {
	f := newFakeCatalog(1)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Catalog = f
	})
	a := dialNode(t, srv, true)
	a.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, a)
	expectCatalogUpdate(t, a, f)

	// The founder's change: version 2, a different body.
	f.version = 2
	f.sig = "ed25519:test-sig-2"
	f.cat.Models[0].Price.OutPer1k = 4
	h.PublishCatalog()
	expectCatalogUpdate(t, a, f)

	// A late node gets the new catalog with its welcome, not a
	// catch-up frame after the fact.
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
