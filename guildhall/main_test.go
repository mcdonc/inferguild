package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// TestRunLinkApprove pins the phase-0 approval CLI: it posts the
// member to the running guildhall's approve route, prints the
// reply, and reports failure with the route's status. The route's
// own semantics are pinned in the hub tests; this is the CLI shape.
func TestRunLinkApprove(t *testing.T) {
	h := hub.New(hub.Config{})
	srv := httptest.NewServer(guildhallMux(h))
	t.Cleanup(srv.Close)

	// Open a link the CLI can approve: a raw §2 exchange through a
	// real dial, kept here to the two frames the CLI cares about.
	code, closeLink := openLink(t, h, srv)
	defer closeLink()

	// stdout is captured through a pipe: runLink prints there.
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	exit := runLink([]string{"approve", code, "--member", "alice", "--addr", strings.TrimPrefix(srv.URL, "http://")})
	os.Stdout = oldStdout
	w.Close()
	out := make([]byte, 512)
	n, _ := r.Read(out)

	if exit != 0 {
		t.Fatalf("exit = %d, want 0", exit)
	}
	if got := string(out[:n]); !strings.Contains(got, "approved") || !strings.Contains(got, "alice") {
		t.Fatalf("output = %q; want the approval naming alice", got)
	}
}

// TestRunLinkApproveFailures pins the CLI's error shapes: a bad
// invocation exits 2 without a request; an unknown code exits 1
// with the route's answer.
func TestRunLinkApproveFailures(t *testing.T) {
	h := hub.New(hub.Config{})
	srv := httptest.NewServer(guildhallMux(h))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")

	for name, args := range map[string][]string{
		"no code":        {"approve", "--member", "alice", "--addr", addr},
		"no member":      {"approve", "ABCD-1234", "--addr", addr},
		"unknown subcmd": {"revoke", "n_1"},
		"no args":        {},
	} {
		t.Run(name, func(t *testing.T) {
			if exit := runLink(args); exit != 2 {
				t.Fatalf("exit = %d, want 2", exit)
			}
		})
	}

	exit := runLink([]string{"approve", "NOPE-0000", "--member", "alice", "--addr", addr})
	if exit != 1 {
		t.Fatalf("unknown code: exit = %d, want 1", exit)
	}
}

// openLink dials /node, sends link.request, and returns the code
// link.pending carries plus a close that ends the linking session.
// The connection stays open: the connection is the linking session,
// and its code dies with it.
func openLink(t *testing.T, h *hub.Hub, srv *httptest.Server) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	conn, _, err := websocket.Dial(ctx, srv.URL+"/node", nil)
	if err != nil {
		cancel()
		t.Fatalf("dial /node: %v", err)
	}
	b, err := protocol.Marshal(&protocol.LinkRequest{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkRequest,
			MID: "m_t", TS: time.Now().UTC(),
		},
	})
	if err != nil {
		cancel()
		t.Fatalf("marshal link.request: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		cancel()
		t.Fatalf("write link.request: %v", err)
	}
	typ, rb, err := conn.Read(ctx)
	if err != nil {
		cancel()
		t.Fatalf("read link.pending: %v", err)
	}
	msg, err := protocol.Decode(rb)
	if err != nil || typ != websocket.MessageText {
		cancel()
		t.Fatalf("link.pending did not decode: %v", err)
	}
	p, ok := msg.(*protocol.LinkPending)
	if !ok {
		cancel()
		t.Fatalf("want link.pending, got %T", msg)
	}
	return p.Code, func() {
		cancel()
		conn.CloseNow()
	}
}

// guildhallMux mounts the routes the way main does: /node plus the
// approve route.
func guildhallMux(h *hub.Hub) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("POST /link/{code}/approve", h.LinkApproveHandler())
	return mux
}
