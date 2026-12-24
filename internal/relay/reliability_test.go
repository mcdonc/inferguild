package relay_test

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// fakeReliability records the commitment tracker's feeds (#270):
// the jobs the node completed, the in-flight jobs its session end
// cut, and the session ends themselves.
type fakeReliability struct {
	mu           sync.Mutex
	served       []string
	interrupted  map[string]int
	disconnected map[string]int
}

func newFakeReliability() *fakeReliability {
	return &fakeReliability{
		interrupted:  make(map[string]int),
		disconnected: make(map[string]int),
	}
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

func (f *fakeReliability) Disconnected(nodeID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnected[nodeID]++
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

func (f *fakeReliability) disconnectedCount(nodeID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.disconnected[nodeID]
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

// waitDisconnected waits for a session end to land. Disconnected is
// the last feed onNodeDown sends, so its arrival proves the node-down
// pass ran to the end. The deadline is generous: the race detector's
// overhead makes the feeding goroutines slow.
func waitDisconnected(t *testing.T, f *fakeReliability, nodeID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f.disconnectedCount(nodeID) > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the tracker never heard node %s disconnect", nodeID)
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

// TestSessionEndFeedsDisconnected pins #270's session-end feed: a
// node whose session ends — even with no jobs in flight — closes the
// tracker's advertisement era. Without this feed the era never closes
// and the offline node's advertised time accrues forever.
func TestSessionEndFeedsDisconnected(t *testing.T) {
	f := newFakeReliability()
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Reliability = f
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	n.close() // the session ends; the era must close with it
	waitDisconnected(t, f, "n_a")
}

// TestServedJobIsNotCountedAsInterrupted pins #270's double-count
// guard: a job that received stream.done is the node's receipt, and
// a session end that follows must not also count it as interrupted.
//
// The renderer unregisters a job only after writing the final chunks
// to the client. Eight deltas of 800 KiB each, written to a client
// that never reads, back the renderer up mid-stream — the job is
// still tracked when the session ends, so the served-skip is the path
// under test, not an accident of timing. The node sends the deltas,
// then done, then closes: the hub's read loop processes the frames in
// order, so onFrame(done) sets the served flag before the close is
// detected and onNodeDown runs — same goroutine, no race. The
// renderer is a separate goroutine and cannot finish writing megabytes
// to an unread client in that window. waitDisconnected proves
// onNodeDown ran (it is the last feed it sends); the interrupted
// count must be zero by then.
func TestServedJobIsNotCountedAsInterrupted(t *testing.T) {
	f := newFakeReliability()
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Reliability = f
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	go func() {
		m := n.recvMaybe(2 * time.Second)
		job, ok := m.(*protocol.JobStart)
		if !ok {
			return
		}
		big := strings.Repeat("x", 800*1024)
		for i := 0; i < 8; i++ {
			n.send(&protocol.StreamDelta{Job: job.Job, Text: big})
		}
		n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
		n.close() // done is processed before the close is detected
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	_ = resp // the body is never read: the renderer backs up on it

	waitDisconnected(t, f, "n_a")
	if got := f.interruptedCount("n_a"); got != 0 {
		t.Fatalf("interrupted = %d, want 0 — the served job was counted "+
			"as interrupted", got)
	}
	if got := f.servedCount(); got != 1 {
		t.Fatalf("served = %d, want 1 — the receipt did not land", got)
	}
}
