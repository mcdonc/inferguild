package relay_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// #380 end to end: the advertisement's free count alone let a burst
// dispatch past a node's real headroom, and the engine's 429 leaked
// to clients as 502 (#379). The relay now counts dispatched-not-
// terminal jobs per node, and a burst beyond a node's advertised
// headroom is answered the honest 503 overloaded — the retry-later
// answer #294's classifier already defined — instead of dispatched
// to a node that cannot take the job.

// TestBurstBeyondSlotsAnswersOverloaded is the issue's scenario: one
// node advertising one slot, a burst past it. The first request takes
// the slot and holds it; the rest of the burst must be answered 503
// overloaded without ever reaching the node. When the held job
// finishes, its slot comes back and the next request routes.
func TestBurstBeyondSlotsAnswersOverloaded(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	// The node takes the first job and holds it — no delta, no done —
	// until the test releases it; every job after that completes.
	started := make(chan *protocol.JobStart, 1)
	release := make(chan struct{})
	go func() {
		m := n.recvMaybe(5 * time.Second)
		job, _ := m.(*protocol.JobStart)
		if job == nil {
			return
		}
		started <- job
		<-release
		complete(t, n, job.Job)
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			job, ok := m.(*protocol.JobStart)
			if !ok {
				continue
			}
			complete(t, n, job.Job)
		}
	}()

	// The first request: the stream handler writes nothing until the
	// node answers, so it runs beside the burst rather than before it.
	resp1 := make(chan *http.Response, 1)
	go func() {
		resp1 <- postChat(t, srv, chatBody("m-q4", "hi", true))
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached the node")
	}

	// The burst: three more requests against one held slot. Each must
	// be the honest 503 — not a dispatch, not the 404 that means
	// "never".
	for i := 0; i < 3; i++ {
		resp := postChat(t, srv, chatBody("m-q4", "hi", false))
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf(
				"burst request %d: status %d, want 503 overloaded",
				i, resp.StatusCode,
			)
		}
		_, typ, code := errorEnvelope(t, resp)
		if code != "overloaded" || typ != "server_error" {
			t.Fatalf(
				"burst envelope = %q/%q, want overloaded/server_error",
				code, typ,
			)
		}
	}
	if m := n.recvMaybe(150 * time.Millisecond); m != nil {
		if _, ok := m.(*protocol.JobStart); ok {
			t.Fatal("the burst dispatched a job to a full node")
		}
	}

	// The held job finishes: its slot comes back.
	close(release)
	first := <-resp1
	if first.StatusCode != http.StatusOK {
		t.Fatalf("held request: status %d, want 200", first.StatusCode)
	}
	if _, err := io.Copy(io.Discard, first.Body); err != nil {
		t.Fatalf("drain held request: %v", err)
	}

	followUp(t, srv)
}

// TestNodeDeathReleasesTheCount pins the accounting's other half: a
// node that dies with a job in flight must not carry the count into
// its next session. The dead job's exit frees the slot — jobDead
// unregisters before it answers the client — and the reconnected
// node advertises into a clean count.
func TestNodeDeathReleasesTheCount(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	started := make(chan *protocol.JobStart, 1)
	go func() {
		m := n.recvMaybe(5 * time.Second)
		job, _ := m.(*protocol.JobStart)
		if job != nil {
			started <- job
		}
	}()
	resp1 := make(chan *http.Response, 1)
	go func() {
		resp1 <- postChat(t, srv, chatBody("m-q4", "hi", true))
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached the node")
	}

	// The node dies with the job in flight. jobDead unregisters the
	// job before it answers the client, so the count is back by the
	// time the dead request's response arrives.
	n.close()
	waitOffline(t, h, "n_a")
	dead := <-resp1
	_, _ = io.Copy(io.Discard, dead.Body)

	n2 := dialFakeNode(t, srv, "n_a")
	n2.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	jobs := serveEvents(n2, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"after reconnect: status %d, want 200 — the dead job's "+
				"count must not block the node",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the reconnected node never took the job")
	}
}

// complete answers one job the way a serving node does.
func complete(t *testing.T, n *fakeNode, jobID string) {
	t.Helper()
	n.send(&protocol.StreamDelta{Job: jobID, Text: "hi"})
	n.send(&protocol.StreamDone{
		Job: jobID, FinishReason: "stop", UsageReport: protocol.UsageReport{},
	})
}
