package hub_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// dropStore builds an identity store with two nodes bound to member,
// both carrying valid tokens so hello authenticates.
func dropStore(t *testing.T, member string) *identity.Map {
	t.Helper()
	s := identity.NewMap(map[string]string{
		testNodeID: testToken,
		"n_other":  "ntok_other_node",
	})
	ctx := context.Background()
	if err := s.Bind(ctx, testNodeID, member); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, "n_other", member); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestSendModelDropReachesConnectedNode pins the delist directive's
// hall half (#473): the member's connected node receives the
// model.drop frame, and the counts report one of the two machines the
// member holds — the other is bound but offline.
func TestSendModelDropReachesConnectedNode(t *testing.T) {
	store := dropStore(t, "alice")
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = store
	})
	c := connectNode(t, srv)

	reached, total, err := h.SendModelDrop(
		context.Background(), "alice", "model-x",
	)
	if err != nil {
		t.Fatalf("SendModelDrop: %v", err)
	}
	if reached != 1 || total != 2 {
		t.Fatalf("SendModelDrop = (%d, %d), want (1, 2)", reached, total)
	}

	msg := c.recvFrame(t, 2*time.Second)
	md, ok := msg.(*protocol.ModelDrop)
	if !ok {
		t.Fatalf("want model.drop, got %T", msg)
	}
	if md.Model != "model-x" {
		t.Fatalf("model.drop carries %q, want %q", md.Model, "model-x")
	}
	if md.Type != protocol.TypeModelDrop {
		t.Fatalf("model.drop type = %q", md.Type)
	}
}

// TestSendModelDropMemberWithoutNodes: a member with no bound nodes
// reaches nothing and counts zero of zero — not an error.
func TestSendModelDropMemberWithoutNodes(t *testing.T) {
	store := dropStore(t, "alice")
	h, _ := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = store
	})

	reached, total, err := h.SendModelDrop(
		context.Background(), "nobody", "model-x",
	)
	if err != nil {
		t.Fatalf("SendModelDrop: %v", err)
	}
	if reached != 0 || total != 0 {
		t.Fatalf("SendModelDrop = (%d, %d), want (0, 0)", reached, total)
	}
}

// TestSendModelDropListFailure: when the identity store cannot be
// read, SendModelDrop answers an error rather than a machine count
// it could not enumerate.
func TestSendModelDropListFailure(t *testing.T) {
	h, _ := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = listFailingStore{}
	})
	reached, total, err := h.SendModelDrop(
		context.Background(), "alice", "model-x",
	)
	if err == nil {
		t.Fatal("SendModelDrop succeeded despite a failing store")
	}
	if reached != 0 || total != 0 {
		t.Fatalf("SendModelDrop = (%d, %d), want (0, 0)", reached, total)
	}
}

// TestSendModelDropEmptyMember: an empty member id reaches nothing
// — the guard answers before the store is read, so the count is
// zero of zero and no error.
func TestSendModelDropEmptyMember(t *testing.T) {
	h, _ := startTestHub(t, func(*hub.Config) {})
	reached, total, err := h.SendModelDrop(
		context.Background(), "", "model-x",
	)
	if err != nil {
		t.Fatalf("SendModelDrop: %v", err)
	}
	if reached != 0 || total != 0 {
		t.Fatalf("SendModelDrop = (%d, %d), want (0, 0)", reached, total)
	}
}

// listFailingStore is an identity.Store whose List fails. Only List
// is called by SendModelDrop, so the embedded interface stays nil.
type listFailingStore struct {
	identity.Store
}

func (listFailingStore) List(
	context.Context,
) ([]identity.Binding, error) {
	return nil, errors.New("store down")
}

// dropStoreTwoMembers binds one node to each of two members, so a
// test can tell the member scope from the hall-wide one.
func dropStoreTwoMembers(t *testing.T) *identity.Map {
	t.Helper()
	s := identity.NewMap(map[string]string{
		testNodeID: testToken,
		"n_other":  "ntok_other_node",
	})
	ctx := context.Background()
	if err := s.Bind(ctx, testNodeID, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, "n_other", "bob"); err != nil {
		t.Fatal(err)
	}
	return s
}

// TestSendModelDropToAllCrossesMembers pins the founder's scope
// (#504): every connected node in the hall receives the directive,
// whichever member holds it. alice's node is connected and bob's is
// offline, so the count is one of two.
func TestSendModelDropToAllCrossesMembers(t *testing.T) {
	store := dropStoreTwoMembers(t)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = store
	})
	c := connectNode(t, srv)

	reached, total, err := h.SendModelDropToAll(
		context.Background(), "model-x",
	)
	if err != nil {
		t.Fatalf("SendModelDropToAll: %v", err)
	}
	if reached != 1 || total != 2 {
		t.Fatalf("SendModelDropToAll = (%d, %d), want (1, 2)",
			reached, total)
	}
	msg := c.recvFrame(t, 2*time.Second)
	if md, ok := msg.(*protocol.ModelDrop); !ok || md.Model != "model-x" {
		t.Fatalf("want model.drop for model-x, got %#v", msg)
	}
}

// TestSendModelDropToAllListFailure: the hall-wide scope reports a
// failed store read the same way the member scope does.
func TestSendModelDropToAllListFailure(t *testing.T) {
	h, _ := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = listFailingStore{}
	})
	reached, total, err := h.SendModelDropToAll(
		context.Background(), "model-x",
	)
	if err == nil {
		t.Fatal("SendModelDropToAll succeeded despite a failing store")
	}
	if reached != 0 || total != 0 {
		t.Fatalf("SendModelDropToAll = (%d, %d), want (0, 0)",
			reached, total)
	}
}

// TestSendModelDropToAllNothingConnected: with every bound node
// offline the hall-wide scope reaches zero and counts them all —
// not an error.
func TestSendModelDropToAllNothingConnected(t *testing.T) {
	h, _ := startTestHub(t, func(*hub.Config) {})
	reached, total, err := h.SendModelDropToAll(
		context.Background(), "model-x",
	)
	if err != nil {
		t.Fatalf("SendModelDropToAll: %v", err)
	}
	if reached != 0 || total != 2 {
		t.Fatalf("SendModelDropToAll = (%d, %d), want (0, 2)",
			reached, total)
	}
}

// TestSendModelDropStalledNodeDoesNotStarveTheOthers pins #508's
// fan-out bound in the multi-node shape: one node whose handshake
// is held — its Send waits on the handshake until the context
// bound answers — and one healthy node bound to the same member.
// The fan-out runs in parallel, so the healthy node receives the
// directive within the bound and its connection is untouched. A
// serial fan-out would spend the whole budget on the stalled node
// and attempt the healthy one from an expired context, which
// coder/websocket answers by refusing the write — a context or
// lock error, sometimes tearing the connection down — so the
// directive never lands. The stalled node's id sorts before the
// healthy node's, so the store's
// List order really does put it first: a serial fan-out burns the
// whole budget on it before reaching the healthy node.
func TestSendModelDropStalledNodeDoesNotStarveTheOthers(t *testing.T) {
	// The stalled node ("n_aaa") sorts before the healthy node
	// ("n_other"), so a serial fan-out would attempt it first.
	store := identity.NewMap(map[string]string{
		"n_aaa":   "ntok_aaa_node",
		"n_other": "ntok_other_node",
	})
	for _, node := range []string{"n_aaa", "n_other"} {
		err := store.Bind(context.Background(), node, "alice")
		if err != nil {
			t.Fatal(err)
		}
	}
	held := newHeldCatalog()
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = store
		cfg.Catalog = held
	})
	// The stalled node connects first: the catalog fake parks its
	// handshake between register and welcome, so its session is in
	// the registry but not ready.
	stalled := dialNode(t, srv, true)
	stalled.send(t, testHello("n_aaa", "ntok_aaa_node"))
	// The cleanup goes in before the park wait: a waitParked
	// timeout must not leave the park holding the session
	// goroutine — hub.Close would hang the whole suite.
	t.Cleanup(held.unhold)
	held.waitParked(t)

	healthy := dialNode(t, srv, true)
	healthy.send(t, testHello("n_other", "ntok_other_node"))
	expectWelcome(t, healthy)
	// The handshake's on-connect catalog.update lands before any
	// dispatch; the directive is the next frame.
	cu, ok := healthy.recvFrame(t, 2*time.Second).(*protocol.CatalogUpdate)
	if !ok {
		t.Fatalf("want catalog.update, got %T", cu)
	}

	ctx, cancel := context.WithTimeout(
		context.Background(), 200*time.Millisecond,
	)
	defer cancel()
	reached, total, err := h.SendModelDrop(ctx, "alice", "model-x")
	if err != nil {
		t.Fatalf("SendModelDrop: %v", err)
	}
	if reached != 1 || total != 2 {
		t.Fatalf("SendModelDrop = (%d, %d), want (1, 2)", reached, total)
	}
	msg := healthy.recvFrame(t, 2*time.Second)
	if md, ok := msg.(*protocol.ModelDrop); !ok || md.Model != "model-x" {
		t.Fatalf("want model.drop for model-x, got %#v", msg)
	}
	// The healthy node's connection is untouched: its write landed
	// under a live context, not an expired one.
	testutil.WaitFor(t, func() bool {
		n, ok := nodeState(t, h, "n_other")
		return ok && n.Connected
	})
	// The stalled node's frame waited on its handshake when the
	// bound expired: Send answered ctx.Err() without writing, so its
	// session is untouched and the node stays connected. The
	// teardown happens only when a write is in flight.
	testutil.WaitFor(t, func() bool {
		n, ok := nodeState(t, h, "n_aaa")
		return ok && n.Connected
	})
}
