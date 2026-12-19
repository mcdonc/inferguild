package engine_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/beadle/internal/gpu"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/protocol"
)

// testModel is the one model the URL-mode tests serve; secondModel
// joins it in the map tests (#81).
const (
	testModel   = "mock-8b-q4"
	secondModel = "mock-70b-q4"
)

// syncBuffer is a mutex-guarded buffer for loggers read while the
// supervisor's goroutines still write (the dial test suite's
// pattern).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startMock serves one mock engine, paced by a per-token delay so
// the self-benchmark measures a real rate.
func startMock(
	t *testing.T,
	mutate func(*mockengine.Config),
) (*mockengine.Engine, *httptest.Server) {
	t.Helper()
	cfg := mockengine.Config{
		Models:     []mockengine.Model{{ID: testModel, Parallel: 2}},
		TokenDelay: time.Millisecond,
		Version:    "0.9.1", // the self-report the attach tests pin (#83)
	}
	if mutate != nil {
		mutate(&cfg)
	}
	e, err := mockengine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e.Handler())
	t.Cleanup(srv.Close)
	return e, srv
}

// urlConfig builds a fast-timing URL-mode supervisor config.
func urlConfig(url string) engine.Config {
	return engine.Config{
		Identity: "mock-engine b0",
		URL:      url,
		Models:   []engine.ModelSpec{{ID: testModel, Parallel: 2}},
		GPUProbe: testProbe,
		Verifier: newStubVerifier(
			testModel,
		), // the gate is required; the stub vouches for the test model
		HealthInterval: 15 * time.Millisecond,
		BenchInterval:  10 * time.Second,
		RequestTimeout: 2 * time.Second,
	}
}

// testProbe is the tests' stand-in for main's gpu.OS: it forwards
// the engine's reported device and fixes the memory model discrete
// — deterministic on every host, the same merge shape.
func testProbe(dev gpu.Device) protocol.GPUReport {
	return protocol.GPUReport{
		Name:        dev.Name,
		Backend:     dev.Backend,
		MemoryModel: protocol.MemoryModelDiscrete,
	}
}

// runSupervisor runs s until the test ends, returning a stop that
// cancels and waits for Run to return.
func runSupervisor(t *testing.T, s *engine.Supervisor) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(cancel)
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return within 2s of cancellation")
			return nil
		}
	}
}

// poll waits for cond to hold, failing the test on deadline.
func poll(t *testing.T, what string, deadline time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Errorf("timed out waiting for %s", what)
}

// stateIs reports whether the supervisor's advertisement currently
// carries state.
func stateIs(s *engine.Supervisor, state string) bool {
	c := s.Capacity()
	return c.State == state
}

// TestAttachEngineIdentityReported pins the advertisement's engine
// identity in attach mode (#83): the family is the config label's
// first word, the mode says attached, and the version is the
// engine's own /version answer — the config's "b0" fallback never
// shows while the engine speaks. A version change at the engine (a
// member restarted it) moves the next heartbeat's advertisement.
func TestAttachEngineIdentityReported(t *testing.T) {
	e, srv := startMock(t, nil)
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)

	poll(t, "active after probe and benchmark", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	want := protocol.EngineReport{
		Family:  "mock-engine",
		Version: "0.9.1",
		Mode:    protocol.EngineModeAttached,
	}
	if c.Engine != want {
		t.Errorf(
			"Engine = %+v, want %+v (the probed version replaces the config's b0)",
			c.Engine,
			want,
		)
	}

	// The engine restarted at a new version: the next probe's
	// advertisement carries its word, not the config's.
	e.SetVersion("1.2.0")
	poll(
		t,
		"the reported version to follow the engine's restart",
		2*time.Second,
		func() bool {
			return s.Capacity().Engine.Version == "1.2.0"
		},
	)
	stop()
}

// TestAttachEngineIdentityFallback pins the no-answer path: an
// engine that speaks no /version (the mock with Version "") leaves
// the identity at the config label's two halves — family and version
// both the member's declared word.
func TestAttachEngineIdentityFallback(t *testing.T) {
	_, srv := startMock(t, func(cfg *mockengine.Config) { cfg.Version = "" })
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)

	poll(t, "active after probe and benchmark", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	want := protocol.EngineReport{
		Family:  "mock-engine",
		Version: "b0",
		Mode:    protocol.EngineModeAttached,
	}
	if c.Engine != want {
		t.Errorf("Engine = %+v, want %+v (the config fallback)", c.Engine, want)
	}
	stop()
}

// TestSpawnEngineIdentityIsConfig pins the guild-built half (#83):
// spawn mode's identity is the pinned bundle's config fact, mode
// guild-built, version the bundle's build — the supervisor probes
// nothing there. New alone carries the facts into the advertisement;
// Run is not needed for a config-derived report.
func TestSpawnEngineIdentityIsConfig(t *testing.T) {
	s := engine.New(engine.Config{
		Identity: "llama.cpp b4321",
		Command:  []string{"/bin/llama-server"},
		Models: []engine.ModelSpec{
			{ID: "m", Path: "/w/m.gguf", Port: freePort(t)},
		},
		GPUProbe: testProbe,
		Verifier: newStubVerifier("m"),
	})
	c := s.Capacity()
	want := protocol.EngineReport{
		Family:  "llama.cpp",
		Version: "b4321",
		Mode:    protocol.EngineModeGuildBuilt,
	}
	if c.Engine != want {
		t.Errorf("Engine = %+v, want %+v", c.Engine, want)
	}
}

// TestURLModeAdvertisesActive is the happy path: the engine probes
// healthy, the self-benchmark passes, and the advertisement carries
// the honest facts — active, the model with its slots, a measured
// rate — plus the stub fields the capacity subissue owns.
func TestURLModeAdvertisesActive(t *testing.T) {
	_, srv := startMock(t, nil)
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)

	poll(t, "active after probe and benchmark", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	if len(c.Models) != 1 || c.Models[0].ID != testModel ||
		c.Models[0].SlotsFree != 2 {
		t.Errorf("models = %+v, want one %s with 2 slots", c.Models, testModel)
	}
	if rate := c.Bench[testModel+"_tok_s"]; rate <= 0 {
		t.Errorf("bench[%s_tok_s] = %v, want a measured rate", testModel, rate)
	}
	// The mock engine reports a cpu device in /health; the probe
	// forwards it — the honest dev label (gpu.OS does the same
	// merge, with the platform's memory model where the tests fix
	// discrete).
	if c.GPU.Name != "cpu" || c.GPU.Backend != "cpu" {
		t.Errorf("GPU = %+v, want the mock's cpu device", c.GPU)
	}
	if c.GPU.MemoryModel != protocol.MemoryModelDiscrete {
		t.Errorf(
			"memory model = %q, want discrete (the probe's platform shape)",
			c.GPU.MemoryModel,
		)
	}
	if c.Queue.Depth != 0 || len(c.Tiers) != 1 || c.Tiers[0] != "open" {
		t.Errorf("queue/tiers = %+v/%v, want 0/[open]", c.Queue, c.Tiers)
	}
	if digest := c.Models[0].Digest; digest == "" {
		t.Errorf("digest = %q, want the verified manifest digest (#43)", digest)
	}
	// The ad's rung (#84): what the verifier answered — hash-verified
	// for hashed weights, the stub's default.
	if rung := c.Models[0].Assurance; rung != protocol.AssuranceHashVerified {
		t.Errorf("assurance = %q, want hash-verified", rung)
	}
	if err := stop(); err != nil && err != context.Canceled {
		t.Errorf("Run returned %v, want context.Canceled", err)
	}
}

// TestAdvertisedRungIsTheVerifiers pins the stamping half of #84:
// the supervisor stamps each slot with the rung the verifier
// answered — a declared-attached verification advertises declared —
// verbatim, with no derivation of its own. (The declared rung's
// empty digest is the store's pin; the stub carries a digest so the
// pass-through, not the emptiness, is what this test shows.)
func TestAdvertisedRungIsTheVerifiers(t *testing.T) {
	_, srv := startMock(t, nil)
	ver := newStubVerifier(testModel)
	ver.setRung(testModel, protocol.AssuranceDeclared)
	cfg := urlConfig(srv.URL)
	cfg.Verifier = ver
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	poll(t, "active after probe and benchmark", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	if len(c.Models) != 1 {
		t.Fatalf("models = %+v, want one", c.Models)
	}
	if rung := c.Models[0].Assurance; rung != protocol.AssuranceDeclared {
		t.Errorf(
			"assurance = %q, want declared — the ad stamps the verifier's rung",
			rung,
		)
	}
	if err := stop(); err != nil && err != context.Canceled {
		t.Errorf("Run returned %v, want context.Canceled", err)
	}
}

// TestHealthFlipAlertsAndRecovers pins the shallow probe's cycle:
// the engine's health breaks, the node flips unhealthy with the
// member-facing alert in the log, the models vanish from the
// advertisement (the engine is gone, not idle), and recovery —
// probe plus re-benchmark — returns the node to active with a
// fresh rate.
func TestHealthFlipAlertsAndRecovers(t *testing.T) {
	e, srv := startMock(t, nil)
	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	poll(t, "active before the flip", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	e.SetHealthy(false)
	poll(t, "unhealthy after the engine dies", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateUnhealthy)
	})
	// The alert line is logged after the state flips (recompute logs
	// outside the lock), so the log is polled, not assumed — the
	// state's poll can win the race by a tick.
	poll(t, "the unhealthy alert logged", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "engine unhealthy")
	})
	if c := s.Capacity(); len(c.Models) != 0 {
		t.Errorf("models = %+v, want none — the engine is gone", c.Models)
	}

	e.SetHealthy(true)
	poll(t, "active after recovery", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	if rate := s.Capacity().Bench[testModel+"_tok_s"]; rate <= 0 {
		t.Error("no fresh benchmark rate after recovery — re-bench missing")
	}
	poll(t, "the recovery logged", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "engine healthy")
	})
	stop()
}

// TestBenchFailureIsUnhealthyWhileHealthIsGreen pins the deep check:
// /health answers ok while generation fails, and only the
// self-benchmark catches it — the node never reaches active, the
// models still advertise (the engine is up), and the problem is
// named in the log.
func TestBenchFailureIsUnhealthyWhileHealthIsGreen(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetGenerating(false)
	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	time.Sleep(150 * time.Millisecond) // probes and benchmarks run
	c := s.Capacity()
	if c.State != protocol.NodeStateUnhealthy {
		t.Errorf("state = %q, want unhealthy — generation is broken", c.State)
	}
	if len(c.Models) != 1 {
		t.Errorf(
			"models = %+v, want the model listed — the engine is up",
			c.Models,
		)
	}
	if len(c.Bench) != 0 {
		t.Errorf("bench = %v, want empty — nothing was measured", c.Bench)
	}
	if !strings.Contains(logBuf.String(), "self-benchmark failed") {
		t.Error("the log never names the benchmark failure")
	}

	e.SetGenerating(true)
	poll(
		t,
		"active once the engine generates again",
		2*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
	stop()
}

// TestSlowEngineBenchmarkedNotBroken pins the timeout split: a
// generation slower than RequestTimeout (a slow-but-healthy CPU
// engine, paced here) still benchmarks successfully under
// BenchTimeout and the node reaches active — the honest verdict for
// slow is a low rate, not unhealthy.
func TestSlowEngineBenchmarkedNotBroken(t *testing.T) {
	_, srv := startMock(t, func(c *mockengine.Config) {
		c.TokenDelay = 30 * time.Millisecond // 50 tokens ≈ 1.5s
	})
	cfg := urlConfig(srv.URL)
	cfg.RequestTimeout = 200 * time.Millisecond // probes stay snappy
	cfg.BenchTimeout = 10 * time.Second         // the bench gets room
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	poll(t, "active with a measured (slow) rate", 5*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	if rate := c.Bench[testModel+"_tok_s"]; rate <= 0 || rate > 40 {
		t.Errorf("bench = %v, want a measured slow rate (≤ 40 tok/s)", rate)
	}
	stop()
}

// TestAttachSlotsConfiguredConcurrency pins the general slots_free
// answer for attached nodes (#82): an engine without /slots (vLLM
// has no such endpoint) is healthy, and slots_free reads the
// engine-level Parallel — the slots belong to the engine, not to a
// model process. A missing Parallel reads as one slot, never zero.
func TestAttachSlotsConfiguredConcurrency(t *testing.T) {
	e, _ := startMock(t, nil)
	noSlots := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/slots") {
				http.NotFound(w, r)
				return
			}
			e.Handler().ServeHTTP(w, r)
		}),
	)
	t.Cleanup(noSlots.Close)

	t.Run("configured engine concurrency", func(t *testing.T) {
		cfg := urlConfig(noSlots.URL)
		cfg.Parallel = 4 // the engine's; the model's own Parallel is not a slot count
		s := engine.New(cfg)
		stop := runSupervisor(t, s)
		defer stop()
		poll(t, "active without /slots", 2*time.Second, func() bool {
			return stateIs(s, protocol.NodeStateActive)
		})
		c := s.Capacity()
		if len(c.Models) != 1 || c.Models[0].SlotsFree != 4 {
			t.Errorf(
				"models = %+v, want %s with 4 slots (the engine-level fallback)",
				c.Models,
				testModel,
			)
		}
	})
	t.Run("default is one slot", func(t *testing.T) {
		s := engine.New(urlConfig(noSlots.URL))
		stop := runSupervisor(t, s)
		defer stop()
		poll(t, "active without /slots", 2*time.Second, func() bool {
			return stateIs(s, protocol.NodeStateActive)
		})
		c := s.Capacity()
		if len(c.Models) != 1 || c.Models[0].SlotsFree != 1 {
			t.Errorf(
				"models = %+v, want %s with 1 slot (no concurrency configured)",
				c.Models,
				testModel,
			)
		}
	})
}

// TestParkedModelAdvertisesAfterSwapIn pins the swap-on-demand
// ruling (#82): a configured-but-parked model is advertiseable. The
// engine here speaks no /slots (vLLM's shape), so the supervisor
// has no per-model loaded evidence to demand — it advertises the
// configured engine concurrency, and the first request pays the
// model load. In practice that request is the beadle's own
// benchmark: the gate that must pass before active.
func TestParkedModelAdvertisesAfterSwapIn(t *testing.T) {
	e, _ := startMock(t, nil)
	var swapIn sync.Once
	parked := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/slots") {
				http.NotFound(w, r) // vLLM's shape: no slot reporting at all
				return
			}
			if strings.HasSuffix(r.URL.Path, "/v1/chat/completions") {
				swapIn.Do(
					func() { time.Sleep(300 * time.Millisecond) },
				) // the model loads on first use
			}
			e.Handler().ServeHTTP(w, r)
		}),
	)
	t.Cleanup(parked.Close)

	cfg := urlConfig(parked.URL)
	cfg.Parallel = 3 // the engine's concurrency, configured
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	defer stop()
	poll(
		t,
		"active with the parked model swapped in",
		5*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
	c := s.Capacity()
	if len(c.Models) != 1 || c.Models[0].ID != testModel ||
		c.Models[0].SlotsFree != 3 {
		t.Errorf(
			"models = %+v, want %s advertised with 3 slots (parked is "+
				"advertiseable; the fallback is the engine's)",
			c.Models,
			testModel,
		)
	}
}

// TestAttachMapManyModelsOneURL pins the Radiance shape (#81):
// several ids behind one port — the shared URL is the map's
// default, the ids share its probe and slot counts, and the
// advertisement carries both with measured rates.
func TestAttachMapManyModelsOneURL(t *testing.T) {
	_, srv := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{
			{ID: testModel, Parallel: 2},
			{ID: secondModel, Parallel: 2},
		}
	})
	cfg := urlConfig(srv.URL)
	cfg.Models = []engine.ModelSpec{
		{ID: testModel, Parallel: 2},
		{ID: secondModel, Parallel: 2},
	}
	cfg.Verifier = newStubVerifier(testModel, secondModel)
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	poll(t, "active with both map ids", 5*time.Second, func() bool {
		c := s.Capacity()
		return c.State == protocol.NodeStateActive && len(c.Models) == 2
	})
	c := s.Capacity()
	if c.Models[0].ID != secondModel || c.Models[1].ID != testModel {
		t.Errorf("models = %+v, want both map ids sorted", c.Models)
	}
	for _, m := range c.Models {
		// The mock's /slots answers for the whole engine: 2 parallel
		// per model, 4 free. Sharing that count is the shape — one
		// URL is one probe, and its ids share what it reports.
		if m.SlotsFree != 4 {
			t.Errorf(
				"%s slots = %d, want the shared endpoint's 4",
				m.ID,
				m.SlotsFree,
			)
		}
		if c.Bench[m.ID+"_tok_s"] <= 0 {
			t.Errorf("%s has no measured rate", m.ID)
		}
	}
	if u, ok := s.EngineURL(secondModel); !ok || u != srv.URL {
		t.Errorf(
			"EngineURL(%s) = %q, %v; want the shared URL",
			secondModel,
			u,
			ok,
		)
	}
	stop()
}

// TestAttachMapModelPerURL pins the vLLM shape (#81): one model per
// engine process — each id names its own URL, the shared one stays
// empty, each URL is probed on its own, and a dead URL drops only
// its own id from the advertisement. The node flips unhealthy with
// it: the N-engine semantics spawn mode's per-child ports already
// have, inherited unchanged.
func TestAttachMapModelPerURL(t *testing.T) {
	_, srv1 := startMock(t, nil) // serves testModel
	_, srv2 := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{{ID: secondModel, Parallel: 3}}
	})
	cfg := urlConfig(srv1.URL)
	cfg.URL = "" // the map's per-model half only (#81)
	cfg.Models = []engine.ModelSpec{
		{ID: testModel, URL: srv1.URL, Parallel: 2},
		{ID: secondModel, URL: srv2.URL, Parallel: 3},
	}
	cfg.Verifier = newStubVerifier(testModel, secondModel)
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	poll(t, "active with both per-URL models", 5*time.Second, func() bool {
		c := s.Capacity()
		return c.State == protocol.NodeStateActive && len(c.Models) == 2
	})
	if u, ok := s.EngineURL(secondModel); !ok || u != srv2.URL {
		t.Errorf("EngineURL(%s) = %q, %v; want its own URL", secondModel, u, ok)
	}
	srv2.Close()
	poll(t, "the dead URL's id dropped", 2*time.Second, func() bool {
		c := s.Capacity()
		return c.State == protocol.NodeStateUnhealthy &&
			len(c.Models) == 1 && c.Models[0].ID == testModel
	})
	stop()
}

// TestConfigErrors pins fail-fast: a config that can never succeed
// returns an error from Run without starting anything.
func TestConfigErrors(t *testing.T) {
	spawn := engine.Config{
		Identity: "x",
		Command:  []string{"/bin/llama-server"},
		Models: []engine.ModelSpec{
			{ID: "m", Path: "/m.gguf", Port: 8101, Parallel: 1},
		},
		GPUProbe: testProbe,
		Verifier: newStubVerifier("m"),
	}
	url := engine.Config{
		Identity: "x",
		URL:      "http://127.0.0.1:1",
		Models:   []engine.ModelSpec{{ID: "m", Parallel: 1}},
		GPUProbe: testProbe,
		Verifier: newStubVerifier("m"),
	}
	for name, mutate := range map[string]func(*engine.Config){
		"no identity":  func(c *engine.Config) { c.Identity = "" },
		"no gpu probe": func(c *engine.Config) { c.GPUProbe = nil },
		"no verifier":  func(c *engine.Config) { c.Verifier = nil },
		"neither url nor command": func(c *engine.Config) {
			c.URL, c.Command = "", nil
		},
		"url and command both": func(c *engine.Config) {
			c.URL, c.Command = "http://x", []string{"bin"}
		},
		"no models": func(c *engine.Config) { c.Models = nil },
		"duplicate model id": func(c *engine.Config) {
			c.Models = append(c.Models, c.Models[0])
		},
		"model with neither url": func(c *engine.Config) {
			// The map's hole (#81): a sibling names its own URL, the
			// shared one is empty, and this model resolves to neither.
			c.URL = ""
			c.Models = []engine.ModelSpec{
				{ID: "m1", URL: "http://a", Parallel: 1},
				{ID: "m2", Parallel: 1},
			}
		},
		"per-model url beside command": func(c *engine.Config) {
			// A model's own url is attach mode's field (#81); beside a
			// command it is the mix-up the mutual-exclusion rule
			// refuses — the config claims both shapes at once.
			c.URL = ""
			c.Command = []string{"bin"}
			c.Models = []engine.ModelSpec{{ID: "m", URL: "http://a", Parallel: 1}}
		},
		"spawn model without path": func(c *engine.Config) {
			c.Models = []engine.ModelSpec{{ID: "m", Port: 8101}}
		},
		"spawn model without port": func(c *engine.Config) {
			c.Models = []engine.ModelSpec{{ID: "m", Path: "/m.gguf"}}
		},
		"spawn models sharing a port": func(c *engine.Config) {
			c.Models = []engine.ModelSpec{
				{ID: "m1", Path: "/m1.gguf", Port: 8101},
				{ID: "m2", Path: "/m2.gguf", Port: 8101},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := spawn
			if !strings.Contains(name, "spawn") {
				cfg = url
			}
			mutate(&cfg)
			s := engine.New(cfg)
			ctx, cancel := context.WithTimeout(
				context.Background(),
				100*time.Millisecond,
			)
			defer cancel()
			err := s.Run(ctx)
			if err == nil || !strings.Contains(err.Error(), "engine: ") {
				// A started supervisor surfaces as a deadline error here
				// instead — pinned by the prefix check.
				t.Errorf("want an engine: configuration error, got %v", err)
			}
		})
	}
}

// TestSpawnModeWithoutModelsIsOnline pins the installer's fresh
// shape (#54): a spawn-mode config with no models boots and reaches
// active — the node is online with an engine and nothing to serve
// until models are provisioned. Active-with-empty-capacity is
// deliberate, not an oversight: nothing configured means nothing to
// benchmark (no bench to fail) and no routing target (the relay
// dispatches by advertised model), so "unhealthy" would be a lie.
func TestSpawnModeWithoutModelsIsOnline(t *testing.T) {
	s := engine.New(engine.Config{
		Identity: "llama.cpp b13368",
		Command:  []string{"/bin/llama-server"},
		Models:   nil,
		GPUProbe: testProbe,
		Verifier: newStubVerifier(),
	})
	stop := runSupervisor(t, s)
	poll(t, "active without models", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	if c := s.Capacity(); len(c.Models) != 0 {
		t.Errorf("capacity models = %+v, want none", c.Models)
	}
	stop()
}

// TestChangesPokedOnStateFlip pins the notification wire: every
// state transition makes a Changes token readable — the signal main
// forwards to the dialer's out-of-band advertisement.
func TestChangesPokedOnStateFlip(t *testing.T) {
	e, srv := startMock(t, nil)
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)

	poll(t, "active before the flip", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	// Drain whatever the startup flip left, so the next read can
	// only be the flip under test.
	for {
		select {
		case <-s.Changes():
			continue
		default:
		}
		break
	}
	e.SetHealthy(false)
	poll(t, "unhealthy after the flip", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateUnhealthy)
	})
	select {
	case <-s.Changes():
	case <-time.After(500 * time.Millisecond):
		t.Error("no Changes token after the unhealthy flip")
	}
	stop()
}

// TestCapacitySnapshotIsolation pins the deep copy: a caller cannot
// corrupt the supervisor's next advertisement through a returned
// frame — Capacity hands out copies, never its own slices or maps.
func TestCapacitySnapshotIsolation(t *testing.T) {
	_, srv := startMock(t, nil)
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)
	poll(t, "active with content to mutate", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})

	c := s.Capacity()
	c.State = "flying"
	c.Models[0].SlotsFree = 99
	c.Bench[testModel+"_tok_s"] = -1
	next := s.Capacity()
	if next.State != protocol.NodeStateActive {
		t.Errorf("state leaked: %q", next.State)
	}
	if next.Models[0].SlotsFree != 2 {
		t.Errorf("slots leaked: %d", next.Models[0].SlotsFree)
	}
	if next.Bench[testModel+"_tok_s"] <= 0 {
		t.Errorf("bench leaked: %v", next.Bench)
	}
	stop()
}

// TestGPUProbeInjected pins the injected-probe path — the unified
// semantics of #21's acceptance on any platform: a probe reporting
// the wired limit and its headroom lands in the advertisement
// verbatim, and the engine-reported device reaches the probe as its
// argument (the mock's cpu device — "as the engine really runs
// them").
func TestGPUProbeInjected(t *testing.T) {
	_, srv := startMock(t, nil)
	var gotDev gpu.Device
	unified := gpu.Probe(func(dev gpu.Device) protocol.GPUReport {
		gotDev = dev
		return protocol.GPUReport{
			Name:        "Apple M2 Max",
			Backend:     "metal",
			MemoryModel: protocol.MemoryModelUnified,
			VRAMTotalMB: 12288, // the OS-granted wired limit
			VRAMFreeMB:  8192,  // its headroom
		}
	})
	cfg := urlConfig(srv.URL)
	cfg.GPUProbe = unified
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	poll(t, "active so a device was reported", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})

	c := s.Capacity()
	if gotDev != (gpu.Device{Name: "cpu", Backend: "cpu"}) {
		t.Errorf(
			"probe's device argument = %+v, want the mock's cpu device",
			gotDev,
		)
	}
	if c.GPU.Name != "Apple M2 Max" || c.GPU.Backend != "metal" {
		t.Errorf("GPU = %+v, want the probe's report verbatim", c.GPU)
	}
	if c.GPU.MemoryModel != protocol.MemoryModelUnified {
		t.Errorf("memory model = %q, want unified", c.GPU.MemoryModel)
	}
	if c.GPU.VRAMTotalMB != 12288 || c.GPU.VRAMFreeMB != 8192 {
		t.Errorf("vram = %d/%d, want the wired limit and its headroom",
			c.GPU.VRAMTotalMB, c.GPU.VRAMFreeMB)
	}
	stop()
}
