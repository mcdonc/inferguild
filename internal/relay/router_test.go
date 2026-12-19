package relay_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// waitAdvertised polls until nodeID's advertisement carries model
// with exactly free slots. free < 0 polls the absence half: until
// the model is gone from the advertisement — returning on a snapshot
// that still shows it would unsynchronize the caller.
func waitAdvertised(t *testing.T, h *hub.Hub, nodeID, model string, free int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := h.Get(nodeID); ok && n.Capacity != nil {
			if free < 0 {
				absent := true
				for _, ms := range n.Capacity.Models {
					if ms.ID == model {
						absent = false
						break
					}
				}
				if absent {
					return
				}
			} else {
				for _, ms := range n.Capacity.Models {
					if ms.ID == model && ms.SlotsFree == free {
						return
					}
				}
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("node %s never advertised %s with free=%d", nodeID, model, free)
}

// TestPinnedHomeKeepsPinWhileFull pins the keep case in the pin's
// lifetime: the home going hot-but-full does not break the pin — the
// one request takes capacity elsewhere, and the follow-up after a
// slot frees lands back home, where the KV cache stayed warm.
func TestPinnedHomeKeepsPinWhileFull(t *testing.T) {
	w := pinFixture(t, nil)

	// The home fills up: the model stays hot, no slot is free.
	w.nB.advertiseDigest(protocol.NodeStateActive, "m-q4", 0, "sha256:ok")
	waitAdvertised(t, w.hub, "n_b", "m-q4", 0)

	followUp(t, w.srv)
	select {
	case <-w.jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the full home's request never took the other node's capacity")
	}
	noJob(t, w.jobsB, "the full home took a job")

	// A slot frees at home: the session comes back.
	w.nB.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitAdvertised(t, w.hub, "n_b", "m-q4", 2)

	followUp(t, w.srv)
	select {
	case <-w.jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal(
			"the pin did not survive the full detour — the follow-up never landed home",
		)
	}
}

// TestColdHomeGetsNoDispatch pins the cold break: a home that stops
// advertising the model receives no dispatch for it, and the request
// reroutes to a node that still serves it.
func TestColdHomeGetsNoDispatch(t *testing.T) {
	w := pinFixture(t, nil)

	// The home unloads the model — a different one takes its place.
	w.nB.advertiseDigest(protocol.NodeStateActive, "m-other", 2, "sha256:ok")
	waitAdvertised(t, w.hub, "n_b", "m-q4", -1)

	followUp(t, w.srv)
	select {
	case <-w.jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the request never rerouted off the cold home")
	}
	noJob(t, w.jobsB, "the cold home took the job")
}

// TestGateRefusedHomeForfeitsThePin pins the gate break: a catalog
// floor raised above the home's build ends the session there — the
// follow-ups route fresh (and stay on the compliant node even after
// the floor drops again), instead of walking back into a refusal.
func TestGateRefusedHomeForfeitsThePin(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {digest: "sha256:ok"},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	// The home: build 500 — enough for no floor, not for 1000.
	nHome := dialFakeNode(t, srv, "n_b", "mock-engine b500")
	nHome.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_b")
	jobsHome := serveEvents(
		nHome,
		[]string{"hi"},
		protocol.UsageReport{},
		"stop",
	)

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case <-jobsHome:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached n_b")
	}

	// The compliant backup comes up.
	nAlt := dialFakeNode(t, srv, "n_a", "llama.cpp b2000")
	nAlt.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	jobsAlt := serveEvents(nAlt, []string{"hi"}, protocol.UsageReport{}, "stop")

	// The founder raises the floor above the home's build.
	cat.set("m-q4", fakeEntry{digest: "sha256:ok", buildMin: 1000})

	followUp(t, srv)
	select {
	case <-jobsAlt:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up never moved off the gate-refused home")
	}
	noJob(t, jobsHome, "the below-floor home took the follow-up")

	// The floor drops back: the session does not walk home again —
	// the pin was forfeited, and the fresh scan keeps n_a.
	cat.set("m-q4", fakeEntry{digest: "sha256:ok"})
	followUp(t, srv)
	select {
	case <-jobsAlt:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up walked back to the forfeited home")
	}
}

// syncBuffer is a mutex-guarded bytes.Buffer — the relay's logger
// writes from request goroutines; the test reads between requests.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestGateRefusalLogsOncePerPick pins the log discipline the pin
// branch's restructure exists for: a gate-refused home is judged at
// most once per pick, so a refusal logs once — not once per branch
// that looks at the node. Two warns for one request is the old
// shape (pin branch and scan both judging the home); this test fails
// under it.
func TestGateRefusalLogsOncePerPick(t *testing.T) {
	var buf syncBuffer
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {digest: "sha256:ok"},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
		cfg.Log = slog.New(
			slog.NewTextHandler(
				&buf,
				&slog.HandlerOptions{Level: slog.LevelWarn},
			),
		)
	})
	n := dialFakeNode(t, srv, "n_a", "mock-engine b500")
	n.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	serveEvents(n, []string{"hi"}, protocol.UsageReport{}, "stop")

	// No floor yet: the pick is silent.
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("no-floor request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if warns := strings.Count(buf.String(), "skipped for routing"); warns != 0 {
		t.Fatalf("the no-floor pick logged %d routing refusals, want 0", warns)
	}

	// The floor rises above the home's build; the follow-up is
	// refused, honestly, and says so exactly once.
	cat.set("m-q4", fakeEntry{digest: "sha256:ok", buildMin: 1000})
	resp2 := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("above-floor request: status %d, want 404", resp2.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	if warns := strings.Count(buf.String(), "skipped for routing"); warns != 1 {
		t.Fatalf(
			"the gate-refused pick logged %d routing refusals, want 1",
			warns,
		)
	}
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
		t.Fatalf(
			"below floor: status %d, want 404 model_not_found",
			resp.StatusCode,
		)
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

// TestBuildFloorSparesAttachedNodes pins #83's scoping: the floor is
// the pinned llama.cpp bundle's number, so a guild-built node at
// build 0 stays gated — but an attached node at the same hello build
// routes, and so does nothing for a beadle whose advertisement
// predates the engine object (the N−1 reading treats the absent mode
// as guild-built, the floor gates as it always did). One relay per
// case: a formed pin would carry the next request back to the
// attached node and blur which gate is under test.
func TestBuildFloorSparesAttachedNodes(t *testing.T) {
	newRelay := func(t *testing.T) (*hub.Hub, *httptest.Server) {
		cat := &fakeRates{entries: map[string]fakeEntry{
			"m-q4": {digest: "sha256:ok", buildMin: 1337},
		}}
		h, srv := startRelay(t, func(cfg *relay.Config) {
			cfg.Billing = &relay.Billing{Catalog: cat}
		})
		return h, srv
	}

	// Attached: hello reports no build token, the ad says attached —
	// the member's engine, floored on nothing it did not say.
	t.Run("attached routes", func(t *testing.T) {
		h, srv := newRelay(t)
		n := dialFakeNode(t, srv, "n_a", "vllm 0.8.5")
		n.advertiseEngine(
			protocol.NodeStateActive,
			"m-q4",
			1,
			"sha256:ok",
			protocol.EngineReport{
				Family:  "vllm",
				Version: "0.8.5",
				Mode:    protocol.EngineModeAttached,
			},
		)
		waitActive(t, h, "n_a")
		jobs := serveEvents(n, []string{"hi"}, protocol.UsageReport{}, "stop")

		resp := postChat(t, srv, chatBody("m-q4", "hi", true))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf(
				"attached below floor: status %d, want 200",
				resp.StatusCode,
			)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		select {
		case <-jobs:
		case <-time.After(2 * time.Second):
			t.Fatal("the attached node never saw the job")
		}
	})

	// Guild-built at the same hello build: the floor still gates.
	t.Run("guild-built gates", func(t *testing.T) {
		h, srv := newRelay(t)
		n := dialFakeNode(t, srv, "n_a", "mock")
		n.advertiseEngine(
			protocol.NodeStateActive,
			"m-q4",
			1,
			"sha256:ok",
			protocol.EngineReport{
				Family:  "mock-engine",
				Version: "b0",
				Mode:    protocol.EngineModeGuildBuilt,
			},
		)
		waitActive(t, h, "n_a")
		jobs := serveEvents(n, []string{"hi"}, protocol.UsageReport{}, "stop")

		resp := postChat(t, srv, chatBody("m-q4", "hi", true))
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf(
				"guild-built below floor: status %d, want 404 model_not_found",
				resp.StatusCode,
			)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		noJob(t, jobs, "the guild-built below-floor node took the job")
	})

	// No engine object at all (a pre-#83 beadle): guild-built is the
	// N−1 reading, and the floor gates as it always did.
	t.Run("absent engine object gates", func(t *testing.T) {
		h, srv := newRelay(t)
		n := dialFakeNode(t, srv, "n_a", "mock")
		n.advertiseDigest(protocol.NodeStateActive, "m-q4", 1, "sha256:ok")
		waitActive(t, h, "n_a")
		jobs := serveEvents(n, []string{"hi"}, protocol.UsageReport{}, "stop")

		resp := postChat(t, srv, chatBody("m-q4", "hi", true))
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf(
				"pre-#83 beadle below floor: status %d, want 404 model_not_found",
				resp.StatusCode,
			)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		noJob(t, jobs, "the no-engine-object node took the job")
	})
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
