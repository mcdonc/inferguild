package engine_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/protocol"
)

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

func startMock(
	t *testing.T,
	mutate func(*mockengine.Config),
) (*mockengine.Engine, *httptest.Server) {
	t.Helper()
	cfg := mockengine.Config{
		Models:     []mockengine.Model{{ID: testModel, Parallel: 2}},
		TokenDelay: time.Millisecond,
		Version:    "0.9.1",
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

func urlConfig(url string) engine.Config {
	return engine.Config{
		Identity: "mock-engine b0",
		URL:      url,
		Models:   []engine.ModelSpec{{ID: testModel}},
		GPUProbe: testProbe,
		Verifier: newStubVerifier(
			testModel,
		),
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

func stateIs(s *engine.Supervisor, state string) bool {
	c := s.Capacity()
	return c.State == state
}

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

func TestAttachedIdentityFallback(t *testing.T) {
	s := engine.New(engine.Config{
		Identity: "llama.cpp b4321",
		URL:      "http://127.0.0.1:1",
		Models:   []engine.ModelSpec{{ID: "m"}},
		GPUProbe: testProbe,
		Verifier: newStubVerifier("m"),
	})
	c := s.Capacity()
	want := protocol.EngineReport{
		Family:  "llama.cpp",
		Version: "b4321",
		Mode:    protocol.EngineModeAttached,
	}
	if c.Engine != want {
		t.Errorf("Engine = %+v, want %+v", c.Engine, want)
	}
}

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

	if c.GPU.Name != "cpu" || c.GPU.Backend != "cpu" {
		t.Errorf("GPU = %+v, want the mock's cpu device", c.GPU)
	}
	if c.GPU.MemoryModel != protocol.MemoryModelDiscrete {
		t.Errorf(
			"memory model = %q, want discrete (the probe's platform shape)",
			c.GPU.MemoryModel,
		)
	}
	if c.Queue.Depth != 0 {
		t.Errorf("queue = %+v, want depth 0", c.Queue)
	}
	if digest := c.Models[0].Digest; digest == "" {
		t.Errorf("digest = %q, want the verified manifest digest (#43)", digest)
	}

	if rung := c.Models[0].Assurance; rung != protocol.AssuranceHashVerified {
		t.Errorf("assurance = %q, want hash-verified", rung)
	}
	if err := stop(); err != nil && err != context.Canceled {
		t.Errorf("Run returned %v, want context.Canceled", err)
	}
}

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

func TestBenchFailureIsUnhealthyWhileHealthIsGreen(t *testing.T) {
	e, srv := startMock(t, nil)
	e.SetGenerating(false)
	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	time.Sleep(150 * time.Millisecond)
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

// TestEmptyHealthBodyIsActive pins the contract's health answer for
// the engines that give no body with it: the shallow probe's
// verdict is the 200 itself, and ENGINES.md's table says the body
// "may carry a device report" — vLLM, a named supported engine,
// answers 200 with no body at all. An empty body is not a health
// failure: the node goes active, no device report (the OS probe
// labels), and the engine's own /version still upgrades the
// advertisement. A truncated body is a different shape — a broken
// answer, not an empty one — and still fails the probe.
func TestEmptyHealthBodyIsActive(t *testing.T) {
	mock, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: testModel, Parallel: 2}},
		TokenDelay: time.Millisecond,
		Version:    "0.8.5",
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK) // 200, no body — the vLLM shape
	})
	mux.HandleFunc("GET /slots", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r) // vLLM speaks no /slots
	})
	mux.Handle("/", mock.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := urlConfig(srv.URL)
	cfg.Parallel = 2 // the no-/slots fallback: the configured concurrency
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	poll(t, "active behind an empty-body /health", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	if c.Engine.Version != "0.8.5" {
		t.Errorf(
			"engine.version = %q, want the engine's own 0.8.5",
			c.Engine.Version,
		)
	}
	if len(c.Models) != 1 || c.Models[0].SlotsFree != 2 {
		t.Errorf(
			"models = %+v, want one %s with the configured 2 slots",
			c.Models, testModel,
		)
	}
	stop()
}

// TestTruncatedHealthBodyIsUnhealthy pins the other side of the
// same edge: an empty body is the contract's silence, but a body
// that starts as JSON and breaks is a broken answer. The probe
// fails it, and the node never goes active on it.
func TestTruncatedHealthBodyIsUnhealthy(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status"`)) // truncated mid-object
	})
	mux.Handle("/", http.NotFoundHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	// The probe ran and failed it: the alert names the health probe,
	// and the node never reaches active on a broken answer.
	poll(t, "the truncated-body alert logged", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "health probe")
	})
	if c := s.Capacity(); c.State == protocol.NodeStateActive {
		t.Errorf(
			"state = %q, want not active — "+
				"a truncated health body is a broken answer", c.State)
	}
	stop()
}

// TestSlowEngineBenchmarkedNotBroken pins the timeout split: a
// generation slower than RequestTimeout (a slow-but-healthy CPU
// engine, paced here) still benchmarks successfully under
// BenchTimeout and the node reaches active — the honest verdict for
// slow is a low rate, not unhealthy.
func TestSlowEngineBenchmarkedNotBroken(t *testing.T) {
	_, srv := startMock(t, func(c *mockengine.Config) {
		c.TokenDelay = 30 * time.Millisecond
	})
	cfg := urlConfig(srv.URL)
	cfg.RequestTimeout = 200 * time.Millisecond
	cfg.BenchTimeout = 10 * time.Second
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
// model load. In practice that request is the daemon's own
// benchmark: the gate that must pass before active.
func TestParkedModelAdvertisesAfterSwapIn(t *testing.T) {
	e, _ := startMock(t, nil)
	var swapIn sync.Once
	parked := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/slots") {
				http.NotFound(w, r)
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
	cfg.Parallel = 3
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

func TestAttachMapManyModelsOneURL(t *testing.T) {
	_, srv := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{
			{ID: testModel, Parallel: 2},
			{ID: secondModel, Parallel: 2},
		}
	})
	cfg := urlConfig(srv.URL)
	cfg.Models = []engine.ModelSpec{
		{ID: testModel},
		{ID: secondModel},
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

func TestAttachMapModelPerURL(t *testing.T) {
	_, srv1 := startMock(t, nil)
	_, srv2 := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{{ID: secondModel, Parallel: 3}}
	})
	cfg := urlConfig(srv1.URL)
	cfg.URL = ""
	cfg.Models = []engine.ModelSpec{
		{ID: testModel, URL: srv1.URL},
		{ID: secondModel, URL: srv2.URL},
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

func TestConfigErrors(t *testing.T) {
	url := engine.Config{
		Identity: "x",
		URL:      "http://127.0.0.1:1",
		Models:   []engine.ModelSpec{{ID: "m"}},
		GPUProbe: testProbe,
		Verifier: newStubVerifier("m"),
	}
	for name, mutate := range map[string]func(*engine.Config){
		"no identity":  func(c *engine.Config) { c.Identity = "" },
		"no gpu probe": func(c *engine.Config) { c.GPUProbe = nil },
		"no verifier":  func(c *engine.Config) { c.Verifier = nil },
		"no models":    func(c *engine.Config) { c.Models = nil },
		"duplicate model id": func(c *engine.Config) {
			c.Models = append(c.Models, c.Models[0])
		},
		"model with neither url": func(c *engine.Config) {

			c.URL = ""
			c.Models = []engine.ModelSpec{
				{ID: "m1", URL: "http://a"},
				{ID: "m2"},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := url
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

func TestChangesPokedOnStateFlip(t *testing.T) {
	e, srv := startMock(t, nil)
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)

	poll(t, "active before the flip", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})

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

func TestGPUProbeInjected(t *testing.T) {
	_, srv := startMock(t, nil)
	var gotDev gpu.Device
	unified := gpu.Probe(func(dev gpu.Device) protocol.GPUReport {
		gotDev = dev
		return protocol.GPUReport{
			Name:        "Apple M2 Max",
			Backend:     "metal",
			MemoryModel: protocol.MemoryModelUnified,
			VRAMTotalMB: 12288,
			VRAMFreeMB:  8192,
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

// TestSlotsIsTheEndpointTotal pins the admission capacity's probe
// source (#381): Slots is the /slots answer's own count — the total
// slot list, not the free slots the advertisement carries. A busy
// engine reports fewer free; its capacity to run jobs at once is
// unchanged, and the daemon's gate must size by the second number.
func TestSlotsIsTheEndpointTotal(t *testing.T) {
	e, srv := startMock(t, nil) // one model, Parallel 2 → /slots [2]
	e.SetSlotsBusy(2)           // both busy: slots_free 0, total still 2
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)
	defer stop()
	poll(t, "active with every slot busy", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	if len(c.Models) != 1 || c.Models[0].SlotsFree != 0 {
		t.Fatalf(
			"models = %+v, want %s advertising 0 free (the busy engine's word)",
			c.Models,
			testModel,
		)
	}
	if pools, _ := s.Slots(); pools[srv.URL] != 2 {
		t.Errorf("pools[%s] = %d, want 2 — the total, not the free count",
			srv.URL, pools[srv.URL])
	}
}

// TestSlotsFallsBackToParallel pins the no-/slots fallback: an
// engine that speaks no /slots (vLLM's shape) sizes the gate from
// the configured parallel (#82).
func TestSlotsFallsBackToParallel(t *testing.T) {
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

	cfg := urlConfig(noSlots.URL)
	cfg.Parallel = 4
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	defer stop()
	poll(t, "active without /slots", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	if pools, _ := s.Slots(); pools[noSlots.URL] != 4 {
		t.Errorf(
			"pools[%s] = %d, want the configured parallel 4",
			noSlots.URL,
			pools[noSlots.URL],
		)
	}
}

// TestSlotsReportsEachEndpoint pins the multi-endpoint report
// (#403): each endpoint answers its own count — never a sum, never
// a node-level max — and the model half maps each configured model
// to the URL its jobs resolve to, verified or not: the gate
// answers capacity, never trust.
func TestSlotsReportsEachEndpoint(t *testing.T) {
	_, srv1 := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{{ID: testModel, Parallel: 2}}
	})
	_, srv2 := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{{ID: secondModel, Parallel: 3}}
	})
	// unverified stays a config member only: the report covers it,
	// the advertisement does not.
	const unverified = "mock-unlisted-q4"
	cfg := urlConfig(srv1.URL)
	cfg.URL = ""
	cfg.Models = []engine.ModelSpec{
		{ID: testModel, URL: srv1.URL},
		{ID: secondModel, URL: srv2.URL},
		{ID: unverified, URL: srv1.URL},
	}
	cfg.Verifier = newStubVerifier(testModel, secondModel)
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	defer stop()
	poll(t, "active with both per-URL models", 5*time.Second, func() bool {
		c := s.Capacity()
		return c.State == protocol.NodeStateActive && len(c.Models) == 2
	})
	pools, models := s.Slots()
	if len(pools) != 2 || pools[srv1.URL] != 2 || pools[srv2.URL] != 3 {
		t.Fatalf(
			"pools = %v, want each endpoint's own count: %s→2, %s→3",
			pools, srv1.URL, srv2.URL,
		)
	}
	want := map[string]string{
		testModel:   srv1.URL,
		secondModel: srv2.URL,
		unverified:  srv1.URL,
	}
	if !reflect.DeepEqual(models, want) {
		t.Fatalf("models = %v, want %v — the grouping is the report's other half",
			models, want)
	}
}

// TestSlotsHoldsLastKnownPerEndpoint pins the probe's keep, per
// endpoint (#403): one of two endpoints failing its health probe
// keeps its own last known count while the live endpoint keeps
// answering — the pools are independent budgets, and the dead
// one's number is not the live one's business (the node is
// unhealthy on the same probe, so nothing routes here anyway).
func TestSlotsHoldsLastKnownPerEndpoint(t *testing.T) {
	e1, srv1 := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{{ID: testModel, Parallel: 2}}
	})
	_, srv2 := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{{ID: secondModel, Parallel: 3}}
	})
	cfg := urlConfig(srv1.URL)
	cfg.URL = ""
	cfg.Models = []engine.ModelSpec{
		{ID: testModel, URL: srv1.URL},
		{ID: secondModel, URL: srv2.URL},
	}
	cfg.Verifier = newStubVerifier(testModel, secondModel)
	s := engine.New(cfg)
	stop := runSupervisor(t, s)
	defer stop()
	poll(t, "active with both per-URL models", 5*time.Second, func() bool {
		c := s.Capacity()
		return c.State == protocol.NodeStateActive && len(c.Models) == 2
	})
	if pools, _ := s.Slots(); pools[srv1.URL] != 2 || pools[srv2.URL] != 3 {
		t.Fatalf("pools = %v, want %s→2 and %s→3", pools, srv1.URL, srv2.URL)
	}

	e1.SetHealthy(false)
	poll(t, "unhealthy with one endpoint down", 5*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateUnhealthy)
	})
	pools, _ := s.Slots()
	if pools[srv1.URL] != 2 {
		t.Errorf(
			"pools[%s] = %d with the endpoint down, want its last known 2",
			srv1.URL,
			pools[srv1.URL],
		)
	}
	if pools[srv2.URL] != 3 {
		t.Errorf(
			"pools[%s] = %d with the endpoint live, want its current 3",
			srv2.URL,
			pools[srv2.URL],
		)
	}
}

// TestSlotsHoldsLastKnownWhenEndpointsDie pins the probe's keep:
// every endpoint failing health leaves the last known capacity in
// place — the node is unhealthy on the same probe and nothing
// routes to it, and a gate that flopped to zero would be a second
// opinion nobody asked for.
func TestSlotsHoldsLastKnownWhenEndpointsDie(t *testing.T) {
	e, srv := startMock(t, nil) // Parallel 2
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)
	defer stop()
	poll(t, "active", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	if pools, _ := s.Slots(); pools[srv.URL] != 2 {
		t.Fatalf("pools[%s] = %d before the failure, want 2",
			srv.URL, pools[srv.URL])
	}

	e.SetHealthy(false)
	poll(t, "unhealthy with the engine down", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateUnhealthy)
	})
	if pools, _ := s.Slots(); pools[srv.URL] != 2 {
		t.Errorf(
			"pools[%s] = %d with every endpoint down, want the last known 2",
			srv.URL,
			pools[srv.URL],
		)
	}
}
