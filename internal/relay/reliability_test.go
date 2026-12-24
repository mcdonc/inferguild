package relay_test

import (
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// fakeReliability records the commitment tracker's feeds (#270):
// the jobs the node completed and the in-flight jobs its session
// end cut.
type fakeReliability struct {
	mu          sync.Mutex
	served      []string
	interrupted map[string]int
}

func newFakeReliability() *fakeReliability {
	return &fakeReliability{interrupted: make(map[string]int)}
}

func (f *fakeReliability) Served(nodeID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.served = append(f.served, nodeID)
}

func (f *fakeReliability) Interrupted(nodeID string, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrupted[nodeID] += count
}

func (f *fakeReliability) servedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.served)
}

func (f *fakeReliability) interruptedCount(nodeID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.interrupted[nodeID]
}

// waitServed waits for the receipt to land.
func waitServed(t *testing.T, f *fakeReliability) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if f.servedCount() > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the tracker never heard a receipt")
}

// TestCompletedJobFeedsTheTracker pins #270's receipt: a job the
// node completes (stream.done for a job the relay tracks) is the
// node's word that it finished the work, and the tracker hears it.
func TestCompletedJobFeedsTheTracker(t *testing.T) {
	f := newFakeReliability()
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Reliability = f
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	waitServed(t, f)
}

// TestNodeDeathFeedsInterruptions pins #270's interruption: a node
// that dies with jobs in flight ended the work, and the tracker
// hears the count. The jobs are doomed (§1.4) — the receipt never
// comes — so this is the only word the guild gets about them.
func TestNodeDeathFeedsInterruptions(t *testing.T) {
	f := newFakeReliability()
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Reliability = f
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobSeen := make(chan struct{})
	go func() {
		m := n.recvMaybe(2 * time.Second)
		if job, ok := m.(*protocol.JobStart); ok {
			_ = job
			close(jobSeen)
			n.close() // die before delivering anything
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	resp.Body.Close() // a dead node mid-stream is a 502

	<-jobSeen
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if f.interruptedCount("n_a") > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the tracker never heard an interruption")
}

// TestNoReliabilityWiredIsSilent pins the nil shape: the dispatch
// and the death run exactly as before, with nothing recorded.
func TestNoReliabilityWiredIsSilent(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — the nil tracker changes nothing",
			resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}
