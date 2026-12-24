package engine_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/internal/mockengine"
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
	// The re-advertise cooldown (#268) shrunk to a few ticks, so
	// the recovery tests run in milliseconds; the hold tests
	// lengthen it through mutate.
	cfg.PauseCooldown = 50 * time.Millisecond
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
	poll(
		t,
		"node active (baseline learning precondition)",
		2*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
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
		t.Fatalf(
			"recovery reported while collapsed: contention=%d recovery=%d",
			n,
			r,
		)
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
	s.Pause("guild pause requested", false)
	poll(t, "paused advertised", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStatePaused)
	})
	e.SetTokenDelay(400 * time.Millisecond)
	time.Sleep(60 * time.Millisecond) // several probe ticks pass while paused
	e.SetTokenDelay(3 * time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	if n, r := rec.counts(); n != 0 || r != 0 {
		t.Fatalf(
			"manual pause did not park the probe: contention=%d recovery=%d",
			n,
			r,
		)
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
		t.Fatalf(
			"paused URL-mode ad dropped the external engine's models: %+v",
			c.Models,
		)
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

// TestProbeSkipsUnverifiedInGroup pins the fail-closed gate on the
// grouped-endpoint shape (#81): a Radiance group holding an
// unverified id beside a verified one must never see the probe
// generate against the unverified id — the old code returned the
// endpoint's first model, which here is the unverified one, and the
// probe measured (and could auto-pause on) a model the catalog
// refuses.
func TestProbeSkipsUnverifiedInGroup(t *testing.T) {
	e, _ := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{
			{ID: secondModel, Parallel: 2},
			{ID: testModel, Parallel: 2},
		}
	})
	var unverified, verified atomic.Int64
	counting := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/chat/completions" {
				var body struct {
					Model string `json:"model"`
				}
				b, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(b))
				_ = json.Unmarshal(b, &body)
				if body.Model == secondModel {
					unverified.Add(1)
				} else if body.Model == testModel {
					verified.Add(1)
				}
			}
			e.Handler().ServeHTTP(w, r)
		}),
	)
	t.Cleanup(counting.Close)

	cfg := probeConfig(counting.URL, nil)
	cfg.Models = []engine.ModelSpec{
		{ID: secondModel}, // the group's first id: unverified
		{ID: testModel},
	}
	cfg.Verifier = newStubVerifier(
		testModel,
	) // the catalog vouches for one id only
	cfg.OnContention = func(string) {}
	cfg.OnRecovery = func() {}
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	defer stop()

	poll(t, "the probe measuring the verified id", 2*time.Second, func() bool {
		return verified.Load() >= 3
	})
	if got := unverified.Load(); got != 0 {
		t.Fatalf("probe generated %d times against the unverified id", got)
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

// TestManualPauseUpgradesAuto is the review's blocking finding: a
// member's `guild pause` landing on top of a probe pause must turn
// the stop manual at the engine half too — the probe parks (no
// recovery fires however the pace recovers), and only Resume ends
// it. Before the fix, the supervisor's Pause early-returned on the
// second call, the kind stayed auto, and recovery reports kept
// firing under the member's manual stop.
func TestManualPauseUpgradesAuto(t *testing.T) {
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

	// The member's command, on top of the probe's pause.
	s.Pause("guild pause requested", false)
	e.SetTokenDelay(
		3 * time.Millisecond,
	) // the coast clears under a manual stop
	time.Sleep(300 * time.Millisecond) // readings that must not lift it
	if _, r := rec.counts(); r != 0 {
		t.Fatal("recovery fired under a manual pause upgraded from auto")
	}
	if !stateIs(s, protocol.NodeStatePaused) {
		t.Fatal("manual upgrade did not hold the pause")
	}

	s.Resume()
	poll(t, "active after resume", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
}

// TestProbeTimeoutIsCollapse pins the review's blocking finding's
// other half: a probe that cannot finish within its budget is the
// deepest collapse — foreign load heavy enough to push one token
// past the timeout must trigger contention, not become invisible
// (the old error path reset the baseline and reported nothing).
func TestProbeTimeoutIsCollapse(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond)
	rec := &probeRecorder{}
	s := engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.ProbeTimeout = 250 * time.Millisecond
		c.OnContention = rec.contentionCB
		c.OnRecovery = rec.recoveryCB
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	poll(t, "baseline learned (probes sampled)", 2*time.Second, func() bool {
		return e.Stats().Started >= 4
	})
	// So heavy the probe cannot finish: every generation exceeds the
	// probe's own budget.
	e.SetTokenDelay(3 * time.Second)
	poll(
		t,
		"contention reported from the timeout alone",
		2*time.Second,
		func() bool {
			n, _ := rec.counts()
			return n >= 1
		},
	)
}

// TestEngineFlapDoesNotFalseRecover pins the review's false-recovery
// repro: while auto-paused under collapsed pace, an engine flap (a
// probe error) must not reset the baseline — the probes that follow
// at the still-collapsed pace keep judging against the warm
// baseline (the first is a re-warm), and no recovery fires. Before
// the fix the flap reset the baseline, the collapsed pace was
// re-learned as "normal", and the node resumed under foreign load.
func TestEngineFlapDoesNotFalseRecover(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond)
	rec := &probeRecorder{}
	var s *engine.Supervisor
	s = engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.OnContention = func(reason string) {
			rec.contentionCB(reason)
			s.Pause(reason, true)
		}
		c.OnRecovery = rec.recoveryCB
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	e.SetTokenDelay(400 * time.Millisecond)
	poll(t, "auto-paused under the collapse", 2*time.Second, func() bool {
		n, _ := rec.counts()
		return n >= 1 && stateIs(s, protocol.NodeStatePaused)
	})

	// The flap: the engine breaks (probes error) and comes back at
	// the SAME collapsed pace. The baseline must survive it.
	e.SetGenerating(false)
	time.Sleep(60 * time.Millisecond)
	e.SetGenerating(true)
	time.Sleep(400 * time.Millisecond) // several probes at the collapsed pace
	if _, r := rec.counts(); r != 0 {
		t.Fatal("recovery fired from a flap under collapsed pace")
	}
	if !stateIs(s, protocol.NodeStatePaused) {
		t.Fatal("pause did not survive the flap")
	}

	// The real recovery still works after all that.
	e.SetTokenDelay(3 * time.Millisecond)
	poll(
		t,
		"recovery after the pace truly recovers",
		2*time.Second,
		func() bool {
			_, r := rec.counts()
			return r >= 1
		},
	)
}

// TestPausedAdDropsInflightBench pins the review's third finding: a
// benchmark in flight when the pause lands must not write its
// result — the paused advertisement carries no bench (the pause
// retired it), and a resumed node re-proves itself before active.
// Before the fix the racing bench landed and the ad kept a rate.
func TestPausedAdDropsInflightBench(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond)
	cfg := probeConfig(srv.URL, nil)
	cfg.BenchInterval = 60 * time.Millisecond
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	// Slow the engine so one benchmark runs long enough that the
	// pause provably lands mid-flight: a bench (50 tokens at 40ms)
	// runs ~2s, benches retry every 60ms, and only one runs at a
	// time — after 500ms one is certainly in its middle. The probe
	// (1 token) is unaffected below its collapse threshold.
	e.SetTokenDelay(40 * time.Millisecond)
	time.Sleep(500 * time.Millisecond)
	s.Pause("member said stop", false)
	poll(t, "paused", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStatePaused)
	})
	// The in-flight benchmark completes within its remaining ~2s
	// (a bench is 50 tokens at 40ms, and at most 2s of it can be
	// left when the pause lands); the write — if the bug is back —
	// happens at that completion, so wait past the worst case and
	// then judge the advertisement.
	time.Sleep(2500 * time.Millisecond)
	if c := s.Capacity(); len(c.Bench) != 0 {
		t.Fatalf("paused advertisement kept a bench: %+v", c.Bench)
	}
}

// TestFreshSlotReadGatesProbe pins the placement rule's teeth: the
// probe takes its own /slots reading at probe time, so a slot that
// went busy after the health probe's cached answer still keeps the
// probe off it. The health interval here is deliberately slow —
// the cached answer stays "free" for the whole check, and only the
// fresh read can explain the silence.
func TestFreshSlotReadGatesProbe(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(time.Millisecond)
	cfg := probeConfig(srv.URL, func(c *engine.Config) {
		c.OnContention = func(string) {}
		c.OnRecovery = func() {}
	})
	cfg.HealthInterval = 400 * time.Millisecond // the cache stays stale
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	poll(
		t,
		"probe generating while slots are free",
		2*time.Second,
		func() bool {
			return e.Stats().Started >= 3
		},
	)
	e.SetSlotsBusy(2) // busy, while the cached answer still says free
	time.Sleep(150 * time.Millisecond)
	busy := e.Stats().Started
	time.Sleep(150 * time.Millisecond)
	if got := e.Stats().Started; got != busy {
		t.Fatalf(
			"probe generated onto a slot the fresh read says is busy: %d → %d",
			busy,
			got,
		)
	}
}

// TestWarmupTimeoutIsBounded pins the round-2 delta's finding: a
// warm-up probe that times out is retried at most once — the second
// consecutive timeout takes the collapse verdict. Without the
// bound, an auto-paused reload attempt under timeout-level foreign
// load would never re-park (warm-up absorbing every timeout
// forever), and the heaviest load would hold VRAM the longest.
func TestWarmupTimeoutIsBounded(t *testing.T) {
	// Literal mode (one token per completion) so the collapsed pace
	// never leaves a 50-token benchmark sleeping through cleanup: the
	// timeouts under test are the probe's own.
	e, srv := startMock(t, func(c *mockengine.Config) { c.Literal = "x" })
	e.SetTokenDelay(3 * time.Millisecond)
	rec := &probeRecorder{}
	var s *engine.Supervisor
	s = engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.ProbeTimeout = 150 * time.Millisecond
		c.OnContention = func(reason string) {
			rec.contentionCB(reason)
			s.Pause(reason, true)
		}
		c.OnRecovery = rec.recoveryCB
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	// The baseline must be learned before the load lands: a collapse
	// verdict judges elapsed time against it, and under timeout-level
	// load no probe ever succeeds enough to learn one.
	poll(t, "baseline learned (probes sampled)", 2*time.Second, func() bool {
		return e.Stats().Started >= 4 // the benchmark plus 3+ probes
	})
	// Timeout-level load: the active-state verdict fires on the
	// first judged timeout.
	e.SetTokenDelay(3 * time.Second)
	poll(t, "first contention from the timeout", 2*time.Second, func() bool {
		n, _ := rec.counts()
		return n >= 1 && stateIs(s, protocol.NodeStatePaused)
	})

	// Resume sets warm-up (a lifetime boundary); the probes that
	// follow time out as warm-ups. The first is absorbed; the second
	// must be judged — a fresh active-state contention report, not
	// silence. (While auto-paused a judged collapse re-parks instead
	// of reporting, so the verdict is asserted through the resumed
	// state; the retry logic is the same code either way.)
	s.Resume()
	poll(
		t,
		"second contention once the warm-up retry is spent",
		3*time.Second,
		func() bool {
			n, _ := rec.counts()
			return n >= 2
		},
	)
	if _, r := rec.counts(); r != 0 {
		t.Fatal("recovery reported under timeout-level load")
	}
}

// TestRecoveryHoldsForCooldown pins the hold on re-entry (#268):
// after a preemption, the recovery report waits for the cooldown.
// The streak completes quickly — two clean probes — but the report
// fires only once the machine has been idle for the full cooldown.
// The node does not re-advertise capacity it may immediately
// withdraw again.
func TestRecoveryHoldsForCooldown(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond)
	rec := &probeRecorder{}
	var s *engine.Supervisor
	s = engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.PauseCooldown = 300 * time.Millisecond
		c.OnContention = func(reason string) {
			rec.contentionCB(reason)
			s.Pause(reason, true) // the authority's effect, as main wires it
		}
		c.OnRecovery = rec.recoveryCB
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	e.SetTokenDelay(400 * time.Millisecond) // foreign load: TTFT collapse
	poll(t, "contention reported and auto-paused", 2*time.Second, func() bool {
		n, _ := rec.counts()
		return n >= 1 && stateIs(s, protocol.NodeStatePaused)
	})

	e.SetTokenDelay(3 * time.Millisecond) // the coast clears
	// Half a cooldown after the pace recovered, the streak is
	// complete but the clock has not run: no recovery report.
	time.Sleep(150 * time.Millisecond)
	if _, r := rec.counts(); r != 0 {
		t.Fatal("recovery fired before the cooldown ran")
	}
	// Past the cooldown with the machine idle: the report fires.
	poll(t, "recovery after the cooldown", 2*time.Second, func() bool {
		_, r := rec.counts()
		return r >= 1
	})
}

// TestReclaimRestartsCooldown pins the issue's economics (#268):
// every take-back of the GPU restarts the cooldown clock. The
// machine goes quiet, is reclaimed, goes quiet again — and the
// second recovery waits a full cooldown from the second quieting,
// even though the first cooldown already ran. Pause/resume cycling
// costs a cooldown's worth of advertising each cycle.
func TestReclaimRestartsCooldown(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond)
	rec := &probeRecorder{}
	var s *engine.Supervisor
	s = engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.PauseCooldown = 300 * time.Millisecond
		c.OnContention = func(reason string) {
			rec.contentionCB(reason)
			s.Pause(reason, true)
		}
		c.OnRecovery = rec.recoveryCB
	}))
	stop := runSupervisor(t, s)
	defer stop()

	waitActive(t, s)
	// First cycle: collapse, the coast clears, recovery waits its
	// cooldown and fires.
	e.SetTokenDelay(400 * time.Millisecond)
	poll(t, "first contention reported", 2*time.Second, func() bool {
		n, _ := rec.counts()
		return n >= 1
	})
	e.SetTokenDelay(3 * time.Millisecond)
	poll(t, "first recovery after its cooldown", 2*time.Second, func() bool {
		_, r := rec.counts()
		return r >= 1
	})

	// The reclaim: the machine is busy again. The clock restarts.
	e.SetTokenDelay(400 * time.Millisecond)
	poll(t, "second contention reported", 2*time.Second, func() bool {
		n, _ := rec.counts()
		return n >= 2
	})
	e.SetTokenDelay(3 * time.Millisecond) // quiet again
	// Half a cooldown after the second quieting: still held. A
	// stale clock from the first cycle would have fired by now.
	time.Sleep(150 * time.Millisecond)
	if _, r := rec.counts(); r != 1 {
		t.Fatalf("second recovery fired before its cooldown: recoveries=%d", r)
	}
	poll(t, "second recovery after its cooldown", 2*time.Second, func() bool {
		_, r := rec.counts()
		return r >= 2
	})
}

// TestBusySlotsHoldReadvertise pins the idle signal's honesty
// (#268): a tick that finds the slots busy is busy evidence —
// something is generating — and zeroes the cooldown clock. The
// machine goes quiet, is busy through its engine's slots for
// longer than a cooldown, and goes quiet again: the second
// recovery waits a full cooldown from the second quieting. The
// stale clock from the first quieting must not re-advertise the
// node into load.
func TestBusySlotsHoldReadvertise(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetTokenDelay(3 * time.Millisecond)
	rec := &probeRecorder{}
	var s *engine.Supervisor
	s = engine.New(probeConfig(srv.URL, func(c *engine.Config) {
		c.PauseCooldown = 300 * time.Millisecond
		c.OnContention = func(reason string) {
			rec.contentionCB(reason)
			s.Pause(reason, true)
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

	// The coast clears: clean probes land and start the clock. The
	// first probe of the era is the warm-up (the pause bumped the
	// epoch); the second is a judged clean verdict — by the time it
	// has generated, the clock is set. Polling the generation count
	// makes the stale-clock setup provable instead of timing-
	// dependent.
	e.SetTokenDelay(3 * time.Millisecond)
	started := e.Stats().Started
	poll(t, "a clean verdict lands (clock starts)", 2*time.Second, func() bool {
		return e.Stats().Started >= started+2
	})
	// The machine is busy through its engine's slots — longer than
	// a cooldown. The probe skips these ticks; each skip is busy
	// evidence and zeroes the clock.
	e.SetSlotsBusy(2)
	time.Sleep(400 * time.Millisecond)
	e.SetSlotsBusy(0) // quiet again, slots free
	// A stale clock would re-advertise within a tick of the slots
	// freeing. The honest clock starts now: half a cooldown after
	// the slots freed, still held.
	time.Sleep(150 * time.Millisecond)
	if _, r := rec.counts(); r != 0 {
		t.Fatalf("recovery fired onto a stale idle clock: recoveries=%d", r)
	}
	poll(t, "recovery after a fresh cooldown", 2*time.Second, func() bool {
		_, r := rec.counts()
		return r >= 1
	})
}
