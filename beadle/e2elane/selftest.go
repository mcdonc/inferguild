package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/beadle/internal/gpu"
	"github.com/mcdonc/inferguild/protocol"
)

// The negative control (issue #57's acceptance: "a deliberately
// broken engine build fails the real lane — pinned by test"). The
// suite runs against a stand-in that speaks the engine's shape but
// lies about its behavior, and every behavioral check must fail; two
// supervisors pointed at the stand-ins must never advertise active.
// Any check that passes against the broken stand-in means the lane's
// detection is broken, and the lane fails itself.
//
// Two stand-ins split the failure the self-benchmark exists to catch
// from the one the probe catches:
//
//   - brokenStub: green /health, broken everything else — the
//     dangerous build, the one a shallow health check would wave
//     through. The suite's behavior checks must all fail on it, and
//     the supervisor must flip unhealthy (health green, benchmark
//     red), never active.
//   - deadStub: /health fails — the obvious build. The supervisor
//     must never reach active, and the health check must fail.

func runSelftest(log *slog.Logger) error {
	gold, err := loadGoldens(defaultGolden, false)
	if err != nil {
		// The behavioral checks must fail against the stub for the
		// right reason — a real comparison against a real golden — so
		// the goldens must exist even though the stub is never right.
		return fmt.Errorf("selftest needs the checked-in goldens: %w", err)
	}

	broken := newStub(brokenStubRoutes)
	defer broken.close()
	dead := newStub(deadStubRoutes)
	defer dead.close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	report := newReport(&enginePin{}, "stub")

	// Every behavioral check runs against the green-health broken
	// stub, where each must fail. A pass would mean the lane cannot
	// detect the breakage — the one verdict the selftest refuses.
	behaviorChecks := []check{
		{"slots", func() error { return checkSlots(ctx, broken.url, 2) }},
		{"template", func() error { return checkTemplate(ctx, broken.url, gold) }},
		{"completion", func() error { return checkCompletion(ctx, broken.url, gold) }},
		{"completion-stream", func() error { return checkCompletionStream(ctx, broken.url, gold) }},
		{"prefill", func() error {
			_, err := checkPrefill(ctx, broken.url)
			return err
		}},
		{"reasoning", func() error { return checkReasoning(ctx, broken.url) }},
		{"reasoning-stream", func() error { return checkReasoningStream(ctx, broken.url) }},
	}

	var failures []string
	for _, c := range behaviorChecks {
		err := c.run()
		report.add(c.name, err)
		if err == nil {
			failures = append(failures, fmt.Sprintf("check %s PASSED against the broken engine — the lane's detection is broken", c.name))
			log.Error("selftest: detection failure", "check", c.name)
			continue
		}
		log.Info("selftest: check failed as required", "check", c.name, "err", err)
	}

	// Health, against the dead stub: a pass here means the shallow
	// check cannot detect a dead engine. (The broken stub's health is
	// green on purpose — that is the case the behavior checks, not
	// the probe, must catch.)
	healthErr := checkHealth(ctx, dead.url)
	report.add("health", healthErr)
	if healthErr == nil {
		failures = append(failures, "check health PASSED against the dead engine — the lane's detection is broken")
	} else {
		log.Info("selftest: check failed as required", "check", "health", "err", healthErr)
	}

	// The supervisor half: green-health-broken-behavior must flip
	// unhealthy (the benchmark's verdict — the case the
	// self-benchmark exists to catch), and dead health must never
	// reach active. Both prove the supervisor refuses a broken
	// build, which is the lane's own failure mode on a bad bundle.
	if err := supervisorRefusesActive(ctx, broken.url, log, true); err != nil {
		failures = append(failures, err.Error())
		report.add("supervisor-broken-unhealthy", err)
	} else {
		report.add("supervisor-broken-unhealthy", nil)
		log.Info("selftest: supervisor flipped unhealthy as required", "stub", "broken")
	}
	if err := supervisorRefusesActive(ctx, dead.url, log, false); err != nil {
		failures = append(failures, err.Error())
		report.add("supervisor-dead-never-active", err)
	} else {
		report.add("supervisor-dead-never-active", nil)
		log.Info("selftest: supervisor never went active as required", "stub", "dead")
	}

	if len(failures) > 0 {
		for _, f := range failures {
			fmt.Fprintf(os.Stderr, "engine-lane: selftest: %s\n", f)
		}
		return fmt.Errorf("selftest: the lane cannot detect a broken engine (%d detection failures)", len(failures))
	}
	fmt.Fprintf(os.Stderr, "engine-lane: selftest passed — every check fails against the broken engine, no supervisor reaches active\n")
	return nil
}

// supervisorRefusesActive runs a real supervisor in URL mode against
// one of the stubs and asserts the verdict: wantUnhealthy expects the
// green-health stub to flip unhealthy (its benchmark fails — the
// case the self-benchmark exists to catch), and !wantUnhealthy
// expects the dead-health stub to never reach active.
func supervisorRefusesActive(ctx context.Context, stubURL string, log *slog.Logger, wantUnhealthy bool) error {
	sup := engine.New(engine.Config{
		Identity:       "engine-lane-stub b0",
		URL:            stubURL,
		Models:         []engine.ModelSpec{{ID: "stub-model", Parallel: 2}},
		GPUProbe:       gpu.OS,
		Verifier:       acceptAllVerifier{},
		HealthInterval: 20 * time.Millisecond,
		BenchInterval:  20 * time.Millisecond,
		RequestTimeout: time.Second,
		BenchTimeout:   time.Second,
		Log:            log,
	})
	done := make(chan error, 1)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { done <- sup.Run(runCtx) }()

	deadline := time.Now().Add(3 * time.Second)
	sawUnhealthy := false
	for time.Now().Before(deadline) {
		c := sup.Capacity()
		if c != nil {
			if c.State == protocol.NodeStateActive {
				return fmt.Errorf("supervisor advertised active against a broken engine")
			}
			if c.State == protocol.NodeStateUnhealthy {
				sawUnhealthy = true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if wantUnhealthy && !sawUnhealthy {
		return fmt.Errorf("supervisor never flipped unhealthy against the green-health broken engine")
	}
	return nil
}

// acceptAllVerifier is the selftest's trust-gate stand-in: the
// broken-engine verdict is the supervisor's health/benchmark
// machinery, not the catalog gate, so the gate here simply opens.
type acceptAllVerifier struct{}

func (acceptAllVerifier) Verified(model string) (digest, artifact string, ok bool) {
	return "sha256:stub", "/dev/null", true
}

func (acceptAllVerifier) Generation() uint64 { return 1 }

func (acceptAllVerifier) Wait(ctx context.Context, gen uint64) bool { return true }

// stub is the deliberately broken engine stand-in: real HTTP, wrong
// behavior, every route shape-shaped.
type stub struct {
	server *http.Server
	url    string
}

// brokenStubRoutes: green health, broken everything else — the exact
// shape a shallow health check waves through and a benchmark catches.
func brokenStubRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/slots", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Not an array: the shape the probe decodes fail on.
		fmt.Fprint(w, `{"slots":"all of them, honest"}`)
	})
	// Every behavioral route: an error the checks must read as
	// failure.
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"stub: deliberately broken"}`, http.StatusInternalServerError)
	})
}

// deadStubRoutes: the obvious broken build — health fails.
func deadStubRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"stub: dead"}`, http.StatusInternalServerError)
	})
}

func newStub(routes func(*http.ServeMux)) *stub {
	mux := http.NewServeMux()
	routes(mux)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		// A lane that cannot even listen is a hard error.
		panic(fmt.Sprintf("engine-lane: selftest stub: %v", err))
	}
	s := &stub{
		server: &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second},
		url:    "http://" + l.Addr().String(),
	}
	go func() { _ = s.server.Serve(l) }()
	return s
}

func (s *stub) close() { _ = s.server.Close() }
