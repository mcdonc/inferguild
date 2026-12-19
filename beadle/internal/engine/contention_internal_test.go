package engine

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// TestBaselineKeyedPerModelID pins the map's baseline keying (#81):
// ids sharing a URL learn separately — one id's samples must never
// move the baseline another id is judged against.
func TestBaselineKeyedPerModelID(t *testing.T) {
	s := New(Config{Identity: "x"})
	s.probeMu.Lock()
	defer s.probeMu.Unlock()

	a := s.baselineFor("http://u", "a")
	b := s.baselineFor("http://u", "b")
	if a == b {
		t.Fatal("two ids on one URL share a baseline")
	}
	a.sample(time.Millisecond)
	if b.ready() {
		t.Error("a's samples crossed into b's baseline")
	}
	if s.ttft[ttftKey{url: "http://u", id: "a"}] != a {
		t.Error("a's baseline is not stored under its own key")
	}
}

// TestProbeTargetPrunesStaleBaselines pins the baseline set's
// mirror rule: an id that left the verified serving set has its
// samples pruned at the next target pick, so a re-verified return
// is re-learned — never judged on stale history.
func TestProbeTargetPrunesStaleBaselines(t *testing.T) {
	s := New(Config{Identity: "x"})
	s.mu.Lock()
	s.endpoints = []endpoint{{baseURL: "http://u", models: []ModelSpec{
		{ID: "a", Parallel: 1},
		{ID: "b", Parallel: 1},
	}}}
	s.models = []protocol.ModelSlot{
		{ID: "a", SlotsFree: 1},
		{ID: "b", SlotsFree: 1},
	}
	s.mu.Unlock()

	s.probeMu.Lock()
	stale := s.baselineFor("http://gone", "z") // an id that left the set
	stale.sample(time.Millisecond)
	live := s.baselineFor("http://u", "a")
	live.sample(2 * time.Millisecond)

	if _, _, ok := s.probeTarget(); !ok {
		t.Fatal("probeTarget found no candidates")
	}
	s.probeMu.Unlock()

	if _, ok := s.ttft[ttftKey{url: "http://gone", id: "z"}]; ok {
		t.Error("the departed id's baseline survived the prune")
	}
	if _, ok := s.ttft[ttftKey{url: "http://u", id: "a"}]; !ok {
		t.Error("the serving id's baseline was pruned")
	}
}
