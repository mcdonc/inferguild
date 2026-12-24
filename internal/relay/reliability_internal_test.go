package relay

import (
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
)

// guardFake records the commitment feeds (#270) for the internal
// guard test. It counts the interrupted total and the session ends.
type guardFake struct {
	mu           sync.Mutex
	interrupted  int
	disconnected int
}

func (f *guardFake) Served(string) {}
func (f *guardFake) Interrupted(_ string, n int) {
	f.mu.Lock()
	f.interrupted += n
	f.mu.Unlock()
}
func (f *guardFake) Disconnected(string) {
	f.mu.Lock()
	f.disconnected++
	f.mu.Unlock()
}

func (f *guardFake) interruptedTotal() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.interrupted
}

func (f *guardFake) disconnectedTotal() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.disconnected
}

// TestOnNodeDownCountsOnlyUnservedJobs pins #270's served-job guard
// deterministically, without the renderer race the external test
// works around: a node-down with one served and one unserved job
// counts only the unserved one, kills only the unserved one, and
// still feeds the session end. The empty hub makes the unserved
// job's cancelAtNode a no-op (Send to an unknown node is
// ErrNodeOffline), so a regression that stops skipping the served
// job fails this test cleanly rather than panicking.
func TestOnNodeDownCountsOnlyUnservedJobs(t *testing.T) {
	f := &guardFake{}
	h := hub.New(hub.Config{})
	r := &Relay{
		cfg: Config{Hub: h, Reliability: f, Now: time.Now},
		hub: h,
		jobs: map[string]*job{
			"j-served": {
				id: "j-served", nodeID: "n1", dead: make(chan struct{}),
			},
			"j-unserved": {
				id: "j-unserved", nodeID: "n1", dead: make(chan struct{}),
			},
		},
		pins: map[pinKey]string{},
	}
	r.jobs["j-served"].served.Store(true)

	r.onNodeDown("n1")

	if got := f.interruptedTotal(); got != 1 {
		t.Errorf("interrupted = %d, want 1 — only the unserved job counts",
			got)
	}
	if served := r.jobs["j-served"]; served.reason.Load() != nil {
		t.Errorf("served job was killed: %q", *served.reason.Load())
	}
	if unserved := r.jobs["j-unserved"]; unserved.reason.Load() == nil {
		t.Errorf("unserved job was not killed")
	}
	if got := f.disconnectedTotal(); got != 1 {
		t.Errorf("disconnected = %d, want 1 — the session end should feed",
			got)
	}
}
