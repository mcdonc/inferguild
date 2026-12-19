package dial_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/creds"
	"github.com/mcdonc/inferguild/beadle/internal/dial"
	"github.com/mcdonc/inferguild/internal/hub"
	nodestore "github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/protocol"
)

// linkConfig builds the linking-mode config: file credentials with
// nothing stored, a display hook, and millisecond timings.
func linkConfig(
	t *testing.T,
	credsPath string,
	onLink func(code, url string),
) dial.Config {
	t.Helper()
	f, err := creds.Open(credsPath)
	if err != nil {
		t.Fatalf("creds.Open: %v", err)
	}
	cfg := testConfig() // timings, daemon report, deterministic backoff
	cfg.NodeID = ""
	cfg.Token = ""
	cfg.Credentials = f
	cfg.OnLinkPending = onLink
	cfg.LinkPollInterval = 5 * time.Millisecond
	return cfg
}

// startLinkHub mounts a hub whose credential store is an
// identity.File at storePath, behind an httptest server, and
// returns them with the store.
func startLinkHub(
	t *testing.T,
	storePath string,
	mutate func(*hub.Config),
) (*hub.Hub, *nodestore.File, *httptest.Server) {
	t.Helper()
	store, err := nodestore.OpenFile(storePath)
	if err != nil {
		t.Fatalf("nodestore.OpenFile: %v", err)
	}
	cfg := hub.Config{Store: store, Log: nil}
	if mutate != nil {
		mutate(&cfg)
	}
	h := hub.New(cfg)
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		h.Close()
		srv.Close()
	})
	return h, store, srv
}

// linkCapture records the codes and URLs the dialer displays.
type linkCapture struct {
	mu    sync.Mutex
	calls []linkDisplay
	ch    chan linkDisplay
}

type linkDisplay struct{ code, url string }

func newLinkCapture() *linkCapture {
	return &linkCapture{ch: make(chan linkDisplay, 8)}
}

func (lc *linkCapture) onLink(code, url string) {
	lc.mu.Lock()
	lc.calls = append(lc.calls, linkDisplay{code, url})
	lc.mu.Unlock()
	lc.ch <- linkDisplay{code, url}
}

// next waits for the next display call.
func (lc *linkCapture) next(t *testing.T) linkDisplay {
	t.Helper()
	select {
	case d := <-lc.ch:
		return d
	case <-time.After(2 * time.Second):
		t.Fatal("no link display within 2s")
		return linkDisplay{}
	}
}

// TestLinkFlowEndToEnd is the §2 acceptance: a fresh beadle with no
// stored identity links (link.request → link.pending), a member
// approves, the poll is answered link.granted, the identity is
// stored (0600, never logged), and the next connection hellos into
// the registry — active, with the store carrying the node bound to
// the member.
func TestLinkFlowEndToEnd(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "tokens.json")
	credsPath := filepath.Join(dir, "state", "node.json")
	if err := os.MkdirAll(filepath.Dir(credsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storePath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, store, srv := startLinkHub(t, storePath, nil)

	var logBuf syncBuffer
	lc := newLinkCapture()
	cfg := linkConfig(t, credsPath, lc.onLink)
	cfg.URL = srv.URL + "/node"
	cfg.Log = newLogger(&logBuf)
	d := dial.New(cfg)
	stop := runDialer(t, d)

	// The beadle links and displays the code; the member (here: the
	// test, through the hub's approval seam) approves.
	display := lc.next(t)
	if !strings.Contains(display.url, "/link/"+display.code) {
		t.Errorf(
			"displayed url %q does not name the code %q",
			display.url,
			display.code,
		)
	}
	if err := h.ApproveLink(display.code, "alice"); err != nil {
		t.Fatalf("ApproveLink: %v", err)
	}

	// The granted identity hellos in: connected, active, capacity
	// flowing.
	poll(t, "linked node to register", 2*time.Second, func() bool {
		for _, n := range h.Nodes() {
			if n.Connected && n.State == protocol.NodeStateActive {
				return true
			}
		}
		return false
	})

	// The stored identity: 0600, both halves present.
	info, err := os.Stat(credsPath)
	if err != nil {
		t.Fatalf("node.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("node.json permissions = %v; want 0600", perm)
	}
	stored, err := creds.Open(credsPath)
	if err != nil {
		t.Fatalf("re-open creds: %v", err)
	}
	nodeID, token, ok := stored.Current()
	if !ok || nodeID == "" || token == "" {
		t.Fatalf(
			"stored identity = %q, ok=%v; want a full identity",
			nodeID,
			ok,
		)
	}
	if _, member, ok := store.Lookup(nodeID); !ok || member != "alice" {
		t.Fatalf(
			"store binding after grant = %q, %v; want alice, true",
			member,
			ok,
		)
	}

	// The granted token exists on the wire and in the two files —
	// never in a log line, at any level.
	if log := logBuf.String(); strings.Contains(log, token) {
		t.Errorf("granted token leaked into logs:\n%s", log)
	}
	if err := stop(); err != nil && err != context.Canceled {
		t.Errorf("Run returned %v, want context.Canceled", err)
	}
}

// TestLinkRevokedTokenRelinks pins the rejection path: a stored
// token the guildhall refuses is discarded and the beadle re-enters
// the linking flow — a second code, a second approval, a second
// registration — instead of an auth-fail retry loop.
func TestLinkRevokedTokenRelinks(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "tokens.json")
	credsPath := filepath.Join(dir, "node.json")
	if err := os.WriteFile(storePath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := nodestore.OpenFile(storePath)
	if err != nil {
		t.Fatal(err)
	}

	// One endpoint, two hubs behind it (TestGuildhallRestart's
	// shape): hub2 is the "same guildhall after revocation" — the
	// store is shared, the token is gone from it.
	var current atomic.Value
	hub1 := hub.New(hub.Config{Store: store})
	current.Store(hub1.Handler())
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			current.Load().(http.Handler).ServeHTTP(w, r)
		}),
	)
	t.Cleanup(srv.Close)
	hub2 := hub.New(hub.Config{Store: store})

	lc := newLinkCapture()
	cfg := linkConfig(t, credsPath, lc.onLink)
	cfg.URL = srv.URL + "/node"
	d := dial.New(cfg)
	stop := runDialer(t, d)

	// First link: approve, register.
	first := lc.next(t)
	if err := hub1.ApproveLink(first.code, "alice"); err != nil {
		t.Fatalf("ApproveLink: %v", err)
	}
	poll(t, "node registered on the first hub", 2*time.Second, func() bool {
		for _, n := range hub1.Nodes() {
			if n.Connected {
				return true
			}
		}
		return false
	})
	stored1, err := creds.Open(credsPath)
	if err != nil {
		t.Fatal(err)
	}
	nodeID1, _, _ := stored1.Current()

	// Revocation through the store seam: the credential is gone, so
	// the next hello on any hub consulting this store auth-fails.
	if err := store.Revoke(nodeID1); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	// The restart shape: hub2 takes the endpoint, hub1 tears its
	// session down. The beadle redials, hellos with the now-revoked
	// token, is refused (auth_failed), discards it, and links again.
	current.Store(hub2.Handler())
	hub1.Close()

	second := lc.next(t)
	if second.code == first.code {
		t.Fatal("the relink re-used the first code")
	}
	if err := hub2.ApproveLink(second.code, "alice"); err != nil {
		t.Fatalf("ApproveLink (second): %v", err)
	}
	poll(t, "node re-registered on the second hub", 2*time.Second, func() bool {
		for _, n := range hub2.Nodes() {
			if n.Connected && n.State == protocol.NodeStateActive {
				return true
			}
		}
		return false
	})

	// The stored identity is the new one, not the revoked one.
	stored2, err := creds.Open(credsPath)
	if err != nil {
		t.Fatal(err)
	}
	nodeID2, _, _ := stored2.Current()
	if nodeID2 == "" {
		t.Fatal("no identity stored after relink")
	}
	if nodeID2 == nodeID1 {
		t.Fatalf("relink kept the revoked node id %q", nodeID1)
	}
	if err := stop(); err != nil && err != context.Canceled {
		t.Errorf("Run returned %v, want context.Canceled", err)
	}
}

// TestLinkWaitsForApproval pins the waiting half: with no approval,
// the dialer keeps linking (the display fires once; the beadle
// stays off the registry) and keeps polling — no hello, no
// registration, no busy log.
func TestLinkWaitsForApproval(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "tokens.json")
	credsPath := filepath.Join(dir, "node.json")
	if err := os.WriteFile(storePath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, _, srv := startLinkHub(t, storePath, nil)

	lc := newLinkCapture()
	cfg := linkConfig(t, credsPath, lc.onLink)
	cfg.URL = srv.URL + "/node"
	d := dial.New(cfg)
	stop := runDialer(t, d)

	lc.next(t) // linked, displayed, waiting
	time.Sleep(50 * time.Millisecond)

	if nodes := h.Nodes(); len(nodes) != 0 {
		t.Fatalf("an unapproved link registered nodes: %+v", nodes)
	}
	if _, err := os.Stat(credsPath); !os.IsNotExist(err) {
		t.Fatalf("an unapproved link stored an identity: %v", err)
	}
	// Exactly one display: no approval means no re-mint chatter.
	lc.mu.Lock()
	calls := len(lc.calls)
	lc.mu.Unlock()
	if calls != 1 {
		t.Fatalf("display called %d times while waiting; want 1", calls)
	}
	if err := stop(); err != nil && err != context.Canceled {
		t.Errorf("Run returned %v, want context.Canceled", err)
	}
}
