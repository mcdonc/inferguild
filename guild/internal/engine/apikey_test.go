package engine_test

// The engine credential (#153): the beadle stamps a resolved api_key
// as an Authorization: Bearer header on engine calls, sends nothing
// when the engine takes no credential, and treats a 401 as its own
// unhealthy reason — "engine refused credentials" — not a generic
// flap. The guildhall sees none of this, so the reason has to speak
// for itself in the journal.

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// TestProbeStampsAPIKey pins #153's transport: a model whose engine
// demands a credential receives it as an Authorization: Bearer
// header on the engine calls.
func TestProbeStampsAPIKey(t *testing.T) {
	var mu sync.Mutex
	var gotAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if a := r.Header.Get("Authorization"); a != "" {
			gotAuth = a
		}
		mu.Unlock()
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK) // empty body, the vLLM shape
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := urlConfig(srv.URL)
	cfg.Models[0].APIKey = "sk-test-key"
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "the engine calls carry the key", 2*time.Second,
		func() bool {
			mu.Lock()
			defer mu.Unlock()
			return gotAuth == "Bearer sk-test-key"
		})
}

// TestNoKeySendsNoHeader: an engine that takes no credential gets no
// Authorization header — the optional key stays optional.
func TestNoKeySendsNoHeader(t *testing.T) {
	var mu sync.Mutex
	healthCalls, sawAuth := 0, false
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Header.Get("Authorization") != "" {
			sawAuth = true
		}
		if r.URL.Path == "/health" {
			healthCalls++
		}
		mu.Unlock()
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := urlConfig(srv.URL) // no APIKey
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "the engine gets probed", 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return healthCalls > 0
	})
	mu.Lock()
	defer mu.Unlock()
	if sawAuth {
		t.Error("an open engine received an Authorization header")
	}
}

// TestRefusedCredentialsIsItsOwnReason: a 401 — the rotated-key case
// — must not be a generic flap. The node goes unhealthy, and the
// journal's reason names the credential.
func TestRefusedCredentialsIsItsOwnReason(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "a 401 engine goes unhealthy on its own reason",
		2*time.Second, func() bool {
			return strings.Contains(logBuf.String(),
				"engine refused credentials")
		})
	if !stateIs(s, protocol.NodeStateUnhealthy) {
		t.Errorf("state = %s, want unhealthy", s.Capacity().State)
	}
}

// TestEngineKeyGated: EngineKey is gated the way EngineURL is — a
// verified model gets its engine's credential, and an unverified or
// unknown model gets nothing. The job and challenge runners stamp a
// non-empty answer as the engine request's Authorization header.
func TestEngineKeyGated(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK) // empty body, the vLLM shape
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := urlConfig(srv.URL)
	cfg.Models[0].APIKey = "sk-resolved"
	// A configured model the verifier does not know: no credential.
	cfg.Models = append(cfg.Models, engine.ModelSpec{ID: "unverified-model"})
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "the endpoint derives", 2*time.Second, func() bool {
		return s.EngineKey(testModel) == "sk-resolved"
	})
	if got := s.EngineKey("unverified-model"); got != "" {
		t.Errorf("EngineKey(unverified-model) = %q, want empty", got)
	}
	if got := s.EngineKey("not-configured"); got != "" {
		t.Errorf("EngineKey(not-configured) = %q, want empty", got)
	}

	// Fail-closed: a config with no verifier yields no credential.
	ns := engine.New(engine.Config{})
	if got := ns.EngineKey(testModel); got != "" {
		t.Errorf("EngineKey with no verifier = %q, want empty", got)
	}
}

// TestBenchRefusedCredentialsIsItsOwnReason: the credential gap is
// in the job path too. An engine that answers the health probe but
// refuses the benchmark's generation with a 401 names the credential
// in the journal, not a generic flap.
func TestBenchRefusedCredentialsIsItsOwnReason(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK) // empty body, the vLLM shape
			return
		}
		http.Error(w, "nope", http.StatusUnauthorized)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "a 401-ing bench names the credential",
		2*time.Second, func() bool {
			return strings.Contains(logBuf.String(),
				"engine refused credentials")
		})
	if !stateIs(s, protocol.NodeStateUnhealthy) {
		t.Errorf("state = %s, want unhealthy", s.Capacity().State)
	}
}

// TestRedirectIsRefusedOnEngineCalls: an engine endpoint is a fixed
// process. A redirect means the url is wrong or a proxy fronts it,
// and following one would carry the member's credential to an
// endpoint nobody configured. The probe fails with the honest reason.
func TestRedirectIsRefusedOnEngineCalls(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/login", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	logBuf := &syncBuffer{}
	cfg := urlConfig(srv.URL)
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)
	defer stop()

	testutil.Poll(t, "a redirecting engine is refused",
		2*time.Second, func() bool {
			return strings.Contains(logBuf.String(),
				"the engine answered a redirect")
		})
	if !stateIs(s, protocol.NodeStateUnhealthy) {
		t.Errorf("state = %s, want unhealthy", s.Capacity().State)
	}
}
