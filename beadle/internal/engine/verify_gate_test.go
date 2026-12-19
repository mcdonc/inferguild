package engine_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/protocol"
)

// The verification gate's supervisor-level pins (#43): a model the
// catalog does not vouch for is absent from the advertisement, the
// bench, and job resolution; a catalog landing mid-run flips the
// advertisement and the spawn set without a restart. The store's
// own refusal rules (signature, build floor, shard hashes) are
// pinned in the verify package; this file pins what the gates do
// with a refusal.

// TestUnverifiedModelIsNeverAdvertised pins §3 at the source: a
// refused model is in no frame, so the guildhall cannot route to it
// — the rule enforced where the frame is built, not downstream
// where a frame might already have moved.
func TestUnverifiedModelIsNeverAdvertised(t *testing.T) {
	_, srv := startMock(t, nil)
	cfg := urlConfig(srv.URL)
	v := newStubVerifier() // nothing verified: the refused-catalog world
	cfg.Verifier = v
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	poll(t, "active with nothing verified", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	c := s.Capacity()
	if len(c.Models) != 0 || len(c.Bench) != 0 {
		t.Errorf(
			"models/bench = %+v/%+v, want empty — an unverified model is never "+
				"advertised, never benchmarked",
			c.Models,
			c.Bench,
		)
	}
	if url, ok := s.EngineURL(testModel); ok {
		t.Errorf(
			"EngineURL(%q) = %q, refused — an unverified model resolves for no job",
			testModel,
			url,
		)
	}

	// The catalog lands (SetCatalog's move: the verified set changes,
	// the waiters wake) — the model appears with its manifest digest,
	// without anyone touching the supervisor.
	v.set(testModel, "sha256:manifest")
	poll(
		t,
		"the verified model in the advertisement",
		2*time.Second,
		func() bool {
			c := s.Capacity()
			return len(c.Models) == 1 &&
				c.Models[0].Digest == "sha256:manifest" &&
				c.Bench[testModel+"_tok_s"] > 0
		},
	)
	if _, ok := s.EngineURL(testModel); !ok {
		t.Error("a verified model does not resolve for jobs")
	}
	stop()
}

// TestSpawnGateWaitsForVerification pins verify-before-load,
// literally: no verified manifest, no weights in VRAM, no process —
// and the catalog's arrival spawns it, no restart, no backoff.
func TestSpawnGateWaitsForVerification(t *testing.T) {
	t.Setenv("ENGINE_CHILD", "1")
	marker := filepath.Join(t.TempDir(), "marker")
	t.Setenv("ENGINE_CHILD_MARKER", marker)

	model := childModel(t, freePort(t))
	cfg := spawnConfig(model)
	v := newStubVerifier() // refused: the pre-catalog world
	cfg.Verifier = v
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	// Several restart-loop passes: the gate holds the whole time.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(marker); err == nil &&
			strings.TrimSpace(string(b)) != "" {
			t.Fatalf("an unverified model spawned an engine child:\n%s", b)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if stateIs(s, protocol.NodeStateActive) {
		t.Fatal("a node with nothing verified says active")
	}

	v.set(model.ID, "sha256:manifest")
	poll(
		t,
		"active after the catalog verifies the model",
		3*time.Second,
		func() bool {
			return stateIs(s, protocol.NodeStateActive)
		},
	)
	// The loaded artifact is the manifest's, not the configured path
	// blind — the child's -m names the verified shard.
	if b, err := os.ReadFile(marker); err != nil ||
		strings.Count(strings.TrimSpace(string(b)), "spawn") < 1 {
		t.Fatalf("the verified model never spawned: %v", err)
	}
	stop()
}

// TestSlotChurnDoesNotUnproveTheNode pins the bench invalidation's
// keying (#43): slots_free moves with every job the engine serves,
// and a slot movement is not a reason to un-prove the node — the
// benchmark's validity hangs on the verified artifact's identity,
// not the live load. A node whose slots churn while healthy stays
// active; the flapping shape (every movement dropping the bench and
// flipping §3's routing signal off) is what this test refuses.
func TestSlotChurnDoesNotUnproveTheNode(t *testing.T) {
	eng, srv := startMock(t, nil)
	s := engine.New(urlConfig(srv.URL))
	stop := runSupervisor(t, s)

	poll(t, "active before the churn", 2*time.Second, func() bool {
		return stateIs(s, protocol.NodeStateActive)
	})
	// The engine's slots churn: busy, free, busy — the shape of a
	// node serving guild jobs. Every probe sees a different slot
	// count; the model's identity never moves. The state is sampled
	// mid-churn on purpose: the bug this pins is a flap DURING load,
	// invisible once the churn stops and the re-bench lands.
	unhealthy := 0
	flip := 0
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		if flip%2 == 0 {
			eng.SetSlotsBusy(2)
		} else {
			eng.SetSlotsBusy(0)
		}
		flip++
		time.Sleep(20 * time.Millisecond) // several health ticks' worth
		if stateIs(s, protocol.NodeStateUnhealthy) {
			unhealthy++
		}
	}
	eng.SetSlotsBusy(0)
	if unhealthy > 0 {
		t.Fatalf(
			"the node went unhealthy in %d of %d samples while its slots churned — "+
				"slot movement un-proved a healthy node",
			unhealthy,
			flip,
		)
	}
	c := s.Capacity()
	if rate := c.Bench[testModel+"_tok_s"]; rate <= 0 {
		t.Errorf(
			"bench = %v after the churn — slot movement must not invalidate a rate "+
				"the artifact still backs",
			c.Bench,
		)
	}
	stop()
}

// TestUnverifiedBenchIsNotMeasured is the work-side pin: the self-
// benchmark's 50-token generation is real work on the member's GPU,
// and the rate of a model that may not serve measures nothing the
// guildhall may route against. (The advertisement-half pin lives in
// TestUnverifiedModelIsNeverAdvertised; this one pins that no bench
// request even reaches the engine.)
func TestUnverifiedBenchIsNotMeasured(t *testing.T) {
	eng, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: testModel, Parallel: 2}},
		TokenDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Every chat-completions body the engine receives lands in the
	// channel: the health and slot probes are filtered out, so any
	// delivery is a generation — a refused model generates nothing.
	requests := make(chan string, 64)
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				eng.Handler().ServeHTTP(w, r)
				return
			}
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			select {
			case requests <- string(b):
			default:
			}
			eng.Handler().ServeHTTP(w, r)
		}),
	)
	t.Cleanup(srv.Close)

	cfg := urlConfig(srv.URL)
	cfg.Verifier = newStubVerifier() // refused
	s := engine.New(cfg)
	stop := runSupervisor(t, s)

	// Several benchmark passes' worth of time: a refused model
	// generates nothing.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case b := <-requests:
			t.Fatalf("a refused model was asked to generate: %s", b)
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
}
