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

type pinWorld struct {
	hub          *hub.Hub
	srv          *httptest.Server
	nA, nB       *fakeNode
	jobsA, jobsB chan *protocol.JobStart
}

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

func noJob(t *testing.T, jobs chan *protocol.JobStart, why string) {
	t.Helper()
	select {
	case j := <-jobs:
		t.Fatalf("%s: job %s was dispatched anyway", why, j.Job)
	case <-time.After(150 * time.Millisecond):
	}
}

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

func TestPinnedHomeKeepsPinWhileFull(t *testing.T) {
	w := pinFixture(t, nil)

	w.nB.advertiseDigest(protocol.NodeStateActive, "m-q4", 0, "sha256:ok")
	waitAdvertised(t, w.hub, "n_b", "m-q4", 0)

	followUp(t, w.srv)
	select {
	case <-w.jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the full home's request never took the other node's capacity")
	}
	noJob(t, w.jobsB, "the full home took a job")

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

func TestColdHomeGetsNoDispatch(t *testing.T) {
	w := pinFixture(t, nil)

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

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)

	nA := dialFakeNode(t, srv, "n_a")
	nA.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	jobsA := serveEvents(nA, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp2 := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("rejected: status %d, want 503", resp2.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)

	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up went back to the node that refused")
	}
}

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

func firstRequest(t *testing.T, srv *httptest.Server) {
	t.Helper()
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}

func TestFreshPickFavorsTheFastestBench(t *testing.T) {
	h, srv := startRelay(t, nil)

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

func TestUnbenchedNodeSortsBelowBenched(t *testing.T) {
	h, srv := startRelay(t, nil)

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

func TestPinSurvivesAFasterNodeArrival(t *testing.T) {
	h, srv := startRelay(t, nil)
	jobsA := dialBenchedNode(t, h, srv, "n_a", 10)

	firstRequest(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached the only node")
	}

	jobsB := dialBenchedNode(t, h, srv, "n_b", 50)

	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up left the pinned home")
	}
	noJob(t, jobsB, "the faster node stole the pinned session")
}

func freshMemberRelay(t *testing.T) (*hub.Hub, *httptest.Server) {
	t.Helper()
	var members atomic.Int64
	return startRelay(t, func(cfg *relay.Config) {
		cfg.Identify = func(*http.Request) (string, string, bool) {
			return fmt.Sprintf("mem%d", members.Add(1)), "", true
		}
	})
}

func chat200(t *testing.T, srv *httptest.Server, why string) {
	t.Helper()
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d, want 200", why, resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}

func expectJob(t *testing.T, ch chan *protocol.JobStart, why string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: the job never arrived", why)
	}
}

func TestRoutineRejecterSinksBehindTheSteady(t *testing.T) {
	h, srv := freshMemberRelay(t)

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

	for i := 1; i <= 3; i++ {
		chat200(t, srv, fmt.Sprintf("request %d", i))
		expectJob(t, jobsA, fmt.Sprintf("request %d's first attempt", i))
		expectJob(t, jobsB, fmt.Sprintf("request %d's reroute", i))
	}

	chat200(t, srv, "the fourth request")
	expectJob(t, jobsB, "the fourth request's pick")
	noJob(t, jobsA, "the routine rejecter took the fourth pick")
}

func TestTheSinkRecoversByServing(t *testing.T) {
	h, srv := freshMemberRelay(t)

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

	for i := 1; i <= 3; i++ {
		chat200(t, srv, fmt.Sprintf("request %d", i))
		expectJob(t, jobsA, fmt.Sprintf("request %d's first attempt", i))
		expectJob(t, jobsB, fmt.Sprintf("request %d's reroute", i))
	}

	nB.close()
	waitOffline(t, h, "n_b")
	for i := 1; i <= 4; i++ {
		chat200(t, srv, fmt.Sprintf("recovery request %d", i))
		expectJob(t, jobsA, fmt.Sprintf("recovery request %d", i))
	}

	nB = dialFakeNode(t, srv, "n_b")
	nB.advertiseBench(protocol.NodeStateActive, "m-q4", 2, "sha256:ok", 10)
	waitActive(t, h, "n_b")
	jobsB = serveEvents(nB, []string{"hi"}, protocol.UsageReport{}, "stop")

	chat200(t, srv, "the post-recovery request")
	expectJob(t, jobsA, "the recovered node's pick")
	noJob(t, jobsB, "the recovered node did not lead the scan")
}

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

func TestFlappyFastNodeLosesToStableSlowNode(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Placement = &fakePlacement{weights: map[string]float64{
			"n_a": 0.2,
			"n_b": 1.0,
		}}
	})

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

	jobsB := dialBenchedNode(t, h, srv, "n_b", 20)

	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up left the pinned home")
	}
	noJob(t, jobsB, "the pin branch weighed the rival")
}
