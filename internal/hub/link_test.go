package hub_test

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
// through a real connection: request → pending (code + URL) → poll
// answered pending → approval → poll answered granted (identity in
// the store, bound to the member) → connection closed → hello with
// the granted identity registers the node.
func TestLinkFlowGrantsAndRegisters(t *testing.T) {
	store := identity.NewMap(nil)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = store
		cfg.LinkBaseURL = "http://guildhall.example"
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
	if !strings.Contains(p.URL, "/link/"+p.Code) {
		t.Errorf("url %q does not name the code", p.URL)
	}

	// Nothing approved yet: the poll's answer is pending again, with
	// the same code (the member still holds the same URL).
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

// TestLinkCodeExpiryRemints pins the TTL: an expired code cannot be
// approved, and the next poll is answered with a fresh code on the
// same connection.
// TestLinkCheck pins the read-only standing check the confirm page
// renders from (#115): nil on a live code, ErrUnknownLink for one
// that never existed or was spent, ErrLinkExpired for one past its
// TTL. ValidLinkCode's shape gate is pinned beside it: a forged
// path code fails the syntax check without a hub lookup.
func TestLinkCheck(t *testing.T) {
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.LinkCodeTTL = 10 * time.Millisecond
	})

	// Never minted.
	if err := h.LinkCheck("NOPE-0000"); !errors.Is(
		err, hub.ErrUnknownLink,
	) {
		t.Fatalf("never-minted code: %v; want ErrUnknownLink", err)
	}

	// A forged path code fails the shape gate without a lookup.
	if hub.ValidLinkCode("a/b") || hub.ValidLinkCode("") ||
		hub.ValidLinkCode("ABCD-123") {
		t.Fatal("ValidLinkCode passed a code no mint would shape")
	}

	// Live.
	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	if err := h.LinkCheck(p.Code); err != nil {
		t.Fatalf("live code: %v; want nil", err)
	}

	// Expired: the same code now answers ErrLinkExpired, the page's
	// 410, without approving or re-minting anything.
	time.Sleep(30 * time.Millisecond)
	if err := h.LinkCheck(p.Code); !errors.Is(err, hub.ErrLinkExpired) {
		t.Fatalf("expired code: %v; want ErrLinkExpired", err)
	}
}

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

// TestLinkApproveHandler pins the HTTP surface — the route the
// "guildhall link approve" CLI posts to: POST with a member
// approves; bad input, unknown, and expired codes answer with their
// statuses; the wrong method is refused.
func TestLinkApproveHandler(t *testing.T) {
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.LinkCodeTTL = 10 * time.Millisecond
	})
	approve := httptest.NewServer(http.StripPrefix("", muxForApprove(h)))
	t.Cleanup(approve.Close)
	approveURL := func(code string) string {
		return approve.URL + "/link/" + code + "/approve"
	}
	_ = srv

	// Unknown code.
	resp, err := http.PostForm(
		approveURL("NOPE-0000"),
		map[string][]string{"member": {"alice"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown code: status %d, want 404", resp.StatusCode)
	}

	// Open a link.
	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	p := c.recvFrame(t, 2*time.Second).(*protocol.LinkPending)

	// Missing member.
	resp, err = http.PostForm(approveURL(p.Code), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing member: status %d, want 400", resp.StatusCode)
	}

	// Wrong method.
	resp, err = http.Get(approveURL(p.Code))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status %d, want 405", resp.StatusCode)
	}

	// Approve through the route the CLI posts to.
	resp, err = http.PostForm(
		approveURL(p.Code),
		map[string][]string{"member": {"alice"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve: status %d, want 200", resp.StatusCode)
	}

	// Approving through the route lands: the poll grants.
	c.send(t, testLinkPoll())
	if _, ok := c.recvFrame(t, 2*time.Second).(*protocol.LinkGranted); !ok {
		t.Fatal("approval through the HTTP route did not grant")
	}

	// Expired code (a second link, then time past the TTL).
	c2 := dialNode(t, srv, true)
	c2.send(t, testLinkRequest())
	p2 := c2.recvFrame(t, 2*time.Second).(*protocol.LinkPending)
	time.Sleep(30 * time.Millisecond)
	resp, err = http.PostForm(
		approveURL(p2.Code),
		map[string][]string{"member": {"alice"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("expired code: status %d, want 410", resp.StatusCode)
	}
}

// muxForApprove mounts the approve route the way guildhall main
// does, so the handler test exercises the real path shape.
func muxForApprove(h *hub.Hub) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /link/{code}/approve", h.LinkApproveHandler())
	return mux
}
