package relay_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #46: the minimal router — session pinning (interactive queue
// --- only), the engine_build_min dispatch gate (§4's guildhall
// --- half), and the verified-only gate (#44) carried into the
// --- grown-up pickNode. Capacity stays the pre-#46 pick rule.

// pinWorld is the two-node shape the pin tests share.
type pinWorld struct {
	hub          *hub.Hub
	srv          *httptest.Server
	nA, nB       *fakeNode
	jobsA, jobsB chan *protocol.JobStart
}

// pinFixture starts n_b serving m-q4 and gives it the first request
// (so the pin forms on it), then brings up n_a — which sorts first
// in the registry — advertising the same model. Without a pin, every
// later pick lands on n_a; with one, on n_b.
func pinFixture(t *testing.T, mutate func(*relay.Config)) *pinWorld {
	t.Helper()
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {digest: "sha256:ok"},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
		if mutate != nil {
			mutate(cfg)
		}
	})
	w := &pinWorld{hub: h, srv: srv}
	w.nB = dialFakeNode(t, srv, "n_b")
	w.nB.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_b")
	w.jobsB = serveEvents(w.nB, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case <-w.jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached n_b")
	}

	w.nA = dialFakeNode(t, srv, "n_a")
	w.nA.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	w.jobsA = serveEvents(w.nA, []string{"hi"}, protocol.UsageReport{}, "stop")
	return w
}

// waitOffline polls the registry until nodeID shows disconnected.
func waitOffline(t *testing.T, h *hub.Hub, nodeID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := h.Get(nodeID); ok && !n.Connected {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("node %s never went offline", nodeID)
}

// noJob fails the test if a job.start reaches jobs within the window
// — the negative half of every routing assertion.
func noJob(t *testing.T, jobs chan *protocol.JobStart, why string) {
	t.Helper()
	select {
	case j := <-jobs:
		t.Fatalf("%s: job %s was dispatched anyway", why, j.Job)
	case <-time.After(150 * time.Millisecond):
	}
}

// followUp sends the member's second request for the same model and
// expects a 200.
func followUp(t *testing.T, srv *httptest.Server) {
	t.Helper()
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("follow-up: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}

// TestSessionPinSticksFollowUpsToTheHotNode pins the interactive
// queue's stickiness (DESIGN: Routing): a member's follow-up request
// for the same model lands back on the node where the KV cache is
// warm, even after a better-sorted node starts advertising the same
// model. First token and tok/s are the point; the registry order is
// not.
func TestSessionPinSticksFollowUpsToTheHotNode(t *testing.T) {
	w := pinFixture(t, nil)

	followUp(t, w.srv)
	select {
	case <-w.jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the pinned node never saw the follow-up")
	}
	noJob(t, w.jobsA, "the follow-up ignored the pin")
}

// TestNodeDeathBreaksPinAndReroutes pins the pin's lifetime bound:
// the home node's death drops the pin, and the follow-up reroutes to
// a live node instead of failing while a healthy one serves.
func TestNodeDeathBreaksPinAndReroutes(t *testing.T) {
	w := pinFixture(t, nil)

	w.nB.close()
	waitOffline(t, w.hub, "n_b")

	followUp(t, w.srv)
	select {
	case <-w.jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up never rerouted to the live node")
	}
}

// TestBuildFloorGatesDispatch pins §4's guildhall MUST NOT: a model
// whose manifest floors engine_build_min at 1337 never reaches a
// node whose hello reported b500 — and lands normally on a b1337
// node advertising the very same slot. Exactly-at-floor is inside.
func TestBuildFloorGatesDispatch(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {digest: "sha256:ok", buildMin: 1337},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	nLow := dialFakeNode(t, srv, "n_a", "mock-engine b500")
	nLow.advertiseDigest(protocol.NodeStateActive, "m-q4", 1, "sha256:ok")
	waitActive(t, h, "n_a")
	jobsLow := serveEvents(nLow, []string{"hi"}, protocol.UsageReport{}, "stop")

	// Below the floor: the honest 404, and no job.start anywhere.
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("below floor: status %d, want 404 model_not_found", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	noJob(t, jobsLow, "below-floor node took the job")

	// At the floor: the same advertisement routes.
	nOK := dialFakeNode(t, srv, "n_b", "llama.cpp b1337")
	nOK.advertiseDigest(protocol.NodeStateActive, "m-q4", 1, "sha256:ok")
	waitActive(t, h, "n_b")
	jobsOK := serveEvents(nOK, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp2 := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("at floor: status %d, want 200", resp2.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	select {
	case <-jobsOK:
	case <-time.After(2 * time.Second):
		t.Fatal("the at-floor node never saw the job")
	}
	noJob(t, jobsLow, "the below-floor node took a job after all")
}

// TestRerouteBreaksThePin pins the reroute half of the pin's
// lifetime: a home that refused the job loses the session — the
// next request scans afresh instead of walking back into the
// refusal. MaxAttempts is 1 so the reject exhausts the request (the
// client sees 503) and nothing can hide the pin break.
func TestRerouteBreaksThePin(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {digest: "sha256:ok"},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
		cfg.MaxAttempts = 1
	})
	nB := dialFakeNode(t, srv, "n_b")
	nB.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_b")

	// n_b's whole script in one reader: the first job.start is served
	// (the pin forms on it), the second is refused (the pin breaks),
	// anything after is served.
	var seen atomic.Int64
	go func() {
		for {
			m := nB.recvMaybe(4 * time.Second)
			if m == nil {
				return
			}
			job, ok := m.(*protocol.JobStart)
			if !ok {
				continue
			}
			if seen.Add(1) == 2 {
				nB.send(&protocol.JobReject{Job: job.Job, Reason: "overloaded"})
				continue
			}
			nB.send(&protocol.StreamDelta{Job: job.Job, Text: "hi"})
			nB.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
		}
	}()

	// First request: served, and n_b becomes the pin's home.
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)

	// A better-sorted node comes up serving the same model.
	nA := dialFakeNode(t, srv, "n_a")
	nA.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	jobsA := serveEvents(nA, []string{"hi"}, protocol.UsageReport{}, "stop")

	// The pinned home refuses; the budget is spent; the client hears
	// the honest overloaded.
	resp2 := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("rejected: status %d, want 503", resp2.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)

	// The follow-up does not walk back into the refusal: the pin is
	// gone, and the fresh scan takes n_a.
	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up went back to the node that refused")
	}
}
