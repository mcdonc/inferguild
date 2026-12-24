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
		{ID: "a"},
		{ID: "b"},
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

// TestReportCleanCooldownMechanics pins the cooldown clock's
// mechanics deterministically (#268), without the probe's timing:
// the clock starts at the first clean verdict, the report holds
// while the clock is young, fires once it is old, and is spent on
// firing — a re-report needs a fresh cooldown, never a stale
// clock's echo. This is the review's re-fire repro as a regression
// test: without the spend-on-fire, the last two verdicts would fire
// a second time against the aged clock.
func TestReportCleanCooldownMechanics(t *testing.T) {
	s := New(Config{Identity: "x", ProbeRecoverCount: 2, PauseCooldown: time.Hour})
	fired := 0
	s.cfg.OnRecovery = func() { fired++ }

	// reportClean's caller invariant: probeMu held.
	s.probeMu.Lock()
	s.reportClean() // clean #1: the clock starts; streak 1 < 2
	s.reportClean() // clean #2: streak complete; clock young — held
	s.probeMu.Unlock()
	if fired != 0 {
		t.Fatal("recovery fired while the cooldown was young")
	}

	// Age the clock past the cooldown: the next clean verdict
	// fires and spends it.
	s.mu.Lock()
	s.idleSince = time.Now().Add(-2 * time.Hour)
	s.mu.Unlock()
	s.probeMu.Lock()
	s.reportClean() // streak 3 >= 2; clock old — fires, clock spent
	s.reportClean() // fresh clock; streak 1 < 2 — held
	s.reportClean() // streak 2 >= 2; fresh clock young — held
	s.probeMu.Unlock()
	if fired != 1 {
		t.Fatalf("recovery re-fired on a spent clock: fired=%d", fired)
	}
}
