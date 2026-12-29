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
