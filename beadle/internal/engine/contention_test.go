package engine_test

import (
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/protocol"
)

// probeConfig extends urlConfig with the contention probe's
// injectable timings: ticks in milliseconds, the collapse floor low
// enough for the mock's per-token pace to cross it, and the recovery
// count. The mock's SetTokenDelay is the injected TTFT — the
// baseline is learned at one pace, the collapse is another.
func probeConfig(url string, mutate func(*engine.Config)) engine.Config {
	cfg := urlConfig(url)
	cfg.ProbeInterval = 15 * time.Millisecond
	cfg.ProbeFloor = time.Millisecond
	cfg.ProbeRecoverCount = 2
	cfg.RequestTimeout = 2 * time.Second
	cfg.ProbeTimeout = 2 * time.Second
	if mutate != nil {
		mutate(&cfg)
	}
	return cfg
}

// probeRecorder collects the probe's reports — the collapse and
// recovery callbacks main wires to the pause authority.
type probeRecorder struct {
	mu         sync.Mutex
	contention []string
	recoveries int
}

func (r *probeRecorder) contentionCB(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.contention = append(r.contention, reason)
}

func (r *probeRecorder) recoveryCB() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recoveries++
}

func (r *probeRecorder) counts() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.contention), r.recoveries
}

// waitActive waits for the supervisor to advertise active — the
// baseline-learning precondition: the node is serving.
func waitActive(t *testing.T, s *engine.Supervisor) {
	t.Helper()
	poll(t, "node active (baseline learning precondition)", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
}

// TestProbeCollapseAutoPauses is the acceptance the issue pins: with
// the mock engine's time-to-first-token injected slow after the
// baseline is learned, the probe reports contention within the
// configured window — milliseconds, not ~30s — and no recovery is
// reported while the load stays.
func TestProbeCollapseAutoPauses(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond) // the pace the baseline learns
	rec := &probeRecorder{}
	s := engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.OnContention = rec.contentionCB
		c.OnRecovery = rec.recoveryCB
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	e.SetTokenDelay(400 * time.Millisecond) // foreign load: TTFT collapse

	poll(t, "contention reported", 2*time.Second, func() bool {
		n, _ := rec.counts()
		return n >= 1
	})
	if n, r := rec.counts(); r != 0 {
		t.Fatalf("recovery reported while collapsed: contention=%d recovery=%d", n, r)
	}
}

// TestProbeRecoveryAutoResumes is the other half of the pinned
// acceptance: after a collapse report (wired to the pause it
// triggers, as main wires it), the pace returning to baseline
// brings the recovery report — the reading that ends the auto
// pause.
func TestProbeRecoveryAutoResumes(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond)
	rec := &probeRecorder{}
	var s *engine.Supervisor
	s = engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.OnContention = func(reason string) {
			rec.contentionCB(reason)
			s.Pause(reason, true) // the authority's effect, as main wires it
		}
		c.OnRecovery = rec.recoveryCB
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	e.SetTokenDelay(400 * time.Millisecond)
	poll(t, "contention reported and auto-paused", 2*time.Second, func() bool {
		n, _ := rec.counts()
		return n >= 1 && stateIs(s, protocol.NodeStatePaused)
	})
	e.SetTokenDelay(3 * time.Millisecond) // the coast clears
	poll(t, "recovery reported", 2*time.Second, func() bool {
		_, r := rec.counts()
		return r >= 1
	})
}

// TestManualPauseParksProbe is the stickiness acceptance at the
// supervisor's level: a manual pause (auto=false) stops the probe
// entirely — no contention report, no recovery report, however the
// engine's pace moves. Probe readings never lift what the member
// set by hand.
func TestManualPauseParksProbe(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond)
	rec := &probeRecorder{}
	s := engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.OnContention = rec.contentionCB
		c.OnRecovery = rec.recoveryCB
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	s.Pause("beadle pause requested", false)
	poll(t, "paused advertised", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStatePaused)
	})
	e.SetTokenDelay(400 * time.Millisecond)
	time.Sleep(60 * time.Millisecond) // several probe ticks pass while paused
	e.SetTokenDelay(3 * time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	if n, r := rec.counts(); n != 0 || r != 0 {
		t.Fatalf("manual pause did not park the probe: contention=%d recovery=%d", n, r)
	}
}

// TestPauseAdvertisementHoldsFacts pins what the paused
// advertisement says in URL mode: state paused, the external
// engine's models still listed (it is not ours to unload), the
// benchmark retired — and resume returns to active only after the
// startup path re-proves the engine.
func TestPauseAdvertisementHoldsFacts(t *testing.T) {
	_, srv := startMock(t, nil)
	s := engine.New(probeConfig(srv.URL, nil))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	s.Pause("member said stop", false)
	poll(t, "paused after pause", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStatePaused)
	})
	c := s.Capacity()
	if len(c.Models) != 1 || c.Models[0].ID != testModel {
		t.Fatalf("paused URL-mode ad dropped the external engine's models: %+v", c.Models)
	}
	if len(c.Bench) != 0 {
		t.Fatalf("paused ad kept a benchmark: %+v", c.Bench)
	}

	s.Resume()
	poll(t, "active after resume", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
}

// TestProbeStaysOffBusySlots pins the placement rule behaviorally:
// with every slot busy (a serving engine's shape, injected through
// /slots), the probe stops generating — its own queue wait must
// never read as foreign load. The stats counter moves while slots
// are free, then holds.
func TestProbeStaysOffBusySlots(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(time.Millisecond)
	s := engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		// Recovery wired but contention parked: a busy-slot skip is
		// silence, not a verdict either way.
		c.OnRecovery = func() {}
		c.OnContention = func(string) {}
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	poll(t, "probe generating while slots free", 2*time.Second, func() bool {
		return e.Stats().Started >= 3
	})
	e.SetSlotsBusy(2) // both slots of mock-8b-q4 busy serving
	time.Sleep(80 * time.Millisecond)
	busy := e.Stats().Started
	time.Sleep(80 * time.Millisecond)
	if got := e.Stats().Started; got != busy {
		t.Fatalf("probe generated onto busy slots: %d → %d", busy, got)
	}
}

// TestUnwiredProbeTouchesNothing pins the idle guarantee's other
// half: with no probe wired (no authority behind it), the tick makes
// no generation requests at all — the mock's started counter holds
// at the benchmark's.
func TestUnwiredProbeTouchesNothing(t *testing.T) {
	e, srv := startMock(t, nil)
	s := engine.New(probeConfig(srv.URL, nil)) // OnContention/OnRecovery nil
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	before := e.Stats().Started
	time.Sleep(80 * time.Millisecond) // several probe ticks
	if got := e.Stats().Started; got != before {
		t.Fatalf("unwired probe generated: %d → %d", before, got)
	}
}
