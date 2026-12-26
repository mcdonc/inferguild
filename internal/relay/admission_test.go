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

func TestAdmissionGateEvictsTheSlowPinnedHome(t *testing.T) {
	_, srv, nA, jobsB := admissionFixture(t, 1e9)
	jobsA := make(chan *protocol.JobStart, 8)
	serveDecodeJobs(nA, jobsA)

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

	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up never moved off the slow home")
	}
	noJob(t, jobsB, "the gated home took a job after all")

	followUp(t, srv)
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up did not stick to the node the session moved to")
	}
	noJob(t, jobsB, "the gated home took a job later")
}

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

func TestAdmissionHealthyHomeKeepsItsPins(t *testing.T) {
	_, srv, _, jobsB := admissionFixture(
		t,
		1,
	)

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
