package engine_test

import (
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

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
	stop, _ := runSupervisor(t, s)

	testutil.Poll(t, "active behind an empty-body /health", 2*time.Second,
		func() bool {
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

// TestCustomHealthPathIsProbed pins #505: an engine that answers
// health at a path other than the contract's /health — the
// K8s-shaped /healthz, the Olares engine app's own shape — goes
// active when the config names its path. The probe GETs the
// configured path; the default /health stays a 404 this engine
// never sees.
func TestCustomHealthPathIsProbed(t *testing.T) {
	mock, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: testModel, Parallel: 1}},
		TokenDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK) // 200, no body — the probe's verdict is the 200
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r) // the contract's path, not this engine's
	})
	mux.HandleFunc("GET /slots", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r) // vLLM speaks no /slots
	})
	mux.Handle("/", mock.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := urlConfig(srv.URL)
	cfg.HealthPath = "/healthz"
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)

	testutil.Poll(t, "active behind a /healthz health path", 2*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		})
	stop()
}

// TestDefaultHealthPathIgnoresHealthz pins the negative side of
// #505: an engine that answers only /healthz stays unhealthy when
// the config states no health path. The probe sends the default
// /health, the 404 fails it, and the node never reaches active —
// the configured path is the only way onto a /healthz engine.
func TestDefaultHealthPathIgnoresHealthz(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /slots", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL) // no HealthPath: the default /health
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)

	testutil.Poll(t, "the default-path probe's alert logged", 2*time.Second,
		func() bool {
			return strings.Contains(logBuf.String(), "health probe")
		})
	if c := s.Capacity(); c.State == protocol.NodeStateActive {
		t.Errorf(
			"state = %q, want not active — an unset health_path probes "+
				"/health, and this engine 404s it", c.State)
	}
	stop()
}

// TestTruncatedHealthBodyIsUnhealthy pins the other side of the
// same edge: an empty body is the contract's silence, but a body
// that starts as JSON and breaks is a broken answer. The probe
// fails it, and the node never goes active on it. The pre-fix code
// failed this shape too — the test is a guard against a future
// over-broad relaxation of the empty-body rule, not a discriminator
// of this fix's boundary.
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
	stop, _ := runSupervisor(t, s)

	// The probe ran and failed it: the alert names the health probe,
	// and the node never reaches active on a broken answer.
	testutil.Poll(t, "the truncated-body alert logged", 2*time.Second,
		func() bool {
			return strings.Contains(logBuf.String(), "health probe")
		})
	if c := s.Capacity(); c.State == protocol.NodeStateActive {
		t.Errorf(
			"state = %q, want not active — "+
				"a truncated health body is a broken answer", c.State)
	}
	stop()
}

// TestDeadConnectionHealthProbeFails pins the boundary the
// empty-body rule must not cross. A connection that accepts and
// closes without answering is not an empty health answer, it is no
// answer at all: the client's error unwraps to io.EOF too, so a
// fix keyed on that sentinel alone would wave the dead endpoint
// through, leave the node advertising active while jobs fail, and
// miss the health alarm. The probe must fail it — the alert names
// the health probe, and the node never reaches active.
func TestDeadConnectionHealthProbeFails(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	// Accept and close, no response ever: the probe's Do fails with
	// a wrapped io.EOF, the shape that must not be forgiven.
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	logBuf := &syncBuffer{}
	cfg := urlConfig("http://" + ln.Addr().String())
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)

	testutil.Poll(t, "dead endpoint's health-probe alert logged", 2*time.Second,
		func() bool {
			return strings.Contains(logBuf.String(), "health probe")
		})
	if c := s.Capacity(); c.State == protocol.NodeStateActive {
		t.Errorf(
			"state = %q, want not active — "+
				"a connection that dies before answering is not an empty body",
			c.State)
	}
	stop()
}
