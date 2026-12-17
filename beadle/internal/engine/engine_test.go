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

// testModel is the one model the URL-mode tests serve.
const testModel = "mock-8b-q4"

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
func startMock(t *testing.T, mutate func(*mockengine.Config)) (*mockengine.Engine, *httptest.Server) {
	t.Helper()
	cfg := mockengine.Config{
		Models:     []mockengine.Model{{ID: testModel, Parallel: 2}},
		TokenDelay: time.Millisecond,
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
		Identity:       "mock-engine b0",
		URL:            url,
		Models:         []engine.ModelSpec{{ID: testModel, Parallel: 2}},
		HealthInterval: 15 * time.Millisecond,
		BenchInterval:  10 * time.Second,
		RequestTimeout: 2 * time.Second,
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
	if len(c.Models) != 1 || c.Models[0].ID != testModel || c.Models[0].SlotsFree != 2 {
		t.Errorf("models = %+v, want one %s with 2 slots", c.Models, testModel)
	}
	if rate := c.Bench[testModel+"_tok_s"]; rate <= 0 {
		t.Errorf("bench[%s_tok_s] = %v, want a measured rate", testModel, rate)
	}
	// The mock engine reports a cpu device in /health; with no
	// probe injected that report is the whole GPU object — the
	// honest floor (no memory model = discrete, §3's N−1 rule;
	// zero VRAM).
	if c.GPU.Name != "cpu" || c.GPU.Backend != "cpu" {
		t.Errorf("GPU = %+v, want the mock's cpu device", c.GPU)
	}
	if got := c.GPU.EffectiveMemoryModel(); got != protocol.MemoryModelDiscrete {
		t.Errorf("memory model = %q, want discrete (absent, the N−1 rule)", got)
	}
	if c.Queue.Depth != 0 || len(c.Tiers) != 1 || c.Tiers[0] != "open" {
		t.Errorf("queue/tiers = %+v/%v, want 0/[open]", c.Queue, c.Tiers)
	}
	if c.Models[0].Digest != "" {
		t.Errorf("digest = %q, want empty until the catalog subissue", c.Models[0].Digest)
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
	if !strings.Contains(logBuf.String(), "engine unhealthy") {
		t.Error("the log never alerts the member about the unhealthy engine")
	}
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
	if !strings.Contains(logBuf.String(), "engine healthy") {
		t.Error("the log never records the recovery")
	}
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
		t.Errorf("models = %+v, want the model listed — the engine is up", c.Models)
	}
	if len(c.Bench) != 0 {
		t.Errorf("bench = %v, want empty — nothing was measured", c.Bench)
	}
	if !strings.Contains(logBuf.String(), "self-benchmark failed") {
		t.Error("the log never names the benchmark failure")
	}

	e.SetGenerating(true)
	poll(t, "active once the engine generates again", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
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

// TestSlotsFallbackToConfiguredParallel pins the fallback: an
// engine without /slots (older builds, or a stub) is healthy, and
// slots_free reads the configured Parallel — honest for a node with
// no jobs yet.
func TestSlotsFallbackToConfiguredParallel(t *testing.T) {
	e, _ := startMock(t, nil)
	noSlots := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/slots") {
			http.NotFound(w, r)
			return
		}
		e.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(noSlots.Close)

	s := engine.New(urlConfig(noSlots.URL))
	stop := runSupervisor(t, s)
	poll(t, "active without /slots", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	if len(c.Models) != 1 || c.Models[0].SlotsFree != 2 {
		t.Errorf("models = %+v, want %s with 2 slots (the configured fallback)", c.Models, testModel)
	}
	stop()
}

// TestConfigErrors pins fail-fast: a config that can never succeed
// returns an error from Run without starting anything.
func TestConfigErrors(t *testing.T) {
	spawn := engine.Config{
		Identity: "x",
		Command:  []string{"/bin/llama-server"},
		Models:   []engine.ModelSpec{{ID: "m", Path: "/m.gguf", Port: 8101, Parallel: 1}},
	}
	url := engine.Config{
		Identity: "x",
		URL:      "http://127.0.0.1:1",
		Models:   []engine.ModelSpec{{ID: "m", Parallel: 1}},
	}
	for name, mutate := range map[string]func(*engine.Config){
		"no identity":             func(c *engine.Config) { c.Identity = "" },
		"neither url nor command": func(c *engine.Config) { c.URL, c.Command = "", nil },
		"url and command both":    func(c *engine.Config) { c.URL, c.Command = "http://x", []string{"bin"} },
		"no models":               func(c *engine.Config) { c.Models = nil },
		"duplicate model id":      func(c *engine.Config) { c.Models = append(c.Models, c.Models[0]) },
		"url mode with two models": func(c *engine.Config) {
			c.Models = append(c.Models, engine.ModelSpec{ID: "m2", Parallel: 1})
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
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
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
		t.Errorf("probe's device argument = %+v, want the mock's cpu device", gotDev)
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

// TestQueueDepthInjected pins the queue half: the advertisement
// carries whatever the job path's counter says, without waiting for
// the probe loops (the composition is not health-gated).
func TestQueueDepthInjected(t *testing.T) {
	_, srv := startMock(t, nil)
	cfg := urlConfig(srv.URL)
	cfg.QueueDepth = func() int { return 3 }
	s := engine.New(cfg) // no Run: the counter is read per frame
	if c := s.Capacity(); c.Queue.Depth != 3 {
		t.Errorf("queue depth = %d, want 3", c.Queue.Depth)
	}
}
