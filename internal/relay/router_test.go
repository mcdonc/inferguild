package relay_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

// --- #277: the fresh pick orders candidates by the ad's own bench —
// --- the measured tok/s the capacity ad carries — fastest first,
// --- the node id breaking ties. The pin's economics survive
// --- unchanged: the first request takes the best hot node,
// --- follow-ups land home.

// dialBenchedNode dials nodeID, brings it active serving m-q4 with
// the given self-benchmark, and returns its job channel.
func dialBenchedNode(
	t *testing.T,
	h *hub.Hub,
	srv *httptest.Server,
	nodeID string,
	tokS float64,
) chan *protocol.JobStart {
	t.Helper()
	n := dialFakeNode(t, srv, nodeID)
	n.advertiseBench(protocol.NodeStateActive, "m-q4", 2, "sha256:ok", tokS)
	waitActive(t, h, nodeID)
	return serveEvents(n, []string{"hi"}, protocol.UsageReport{}, "stop")
}

// firstRequest sends the member's first request for m-q4 and expects
// a 200.
func firstRequest(t *testing.T, srv *httptest.Server) {
	t.Helper()
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}

// TestFreshPickFavorsTheFastestBench pins the ordering (#277): with
// no pin yet, the first request takes the node whose ad carries the
// faster bench for the model — even when the slower node sorts
// first in the registry. Interactive traffic concentrates on the
// strong rigs; the id order scatters it.
func TestFreshPickFavorsTheFastestBench(t *testing.T) {
	h, srv := startRelay(t, nil)
	// n_a sorts first by id but benchmarks slower.
	jobsA := dialBenchedNode(t, h, srv, "n_a", 10)
	jobsB := dialBenchedNode(t, h, srv, "n_b", 50)

	firstRequest(t, srv)
	select {
	case <-jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the fresh pick ignored the faster bench")
	}
	noJob(t, jobsA, "the slower node took the fresh pick")
}

// TestEqualBenchTieBreaksOnNodeID pins the deterministic half of
// #277: identical benches (here, equal rates) fall back to the node
// id order, so the scan stays testable and reproducible.
func TestEqualBenchTieBreaksOnNodeID(t *testing.T) {
	h, srv := startRelay(t, nil)
	jobsA := dialBenchedNode(t, h, srv, "n_a", 50)
	jobsB := dialBenchedNode(t, h, srv, "n_b", 50)

	firstRequest(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the tie did not break to the lower node id")
	}
	noJob(t, jobsB, "the tie broke to the wrong node")
}

// TestUnbenchedNodeSortsBelowBenched pins the unmeasured shape: a
// node whose ad carries no bench for the model (or one benched for
// a different model) ranks below every node with a measured rate —
// an unmeasured node is no faster than a slow one.
func TestUnbenchedNodeSortsBelowBenched(t *testing.T) {
	h, srv := startRelay(t, nil)
	// n_a sorts first by id and serves the model, but its bench
	// belongs to another model — for m-q4 it reads unbenched.
	nA := dialFakeNode(t, srv, "n_a")
	nA.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_c",
			TS:   time.Now().UTC(),
		},
		State: protocol.NodeStateActive,
		GPU:   protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Bench: map[string]float64{"m-other_tok_s": 99},
		Models: []protocol.ModelSlot{{
			ID: "m-q4", SlotsFree: 2, Digest: "sha256:ok",
			Assurance: protocol.AssuranceHashVerified,
		}},
		Queue: protocol.QueueReport{},
		Tiers: []string{"open"},
	})
	waitActive(t, h, "n_a")
	jobsA := serveEvents(nA, []string{"hi"}, protocol.UsageReport{}, "stop")
	jobsB := dialBenchedNode(t, h, srv, "n_b", 50)

	firstRequest(t, srv)
	select {
	case <-jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the unbenched node outranked the benched one")
	}
	noJob(t, jobsA, "the unbenched node took the fresh pick")
}

// TestPinSurvivesAFasterNodeArrival pins the pin's side of #277:
// once a session is pinned, a faster-benched node showing up later
// does not steal the follow-ups — the first request took the best
// hot node, and the follow-ups land home.
func TestPinSurvivesAFasterNodeArrival(t *testing.T) {
	h, srv := startRelay(t, nil)
	jobsA := dialBenchedNode(t, h, srv, "n_a", 10)

	firstRequest(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached the only node")
	}

	// A faster node arrives while the session is pinned.
	jobsB := dialBenchedNode(t, h, srv, "n_b", 50)

	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up left the pinned home")
	}
	noJob(t, jobsB, "the faster node stole the pinned session")
}

// --- #276: a node that routinely rejects sinks in the fresh pick —
// --- the rolling reject ratio, fed by the job.reject frames, weighs
// --- into the candidate order. The rejecting node never leaves the
// --- registry; it sinks behind the steady, and it serves its way
// --- back.

// freshMemberRelay starts a relay whose Identify mints a new member
// per request: every request scans afresh, and no pin carries one
// request's pick into the next phase of the test.
func freshMemberRelay(t *testing.T) (*hub.Hub, *httptest.Server) {
	t.Helper()
	var members atomic.Int64
	return startRelay(t, func(cfg *relay.Config) {
		cfg.Identify = func(*http.Request) (string, string, bool) {
			return fmt.Sprintf("mem%d", members.Add(1)), "", true
		}
	})
}

// chat200 sends one streaming request and expects the 200, drained.
func chat200(t *testing.T, srv *httptest.Server, why string) {
	t.Helper()
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d, want 200", why, resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}

// expectJob waits for one job.start through ch or fails the test.
func expectJob(t *testing.T, ch chan *protocol.JobStart, why string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: the job never arrived", why)
	}
}

// TestRoutineRejecterSinksBehindTheSteady pins #276's core: a node
// that routinely rejects its own ad sinks behind the steady node in
// the fresh pick — even with the faster bench and the id that sorts
// first. Three rejects of three concluded jobs is the hysteresis
// floor at a ratio of one; the fourth request takes the steady node
// directly, and the rejecter — still advertising, still in the
// registry — takes nothing.
func TestRoutineRejecterSinksBehindTheSteady(t *testing.T) {
	h, srv := freshMemberRelay(t)
	// n_a sorts first by id and benchmarks faster — but it refuses
	// every job it is sent.
	nA := dialFakeNode(t, srv, "n_a")
	nA.advertiseBench(protocol.NodeStateActive, "m-q4", 2, "sha256:ok", 100)
	waitActive(t, h, "n_a")
	jobsA := make(chan *protocol.JobStart, 32)
	go func() {
		for {
			m := nA.recvMaybe(8 * time.Second)
			if m == nil {
				return
			}
			job, ok := m.(*protocol.JobStart)
			if !ok {
				continue
			}
			jobsA <- job
			nA.send(&protocol.JobReject{Job: job.Job, Reason: "overloaded"})
		}
	}()
	jobsB := dialBenchedNode(t, h, srv, "n_b", 10)

	// Three requests: each scan leads with n_a (the faster bench),
	// each reject reroutes to n_b, each request answers 200. The
	// third reject is the hysteresis floor — three of three
	// concluded jobs rejected.
	for i := 1; i <= 3; i++ {
		chat200(t, srv, fmt.Sprintf("request %d", i))
		expectJob(t, jobsA, fmt.Sprintf("request %d's first attempt", i))
		expectJob(t, jobsB, fmt.Sprintf("request %d's reroute", i))
	}

	// The fourth request: n_a is a routine rejecter, so it sinks
	// behind n_b despite the faster bench — the scan takes n_b
	// directly, and n_a takes nothing.
	chat200(t, srv, "the fourth request")
	expectJob(t, jobsB, "the fourth request's pick")
	noJob(t, jobsA, "the routine rejecter took the fourth pick")
}

// TestTheSinkRecoversByServing pins #276's fade: the signal fades on
// the rolling window, and a node that fixed itself serves its way
// back. The rejecter sinks; the steady node goes down, and the
// rejecter — the only node left — serves four jobs, diluting its
// ratio under half. When the steady node returns, the recovered
// rejecter leads the scan again on its bench — the confession
// faded, and the registry never lost the node.
func TestTheSinkRecoversByServing(t *testing.T) {
	h, srv := freshMemberRelay(t)
	// n_a rejects its first three jobs, then serves.
	nA := dialFakeNode(t, srv, "n_a")
	nA.advertiseBench(protocol.NodeStateActive, "m-q4", 2, "sha256:ok", 100)
	waitActive(t, h, "n_a")
	jobsA := make(chan *protocol.JobStart, 32)
	var dispatched atomic.Int64
	go func() {
		for {
			m := nA.recvMaybe(8 * time.Second)
			if m == nil {
				return
			}
			job, ok := m.(*protocol.JobStart)
			if !ok {
				continue
			}
			jobsA <- job
			if dispatched.Add(1) <= 3 {
				nA.send(&protocol.JobReject{Job: job.Job, Reason: "overloaded"})
				continue
			}
			nA.send(&protocol.StreamDelta{Job: job.Job, Text: "hi"})
			nA.send(
				&protocol.StreamDone{Job: job.Job, FinishReason: "stop"},
			)
		}
	}()
	nB := dialFakeNode(t, srv, "n_b")
	nB.advertiseBench(protocol.NodeStateActive, "m-q4", 2, "sha256:ok", 10)
	waitActive(t, h, "n_b")
	jobsB := serveEvents(nB, []string{"hi"}, protocol.UsageReport{}, "stop")

	// Three rejects: n_a is a routine rejecter (3 of 3).
	for i := 1; i <= 3; i++ {
		chat200(t, srv, fmt.Sprintf("request %d", i))
		expectJob(t, jobsA, fmt.Sprintf("request %d's first attempt", i))
		expectJob(t, jobsB, fmt.Sprintf("request %d's reroute", i))
	}

	// The steady node goes down: the rejecter is the only node
	// left, and it serves — four serves dilute 3 rejects of 3 to
	// 3 of 7, under half.
	nB.close()
	waitOffline(t, h, "n_b")
	for i := 1; i <= 4; i++ {
		chat200(t, srv, fmt.Sprintf("recovery request %d", i))
		expectJob(t, jobsA, fmt.Sprintf("recovery request %d", i))
	}

	// The steady node returns. The recovered rejecter leads the
	// scan again on its faster bench — the fresh pick lands on n_a,
	// and the returned node takes nothing.
	nB = dialFakeNode(t, srv, "n_b")
	nB.advertiseBench(protocol.NodeStateActive, "m-q4", 2, "sha256:ok", 10)
	waitActive(t, h, "n_b")
	jobsB = serveEvents(nB, []string{"hi"}, protocol.UsageReport{}, "stop")

	chat200(t, srv, "the post-recovery request")
	expectJob(t, jobsA, "the recovered node's pick")
	noJob(t, jobsB, "the recovered node did not lead the scan")
}

// --- #269: the fresh pick discounts the ad's bench by the
// --- node's placement weight — the commitment tracker's measure
// --- of how the node has kept its promises. A flappy node's
// --- claimed capacity counts at a discount; the stable node
// --- wins the interactive traffic. The pin's economics survive
// --- unchanged: the discount orders fresh picks only.

// fakePlacement is the commitment tracker's placement read (#269)
// in memory: the test hands the weights a node's window earned.
type fakePlacement struct {
	mu      sync.Mutex
	weights map[string]float64
}

func (f *fakePlacement) PlacementWeights() map[string]float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]float64, len(f.weights))
	for k, v := range f.weights {
		out[k] = v
	}
	return out
}

// TestFlappyFastNodeLosesToStableSlowNode pins the discount's
// effect on the ordering: the fast node is flappy (weight 0.2),
// the slow node faithful (weight 1.0). The discounted claim —
// 50 × 0.2 = 10 — loses to the plain one (20 × 1.0 = 20), even
// though the flappy node sorts first by id and benchmarks faster:
// without the weight it would win (#277's shape). The interactive
// queue favors the node that keeps its promises.
func TestFlappyFastNodeLosesToStableSlowNode(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Placement = &fakePlacement{weights: map[string]float64{
			"n_a": 0.2, // flappy: most of its ad was an overclaim
			"n_b": 1.0, // faithful: the ad was the capacity
		}}
	})
	// n_a sorts first by id and benchmarks faster.
	jobsA := dialBenchedNode(t, h, srv, "n_a", 50)
	jobsB := dialBenchedNode(t, h, srv, "n_b", 20)

	firstRequest(t, srv)
	select {
	case <-jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the flappy node stole the pick from the stable one")
	}
	noJob(t, jobsA, "the discounted node took the fresh pick")
}

// TestUnknownNodeWeighsNeutral pins the unproven shape: a node
// missing from the weight map weighs neutral, so the discount
// cannot punish a node the tracker never measured. n_b is fast
// but discounted to 5; n_a is absent (neutral) and slower at 10 —
// the unmeasured node wins on the plain claim.
func TestUnknownNodeWeighsNeutral(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Placement = &fakePlacement{weights: map[string]float64{
			"n_b": 0.1,
		}}
	})
	jobsA := dialBenchedNode(t, h, srv, "n_a", 10)
	jobsB := dialBenchedNode(t, h, srv, "n_b", 50)

	firstRequest(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the discounted node outranked the neutral one")
	}
	noJob(t, jobsB, "the discounted node took the fresh pick")
}

// TestZeroWeightNodeStillRoutes pins the discount's limits: the
// weight is a placement input, not a gate. The only node serving
// the model weighs zero — it advertised capacity that was never
// on offer — and the request still lands there. The guild answers
// with what it has; the discount decides whom it prefers, not
// whom it may use.
func TestZeroWeightNodeStillRoutes(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Placement = &fakePlacement{weights: map[string]float64{
			"n_a": 0,
		}}
	})
	jobsA := dialBenchedNode(t, h, srv, "n_a", 50)

	firstRequest(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the zero-weight node refused the only request")
	}
}

// TestPinSurvivesADiscountedRival pins the pin's side of #269: the
// weight orders fresh picks only. n_a is pinned — the first request
// took it while it was the only candidate — and n_b arrives
// faithful, a fresh pick's winner: 20 × 1.0 beats 50 × 0.2. The
// follow-up must still land home; the discount never reaches the
// pin branch.
func TestPinSurvivesADiscountedRival(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Placement = &fakePlacement{weights: map[string]float64{
			"n_a": 0.2,
			"n_b": 1.0,
		}}
	})
	jobsA := dialBenchedNode(t, h, srv, "n_a", 50)
	firstRequest(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached n_a")
	}

	// n_b arrives while the session is pinned, and a fresh pick
	// would prefer it.
	jobsB := dialBenchedNode(t, h, srv, "n_b", 20)

	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up left the pinned home")
	}
	noJob(t, jobsB, "the pin branch weighed the rival")
}

// The nil-Placement shape is pinned by the #277 tests above:
// TestFreshPickFavorsTheFastestBench and friends wire no
// weigher, and the bench orders alone — the pre-#269 shape.
