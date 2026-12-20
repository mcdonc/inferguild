package hub_test

// DenyLink and PendingLinks (#157): the member-surface half of the
// §2 device flow. The grant/approve semantics are pinned in
// link_test.go; these tests pin the deny: the code stops being
// approvable, leaves the pending list, the linking session closes
// (the machine's dial loop starts over), and no identity lands in
// the store.

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/protocol"
)

// TestDenyLinkRefusesTheMachine pins the deny: the pending code
// leaves the list, a later approval answers unknown, and the
// linking session is closed instead of granted — no identity is
// minted for a denied machine.
func TestDenyLinkRefusesTheMachine(t *testing.T) {
	store := identity.NewMap(nil)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = store
		cfg.LinkBaseURL = "http://guildhall.example"
	})

	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p, ok := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if !ok {
		t.Fatal("want link.pending")
	}

	// The request shows in the member surface's list.
	waitFor(t, 2*time.Second, func() bool {
		for _, v := range h.PendingLinks() {
			if v.Code == p.Code {
				return true
			}
		}
		return false
	})

	if err := h.DenyLink(p.Code); err != nil {
		t.Fatalf("DenyLink: %v", err)
	}

	// The linking session is closed — the deny's answer, not a
	// grant. The client sees the connection end.
	c.recvErr(t, 2*time.Second)

	// The code is gone from the list and approvable by nobody.
	for _, v := range h.PendingLinks() {
		if v.Code == p.Code {
			t.Fatalf("a denied code still lists: %+v", v)
		}
	}
	if err := h.ApproveLink(p.Code, "alice"); err != hub.ErrUnknownLink {
		t.Fatalf("ApproveLink after deny = %v, want unknown", err)
	}

	// No identity was minted: the store gained no node.
	if n := len(storeKeys(t, store)); n != 0 {
		t.Fatalf("a denied machine was granted %d identities", n)
	}
}

// TestDenyLinkAnswersForEachShape pins the refusal mapping: an
// unknown code is unknown, and the deny of a code twice is the
// same unknown the second time (no oracle between never-was and
// already-denied).
func TestDenyLinkAnswersForEachShape(t *testing.T) {
	store := identity.NewMap(nil)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = store
	})

	if err := h.DenyLink("ZZZZ-9999"); err != hub.ErrUnknownLink {
		t.Fatalf("deny unknown = %v, want unknown", err)
	}
	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p, ok := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if !ok {
		t.Fatal("want link.pending")
	}
	if err := h.DenyLink(p.Code); err != nil {
		t.Fatalf("deny: %v", err)
	}
	c.recvErr(t, 2*time.Second)
	if err := h.DenyLink(p.Code); err != hub.ErrUnknownLink {
		t.Fatalf("deny twice = %v, want unknown", err)
	}
}

// storeKeys lists the identity store's node ids.
func storeKeys(t *testing.T, store identity.Store) []string {
	t.Helper()
	bindings, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	out := make([]string, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, b.NodeID)
	}
	return out
}
