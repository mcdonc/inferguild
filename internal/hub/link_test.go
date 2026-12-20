package hub_test

import (
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/protocol"
)

// testLinkRequest builds a §2 opener with a current envelope.
func testLinkRequest() *protocol.LinkRequest {
	return &protocol.LinkRequest{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkRequest,
			MID: "m_c1", TS: time.Now().UTC(),
		},
	}
}

// testLinkPoll builds a §2 poll.
func testLinkPoll() *protocol.LinkPoll {
	return &protocol.LinkPoll{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkPoll,
			MID: "m_c2", TS: time.Now().UTC(),
		},
	}
}

// linkCodeShape is the doc's code shape: four uppercase letters, a
// dash, four digits ("ABCD-1234").
var linkCodeShape = regexp.MustCompile(`^[A-Z]{4}-[0-9]{4}$`)

// TestLinkFlowGrantsAndRegisters pins the §2 happy path end to end
// through a real connection: request → pending (code) → poll
// answered pending → approval → poll answered granted (identity in
// the store, bound to the member) → connection closed → hello with
// the granted identity registers the node.
func TestLinkFlowGrantsAndRegisters(t *testing.T) {
	store := identity.NewMap(nil)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = store
	})

	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())

	pending := c.recvFrame(t, 2*time.Second)
	p, ok := pending.(*protocol.LinkPending)
	if !ok {
		t.Fatalf("want link.pending, got %+v", pending)
	}
	if !linkCodeShape.MatchString(p.Code) {
		t.Errorf("code %q is not the ABCD-1234 shape", p.Code)
	}

	// Nothing approved yet: the poll's answer is pending again, with
	// the same code (the member still holds the same action item).
	c.send(t, testLinkPoll())
	pending = c.recvFrame(t, 2*time.Second)
	if p2, ok := pending.(*protocol.LinkPending); !ok || p2.Code != p.Code {
		t.Fatalf("want link.pending with the same code, got %+v", pending)
	}

	if err := h.ApproveLink(p.Code, "alice"); err != nil {
		t.Fatalf("ApproveLink: %v", err)
	}

	c.send(t, testLinkPoll())
	granted := c.recvFrame(t, 2*time.Second)
	g, ok := granted.(*protocol.LinkGranted)
	if !ok {
		t.Fatalf("want link.granted, got %+v", granted)
	}
	if !strings.HasPrefix(g.NodeID, "n_") ||
		!strings.HasPrefix(g.Token, "ntok_") {
		t.Fatalf(
			"granted identity %q/%q is not the n_/ntok_ shape",
			g.NodeID,
			g.Token,
		)
	}
	c.recvErr(t, 2*time.Second)

	// The linking session never registered a node; the granted
	// identity does, on a fresh hello.
	if _, ok := h.Get(g.NodeID); ok {
		t.Fatal("the linking session registered a node")
	}
	token, member, ok := store.Lookup(g.NodeID)
	if !ok || token != g.Token || member != "alice" {
		t.Fatalf(
			"store after grant = %q, %q, %v; want the granted token, alice, true",
			token,
			member,
			ok,
		)
	}

	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(g.NodeID, g.Token))
	expectWelcome(t, c2)
	waitFor(t, 2*time.Second, func() bool {
		n, ok := h.Get(g.NodeID)
		return ok && n.Connected
	})
}

// TestLinkCodeSingleUse pins "a code grants exactly once": after the
// grant the code is spent — approving it answers unknown, and a
// fresh link.request mints a fresh code.
func TestLinkCodeSingleUse(t *testing.T) {
	h, srv := startTestHub(t, nil)

	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if err := h.ApproveLink(p.Code, "alice"); err != nil {
		t.Fatalf("ApproveLink: %v", err)
	}
	c.send(t, testLinkPoll())
	c.recvFrame(t, 2*time.Second) // link.granted
	c.recvErr(t, 2*time.Second)

	if err := h.ApproveLink(p.Code, "alice"); err == nil {
		t.Fatal("approving a spent code succeeded")
	}

	c2 := dialNode(t, srv, true)
	c2.send(t, testLinkRequest())
	p2 := c2.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if p2.Code == p.Code {
		t.Fatal("a fresh link.request re-used the spent code")
	}
}

// TestLinkApproveIdempotentBeforeGrant pins the operator retry: a
// second approval before the grant succeeds and rebinds — a network
// blip must not strand a code.
func TestLinkApproveIdempotentBeforeGrant(t *testing.T) {
	h, srv := startTestHub(t, nil)

	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if err := h.ApproveLink(p.Code, "alice"); err != nil {
		t.Fatalf("first ApproveLink: %v", err)
	}
	if err := h.ApproveLink(p.Code, "bob"); err != nil {
		t.Fatalf("re-ApproveLink: %v", err)
	}
	c.send(t, testLinkPoll())
	c.recvFrame(t, 2*time.Second) // link.granted — the approval landed
}

// TestValidLinkCode pins the shape gate the member API's routes
// run before the store sees a path code (#158: the confirm page is
// gone; the gate stays): a forged or mistyped code fails the
// syntax check without a hub lookup.
func TestValidLinkCode(t *testing.T) {
	if hub.ValidLinkCode("a/b") || hub.ValidLinkCode("") ||
		hub.ValidLinkCode("ABCD-123") {
		t.Fatal("ValidLinkCode passed a code no mint would shape")
	}
}

// TestLinkCodeExpiryRemints pins the TTL: an expired code cannot be
// approved, and the next poll is answered with a fresh code on the
// same connection.
func TestLinkCodeExpiryRemints(t *testing.T) {
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.LinkCodeTTL = 10 * time.Millisecond
	})

	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)

	time.Sleep(30 * time.Millisecond) // the code expires
	if err := h.ApproveLink(p.Code, "alice"); err != hub.ErrLinkExpired {
		t.Fatalf("approving an expired code: %v; want ErrLinkExpired", err)
	}

	c.send(t, testLinkPoll())
	p2 := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if p2.Code == p.Code {
		t.Fatal("poll after expiry re-sent the dead code")
	}
	if err := h.ApproveLink(p2.Code, "alice"); err != nil {
		t.Fatalf("ApproveLink on the re-minted code: %v", err)
	}
	c.send(t, testLinkPoll())
	if g, ok := c.recvFrame(t, 2*time.Second).(*protocol.LinkGranted); !ok {
		_ = g
		t.Fatalf(
			"want link.granted after approving the re-minted code, got a " +
				"non-granted reply",
		)
	}
}

// TestLinkDiesWithConnection pins "the connection is the linking
// session": a dropped linking connection ends its link — approving
// the code afterwards answers unknown.
func TestLinkDiesWithConnection(t *testing.T) {
	h, srv := startTestHub(t, nil)

	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	c.close()
	waitFor(t, 2*time.Second, func() bool {
		return h.ApproveLink(p.Code, "alice") != nil
	})
}

// TestLinkSecretsNeverLogged pins the §2 secrecy rule: the granted
// token appears on the wire once and in the store — never in a log
// line, at any level.
func TestLinkSecretsNeverLogged(t *testing.T) {
	var logBuf syncBuffer
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Log = slog.New(
			slog.NewTextHandler(
				&logBuf,
				&slog.HandlerOptions{Level: slog.LevelDebug},
			),
		)
	})

	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if err := h.ApproveLink(p.Code, "alice"); err != nil {
		t.Fatalf("ApproveLink: %v", err)
	}
	c.send(t, testLinkPoll())
	g := c.recvFrame(t, 2*time.Second).(*protocol.LinkGranted)
	c.recvErr(t, 2*time.Second)

	if log := logBuf.String(); strings.Contains(log, g.Token) ||
		strings.Contains(log, testToken) {
		t.Errorf("token leaked into logs:\n%s", log)
	}
}

// TestLinkUnsupportedVersion pins the version rule on the §2 opener:
// a link.request at an unacceptable version is rejected exactly like
// a hello.
func TestLinkUnsupportedVersion(t *testing.T) {
	_, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.sendRaw(t, mustJSON(map[string]any{
		"v": 99, "type": protocol.TypeLinkRequest,
		"mid": "m_c1", "ts": time.Now().UTC().Format(time.RFC3339Nano),
	}))
	expectError(t, c, protocol.CodeUnsupportedVersion)
	c.recvErr(t, 2*time.Second)
}

// TestLinkPollFromAuthenticatedSessionIgnored pins the state rule: a
// poll from an authenticated session has no link to answer and is
// ignored, not fatal.
func TestLinkPollFromAuthenticatedSessionIgnored(t *testing.T) {
	_, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)
	c.send(t, testLinkPoll())
	c.recvNothing(t, 100*time.Millisecond)
}

// TestApproveLinkUnknownPins pins the idempotence-free refusal
// shape: approving a code that never existed answers ErrUnknownLink
// — a spent code is indistinguishable from one that never was.
func TestApproveLinkUnknown(t *testing.T) {
	h, _ := startTestHub(t, nil)
	if err := h.ApproveLink("NOPE-0000", "alice"); !errors.Is(
		err, hub.ErrUnknownLink,
	) {
		t.Fatalf("never-minted code: %v; want ErrUnknownLink", err)
	}
}

// TestLinkPendingDeprecatedURL pins the N−1 shim (#158): a hall
// configured with URLBase mints the deprecated url field beside the
// code — daemons from before the retraction demand the field — and
// a hall without one mints the code alone. Either way the code is
// the payload the member approves.
func TestLinkPendingDeprecatedURL(t *testing.T) {
	_, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.URLBase = "https://hall.example/guildhall/"
	})

	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	want := "https://hall.example/guildhall/link/" + p.Code
	if p.DeprecatedURL != want {
		t.Fatalf("deprecated url = %q, want %q (the base trims its slash)",
			p.DeprecatedURL, want)
	}

	// No base: the field stays empty.
	_, srv2 := startTestHub(t, nil)
	c2 := dialNode(t, srv2, true)
	c2.send(t, testLinkRequest())
	p2 := c2.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if p2.DeprecatedURL != "" {
		t.Fatalf("deprecated url = %q, want empty without a URLBase",
			p2.DeprecatedURL)
	}

	// And the empty field stays off the wire: the struct tag is
	// omitempty, so a code-only mint marshals no "url" at all —
	// the old decoders that demand the field are the only readers
	// that ever see one.
	b, err := protocol.Marshal(&protocol.LinkPending{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkPending,
			MID: "m_u", TS: time.Now().UTC(),
		},
		Code: "ABCD-1234",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), `"url"`) {
		t.Fatalf("an empty url minted onto the wire: %s", b)
	}
}
