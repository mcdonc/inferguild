package relay_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

type pinWorld struct {
	hub          *hub.Hub
	srv          *httptest.Server
	nA, nB       *fakeNode
	jobsA, jobsB chan *protocol.JobStart
}

func pinFixture(t *testing.T) *pinWorld {
	t.Helper()
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	w := &pinWorld{hub: h, srv: srv}
	w.nB = dialFakeNode(t, srv, "n_b")
	w.nB.advertiseDigest("m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_b")
	w.jobsB = serveEvents(w.nB, []string{"hi"}, protocol.UsageReport{})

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
	w.nA.advertiseDigest("m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	w.jobsA = serveEvents(w.nA, []string{"hi"}, protocol.UsageReport{})
	return w
}

// waitOffline polls the registry until nodeID shows disconnected.
func waitOffline(t *testing.T, h *hub.Hub, nodeID string) {
	t.Helper()
	testutil.Poll(
		t,
		fmt.Sprintf("node %s to go offline", nodeID),
		2*time.Second,
		func() bool {
			n, ok := h.Get(nodeID)
			return ok && !n.Connected
		},
	)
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
	testutil.Poll(
		t,
		fmt.Sprintf("node %s to advertise %s with free=%d", nodeID, model, free),
		2*time.Second,
		func() bool {
			n, ok := h.Get(nodeID)
			if !ok || n.Capacity == nil {
				return false
			}
			if free < 0 {
				for _, ms := range n.Capacity.Models {
					if ms.ID == model {
						return false
					}
				}
				return true
			}
			for _, ms := range n.Capacity.Models {
				if ms.ID == model && ms.SlotsFree == free {
					return true
				}
			}
			return false
		},
	)
}

func TestPinnedHomeKeepsPinWhileFull(t *testing.T) {
	w := pinFixture(t)

	w.nB.advertiseDigest("m-q4", 0, "sha256:ok")
	waitAdvertised(t, w.hub, "n_b", "m-q4", 0)

	followUp(t, w.srv)
	select {
	case <-w.jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the full home's request never took the other node's capacity")
	}
	noJob(t, w.jobsB, "the full home took a job")

	w.nB.advertiseDigest("m-q4", 2, "sha256:ok")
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
	w := pinFixture(t)

	w.nB.advertiseDigest("m-other", 2, "sha256:ok")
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
	w := pinFixture(t)

	followUp(t, w.srv)
	select {
	case <-w.jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the pinned node never saw the follow-up")
	}
	noJob(t, w.jobsA, "the follow-up ignored the pin")
}

func TestNodeDeathBreaksPinAndReroutes(t *testing.T) {
	w := pinFixture(t)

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
		"m-q4": {},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
		cfg.MaxAttempts = 1
	})
	nB := dialFakeNode(t, srv, "n_b")
	nB.advertiseDigest("m-q4", 2, "sha256:ok")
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
	nA.advertiseDigest("m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	jobsA := serveEvents(nA, []string{"hi"}, protocol.UsageReport{})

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
	n.advertiseBench(tokS)
	waitActive(t, h, nodeID)
	return serveEvents(n, []string{"hi"}, protocol.UsageReport{})
}

func firstRequest(t *testing.T, srv *httptest.Server) {
	t.Helper()
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}

// TestFreshPickTakesTheFirstNodeInIDOrder pins #537's pick: the
// scan reads the id order, and the ad's bench no longer moves a
// node. n_b claims five times n_a's rate and still waits.
func TestFreshPickTakesTheFirstNodeInIDOrder(t *testing.T) {
	h, srv := startRelay(t, nil)

	jobsA := dialBenchedNode(t, h, srv, "n_a", 10)
	jobsB := dialBenchedNode(t, h, srv, "n_b", 50)

	firstRequest(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the fresh pick skipped the first node in id order")
	}
	noJob(t, jobsB, "the faster bench stole the fresh pick")
}

func TestPinSurvivesASecondNodeArrival(t *testing.T) {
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
	noJob(t, jobsB, "the second node stole the pinned session")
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

// TestRoutineRejecterStillTakesThePick pins the post-#537 shape:
// the routine rejecter keeps the front of the scan — the id order,
// with the sink gone — and the reject reroute still delivers every
// job. The client sees 200s; the operator reads the pattern in the
// reject log line's ratio.
func TestRoutineRejecterStillTakesThePick(t *testing.T) {
	h, srv := freshMemberRelay(t)

	nA := dialFakeNode(t, srv, "n_a")
	nA.advertiseBench(100)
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

	for i := 1; i <= 4; i++ {
		chat200(t, srv, fmt.Sprintf("request %d", i))
		expectJob(t, jobsA, fmt.Sprintf("request %d's first attempt", i))
		expectJob(t, jobsB, fmt.Sprintf("request %d's reroute", i))
	}
}
