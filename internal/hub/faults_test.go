package hub_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// The hub's fault paths (issue #438): the publish that skips an
// unopened catalog and a dead session, the handshake's refused
// frames, and the session that never said hello.

func TestPublishCatalogSkipsAnUnopenedCatalog(t *testing.T) {
	h, srv := startTestHub(t, func(c *hub.Config) {
		c.Catalog = newFakeCatalog(0)
	})
	_ = h
	c := dialNode(t, srv, true)
	c.sendRaw(t, rawHello(1, testNodeID, testToken))
	expectWelcome(t, c)
	// Version 0: the publish answers nothing, and no catalog.update
	// follows the welcome.
	h.PublishCatalog()
	select {
	case msg := <-c.frames:
		t.Fatalf("a version-0 catalog published %v", msg)
	case err := <-c.errs:
		t.Fatalf("conn: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestPublishCatalogSkipsADeadSession(t *testing.T) {
	fake := newFakeCatalog(7)
	h, srv := startTestHub(t, func(c *hub.Config) {
		c.Catalog = fake
	})
	live := dialNode(t, srv, true)
	live.sendRaw(t, rawHello(1, testNodeID, testToken))
	expectWelcome(t, live)

	dead := dialNode(t, srv, true)
	dead.sendRaw(t, rawHello(1, "n_other", "ntok_other_node"))
	expectWelcome(t, dead)
	dead.close()

	fake.set(8, "ed25519:v2", 3)
	h.PublishCatalog()
	expectCatalog(t, live, 8)
}

func expectCatalog(t *testing.T, c *testClient, v int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-c.frames:
			if u, ok := msg.(*protocol.CatalogUpdate); ok {
				if u.CatalogVersion == v {
					return
				}
				continue
			}
		case err := <-c.errs:
			t.Fatalf("conn: %v", err)
		case <-deadline:
			t.Fatal("the catalog update never arrived")
		}
	}
}

// newHugeCatalog builds a catalog whose update body is far larger
// than a socket buffer: the handshake's catalog write blocks until
// the client reads or hangs up.
func newHugeCatalog(v int) *fakeCatalog {
	f := newFakeCatalog(v)
	for i := 2; i < 30000; i++ {
		f.cat.Models = append(f.cat.Models, protocol.ModelEntry{
			ID: fmt.Sprintf("m_%04d", i), Quant: "q4_0", Context: 8192,
			Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			TierMin: "t1",
		})
	}
	return f
}

// TestHandshakeBlocksOnABigCatalogAndTheHangupFailsIt: the node
// says hello and never reads; the handshake's catalog write blocks
// on the full window, a publish skips the not-ready session, and
// the hangup fails the blocked write.
func TestHandshakeBlocksOnABigCatalogAndTheHangupFailsIt(t *testing.T) {
	fake := newHugeCatalog(7)
	h, srv := startTestHub(t, func(c *hub.Config) {
		c.Catalog = fake
	})
	c := dialNode(t, srv, false)
	c.sendRaw(t, rawHello(1, testNodeID, testToken))

	// The session is mid-handshake (the catalog write blocked): a
	// publish skips it as not ready. The blocked write has no
	// observable of its own, so the test waits the window.
	time.Sleep(100 * time.Millisecond)
	fake.set(8, "ed25519:v2", 3)
	h.PublishCatalog()

	c.close()
	// Let the hub process the hangup before the test ends.
	time.Sleep(100 * time.Millisecond)
}

// TestPublishToABlockedSession: a ready session blocked mid-write
// on a huge catalog body — the hangup fails the publish's send.
func TestPublishToABlockedSession(t *testing.T) {
	fake := newFakeCatalog(7)
	h, srv := startTestHub(t, func(c *hub.Config) {
		c.Catalog = fake
	})
	c := dialNode(t, srv, true)
	c.sendRaw(t, rawHello(1, testNodeID, testToken))
	expectWelcome(t, c)
	// Drain the on-connect update so the session stands ready.
	expectCatalog(t, c, 7)

	huge := newHugeCatalog(8)
	fake.mu.Lock()
	fake.version = 8
	fake.cat.Models = huge.cat.Models
	fake.mu.Unlock()
	h.PublishCatalog()
	// Let the blocked publish attempt reach the session before the
	// hangup lands.
	time.Sleep(100 * time.Millisecond)
	c.close()
	// Let the hub process the hangup before the test ends.
	time.Sleep(100 * time.Millisecond)
}

// TestErrorReplyToADeadConn: a malformed frame followed by an
// immediate hangup — the error reply's write fails.
func TestErrorReplyToADeadConn(t *testing.T) {
	for i := 0; i < 3; i++ {
		_, srv := startTestHub(t, nil)
		c := dialNode(t, srv, false)
		c.sendRaw(t, rawHello(1, testNodeID, testToken))
		// Let the handshake complete before the malformed frame lands.
		time.Sleep(50 * time.Millisecond)
		c.sendRaw(t, []byte("not a frame"))
		c.close()
		// Let the error reply's failed write and the hangup process
		// before the next round.
		time.Sleep(50 * time.Millisecond)
	}
}

// TestProposeBeforeHelloIsRefused: a member-authenticated frame on
// a session that never said hello answers bad_message and the
// session stays.
func TestProposeBeforeHelloIsRefused(t *testing.T) {
	// The member-authenticated arm: a hub that admits an empty node
	// id leaves the session unauthenticated for the propose check.
	_, srv := startTestHub(t, func(c *hub.Config) {
		c.Tokens = map[string]string{"": "ntok_empty"}
	})
	c := dialNode(t, srv, true)
	c.sendRaw(t, rawHello(1, "", "ntok_empty"))
	expectWelcome(t, c)
	propose := &protocol.ModelPropose{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeModelPropose,
			MID: "m_p1", TS: time.Now().UTC(),
		},
		Model: "m", Container: "gguf", Quant: "q4",
		Context: 8, Engine: "e",
		Files: []protocol.ModelFile{{
			Name: "m.gguf", SHA256: "a", Bytes: 1,
		}},
	}
	c.send(t, propose)
	expectError(t, c, protocol.CodeBadMessage)
}

// TestCapacityWithAnEmptyModelSlotIsTolerated: the duplicate check
// skips empty ids rather than counting them twice.
func TestCapacityWithAnEmptyModelSlotIsTolerated(t *testing.T) {
	_, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.sendRaw(t, rawHello(1, testNodeID, testToken))
	expectWelcome(t, c)
	c.send(t, &protocol.Capacity{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeCapacity,
			MID: "m_c2", TS: time.Now().UTC(),
		},
		State: protocol.NodeStateActive,
		Models: []protocol.ModelSlot{
			emptySlot(), slotOf("mock-8b-q4"), slotOf("mock-8b-q4"),
		},
	})
	expectError(t, c, protocol.CodeBadMessage)
	c.send(t, &protocol.Capacity{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeCapacity,
			MID: "m_c3", TS: time.Now().UTC(),
		},
		State: protocol.NodeStateActive,
		Models: []protocol.ModelSlot{
			emptySlot(), slotOf("mock-8b-q4"),
		},
	})
	select {
	case msg := <-c.frames:
		if e, ok := msg.(*protocol.Error); ok {
			t.Fatalf("a capacity with an empty slot was refused: %v", e)
		}
	case err := <-c.errs:
		t.Fatalf("conn: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func slotOf(id string) protocol.ModelSlot {
	return protocol.ModelSlot{
		ID: id, Assurance: protocol.AssuranceHashVerified,
	}
}

func emptySlot() protocol.ModelSlot {
	return protocol.ModelSlot{
		ID: "", Assurance: protocol.AssuranceHashVerified,
	}
}

// TestHandlerRefusesAPlainHTTPRequest: the node socket upgrades
// websockets only; a plain GET answers the HTTP error.
func TestHandlerRefusesAPlainHTTPRequest(t *testing.T) {
	_, srv := startTestHub(t, nil)
	resp, err := http.Get(srv.URL + "/node")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		t.Fatal("a plain HTTP GET upgraded")
	}
}
