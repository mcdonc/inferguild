package engine_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

func TestUnverifiedModelIsNeverAdvertised(t *testing.T) {
	_, srv := startMock(t, nil)
	cfg := urlConfig(srv.URL)
	v := newStubVerifier()
	cfg.Verifier = v
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)

	testutil.Poll(t, "active with nothing verified", 2*time.Second, func() bool {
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

	v.set(testModel, "sha256:manifest")
	testutil.Poll(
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

func TestSlotChurnDoesNotUnproveTheNode(t *testing.T) {
	eng, srv := startMock(t, nil)
	s := engine.New(urlConfig(srv.URL))
	stop, _ := runSupervisor(t, s)

	testutil.Poll(t, "active before the churn", 2*time.Second, func() bool {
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
		// The flap period is the stimulus: the gate must see the
		// slots flip to catch the unhealthy window.
		time.Sleep(20 * time.Millisecond)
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

func TestUnverifiedBenchIsNotMeasured(t *testing.T) {
	eng, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: testModel, Parallel: 2}},
		TokenDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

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
	cfg.Verifier = newStubVerifier()
	s := engine.New(cfg)
	stop, _ := runSupervisor(t, s)

	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case b := <-requests:
			t.Fatalf("a refused model was asked to generate: %s", b)
		default:
		}
		// The loop is the window: a refused model asked to generate
		// would surface on the channel inside it.
		time.Sleep(5 * time.Millisecond)
	}
	stop()
}
