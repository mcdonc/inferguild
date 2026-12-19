package relay_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #62: the admission gate over a real hub and relay — a node
// --- whose measured decode rate sits below the model's tier floor
// --- loses its session pins; a cold node is never gated; a
// --- healthy node keeps its pins indefinitely.

// serveDecodeJobs answers every job.start with a first delta, then
// decode deltas spaced a couple of milliseconds apart — a stream
// the relay can measure. Each job carries 32 decode tokens (four
// 32-byte deltas at one token per four bytes); the first delta's
// byte is the excluded prefill-shaped half. Exactly one reader per
// node connection: the fixture's reader owns n_b for the test's
// whole life.
func serveDecodeJobs(n *fakeNode, seen chan *protocol.JobStart) {
	go func() {
		for {
			m := n.recvMaybe(4 * time.Second)
			if m == nil {
				return
			}
			job, ok := m.(*protocol.JobStart)
			if !ok {
				continue
			}
			seen <- job
			n.send(&protocol.StreamDelta{Job: job.Job, Text: "x"})
			for i := 0; i < 4; i++ {
				time.Sleep(2 * time.Millisecond)
				n.send(
					&protocol.StreamDelta{
						Job:  job.Job,
						Text: string(make([]byte, 32)),
					},
				)
			}
			n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
		}
	}()
}

// admissionFixture brings up n_b serving m-q4 under a tier floor,
// gives it the first request over a measurable decode stream (the
// pin forms there, and that job leaves the first sample), then
// brings up n_a — which sorts first — advertising the same model.
// n_a has no reader: the test attaches exactly one.
func admissionFixture(
	t *testing.T,
	floor float64,
) (*hub.Hub, *httptest.Server, *fakeNode, chan *protocol.JobStart) {
	t.Helper()
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {digest: "sha256:ok", hasFloor: true, floor: floor},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	nB := dialFakeNode(t, srv, "n_b")
	nB.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_b")
	jobsB := make(chan *protocol.JobStart, 8)
	serveDecodeJobs(nB, jobsB)

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case <-jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached n_b")
	}

	nA := dialFakeNode(t, srv, "n_a")
	nA.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	return h, srv, nA, jobsB
}

// TestAdmissionGateEvictsTheSlowPinnedHome pins the eviction: with
// the floor far above what any honest stream measures, the pinned
// home serves until the hysteresis is full — three measured jobs —
// and the next request routes elsewhere. The pin does not come
// back: a gated node stops attracting pins, and the node the
// session moved to keeps serving while it measures honestly.
func TestAdmissionGateEvictsTheSlowPinnedHome(t *testing.T) {
	_, srv, nA, jobsB := admissionFixture(t, 1e9)
	jobsA := make(chan *protocol.JobStart, 8)
	serveDecodeJobs(nA, jobsA)

	// Two follow-ups land home: one sample then two — the
	// hysteresis floor is three, so nothing is judged yet.
	for i := 0; i < 2; i++ {
		followUp(t, srv)
		select {
		case <-jobsB:
		case <-time.After(2 * time.Second):
			t.Fatalf("follow-up %d never reached the pinned home", i+1)
		}
		noJob(
			t,
			jobsA,
			"the healthy backup took a job while the home was still admitted",
		)
	}

	// The third follow-up is the eviction: the hysteresis is full
	// (the setup job left the first sample, each follow-up another),
	// so the gate fires on this pick and the session moves.
	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up never moved off the slow home")
	}
	noJob(t, jobsB, "the gated home took a job after all")

	// The new home keeps the session: it measures honestly, far
	// under a floor only genuine slowness can meet, for as long as
	// this test watches.
	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up did not stick to the node the session moved to")
	}
	noJob(t, jobsB, "the gated home took a job later")
}

// TestAdmissionColdNodeIsNeverGated pins the cold-start rule: a
// node with no recent samples routes even under a floor nothing
// could meet — the first job after idle must be allowed to measure.
func TestAdmissionColdNodeIsNeverGated(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {digest: "sha256:ok", hasFloor: true, floor: 1e9},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	jobs := serveEvents(n, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"status %d, want 200 — a cold node must be allowed to measure",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the cold node never saw the job")
	}
}

// TestAdmissionHealthyHomeKeepsItsPins pins the other half of the
// issue's acceptance: a node measuring above the floor keeps its
// session pins indefinitely, whatever the gate is watching.
func TestAdmissionHealthyHomeKeepsItsPins(t *testing.T) {
	_, srv, _, jobsB := admissionFixture(
		t,
		1,
	) // 1 tok/s: any real stream clears it

	for i := 0; i < 5; i++ {
		followUp(t, srv)
		select {
		case <-jobsB:
		case <-time.After(2 * time.Second):
			t.Fatalf("follow-up %d never reached the healthy home", i+1)
		}
	}
}

// TestAdmissionGateMeasuresATimeoutNode pins the timeout-path
// mechanism (the review's buffered-path hole): a stream:false job
// that never completes still files its partial production as a
// sample — a timeout is a measurement, not a silence. The node here
// bursts then wedges, so its filed samples are fast and eviction
// comes from the fixture's everything-gates floor; the steadily-slow
// producer's eviction is the tracker tests' arithmetic. What this
// pins is that the timeout path measures at all, so a real slow
// node's timeouts count toward the same hysteresis.
func TestAdmissionGateMeasuresATimeoutNode(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {digest: "sha256:ok", hasFloor: true, floor: 1e9},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
		cfg.JobTimeout = 200 * time.Millisecond
	})

	// The home: a decode stream's worth of deltas, then silence —
	// never a done, so every buffered job hits the timeout.
	nB := dialFakeNode(t, srv, "n_b")
	nB.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_b")
	jobsB := make(chan *protocol.JobStart, 8)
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
			jobsB <- job
			nB.send(&protocol.StreamDelta{Job: job.Job, Text: "x"})
			for i := 0; i < 4; i++ {
				time.Sleep(2 * time.Millisecond)
				nB.send(
					&protocol.StreamDelta{
						Job:  job.Job,
						Text: string(make([]byte, 32)),
					},
				)
			}
		}
	}()

	// The pin forms on n_b with the first timed-out request, and two
	// more requests fill the hysteresis. Each answers 502.
	for i := 0; i < 3; i++ {
		resp := postChat(t, srv, chatBody("m-q4", "hi", false))
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf(
				"request %d: status %d, want 502 (the node never finishes)",
				i+1,
				resp.StatusCode,
			)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		select {
		case <-jobsB:
		case <-time.After(2 * time.Second):
			t.Fatalf("request %d never reached the home", i+1)
		}
	}

	// The gate has its evidence from the timeouts. The compliant
	// backup takes the next request; the stalled home sees nothing.
	nA := dialFakeNode(t, srv, "n_a")
	nA.advertiseDigest(protocol.NodeStateActive, "m-q4", 2, "sha256:ok")
	waitActive(t, h, "n_a")
	jobsA := serveEvents(nA, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"after eviction: status %d, want 200 from the backup",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the request never moved off the always-times-out home")
	}
	noJob(t, jobsB, "the stalled home took a job after all")
}
