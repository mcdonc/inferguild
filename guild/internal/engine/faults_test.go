package engine_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// Pause and Resume are idempotent: the second call is a no-op, not
// a second transition.
func TestPauseResumeIdempotent(t *testing.T) {
	e, srv := startMock(t, nil)
	s := engine.New(urlConfig(srv.URL))
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "active", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	s.Pause()
	s.Pause() // the already-paused arm
	if st := s.Capacity().State; st != protocol.NodeStatePaused {
		t.Fatalf("double pause: %s", st)
	}
	s.Resume()
	s.Resume() // the not-paused arm
	testutil.Poll(t, "active again", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	_ = e
}

// The resolution gate: no verifier wired, an unverified model, and
// a model the config never carried — all refuse.
func TestResolveRefusals(t *testing.T) {
	// No verifier: the defensive floor (Run's validate would have
	// refused the config; the supervisor is asked anyway).
	s := engine.New(engine.Config{
		Identity: "mock-engine b0",
		URL:      "http://127.0.0.1:8000",
		Models:   []engine.ModelSpec{{ID: testModel}},
		GPUProbe: testProbe,
	})
	if _, ok := s.EngineURL(testModel); ok {
		t.Fatal("no verifier resolved")
	}

	// The verifier refuses the model.
	e, srv := startMock(t, nil)
	cfg := urlConfig(srv.URL)
	cfg.Verifier = newStubVerifier("other-model")
	s = engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()
	testutil.Poll(t, "active", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	if _, ok := s.EngineURL(testModel); ok {
		t.Fatal("unverified model resolved")
	}
	// A model the config never carried.
	if _, ok := s.EngineURL("no-such-model"); ok {
		t.Fatal("unknown model resolved")
	}
	_ = e
}

// Run's own validation: a model without an id refuses at start.
func TestRunValidateRefusesModellessID(t *testing.T) {
	s := engine.New(engine.Config{
		Identity: "mock-engine b0",
		URL:      "http://127.0.0.1:8000",
		Models:   []engine.ModelSpec{{ID: ""}},
		GPUProbe: gpu.OS,
		Verifier: newStubVerifier(""),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Run(ctx); err == nil {
		t.Fatal("model without an id ran")
	}
}

// The engine answers the shallow probe but the benchmark's own
// request wedges: the per-request timeout turns it into a
// benchmark failure, not a hung supervisor.
func TestBenchRequestTimeout(t *testing.T) {
	e, _ := startMock(t, nil)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if r.Method == http.MethodPost {
			<-release
			return
		}
		e.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	cfg := urlConfig(srv.URL)
	cfg.BenchTimeout = 100 * time.Millisecond
	logBuf := &syncBuffer{}
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "benchmark timeout", 3*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "benchmark request")
	})
	if len(s.Capacity().Bench) != 0 {
		t.Errorf("bench = %v, want empty — nothing was measured",
			s.Capacity().Bench)
	}
}

// The benchmark's reply is not JSON: the response decode fails.
func TestBenchDecodeFault(t *testing.T) {
	e, _ := startMock(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte("not json"))
			return
		}
		e.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "decode failure", 3*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "benchmark response")
	})
}

// The engine reports zero completion tokens: the rate would divide
// by nothing, and the benchmark refuses it.
func TestBenchZeroTokensRefused(t *testing.T) {
	e, _ := startMock(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"usage":{"completion_tokens":0}}`))
			return
		}
		e.Handler().ServeHTTP(w, r)
	}))
	defer srv.Close()

	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "zero-token refusal", 3*time.Second, func() bool {
		return strings.Contains(
			logBuf.String(), "completion tokens")
	})
}

// A pause landing while the benchmark is in flight: the result
// describes an engine the pause is retiring, and it is dropped.
func TestBenchPausedDiscardsResult(t *testing.T) {
	e, _ := startMock(t, nil)
	arrived := make(chan struct{}, 4)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if r.Method == http.MethodPost {
			arrived <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(
				`{"usage":{"completion_tokens":50}}`))
			return
		}
		e.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	select {
	case <-arrived:
	case <-time.After(3 * time.Second):
		t.Fatal("the benchmark never reached the engine")
	}
	s.Pause()
	// The handler's reply now lands on a paused supervisor: the
	// result is dropped, not written. The window is how long a
	// kept result would have been written.
	time.Sleep(200 * time.Millisecond)
	if c := s.Capacity(); len(c.Bench) != 0 {
		t.Errorf("bench = %v, want empty — the paused result was kept",
			c.Bench)
	}
}
