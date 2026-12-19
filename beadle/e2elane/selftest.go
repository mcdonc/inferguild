package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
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
		{
			"template",
			func() error { return checkTemplate(ctx, broken.url, gold) },
		},
		{
			"completion",
			func() error { return checkCompletion(ctx, broken.url, gold) },
		},
		{
			"completion-stream",
			func() error { return checkCompletionStream(ctx, broken.url, gold) },
		},
		{"prefill", func() error {
			_, err := checkPrefill(ctx, broken.url)
			return err
		}},
		{"reasoning", func() error { return checkReasoning(ctx, broken.url) }},
		{
			"reasoning-stream",
			func() error { return checkReasoningStream(ctx, broken.url) },
		},
	}

	var failures []string
	for _, c := range behaviorChecks {
		err := c.run()
		report.add(c.name, err)
		if err == nil {
			failures = append(
				failures,
				fmt.Sprintf(
					"check %s PASSED against the broken engine — the lane's detection is "+
						"broken",
					c.name,
				),
			)
			log.Error("selftest: detection failure", "check", c.name)
			continue
		}
		log.Info(
			"selftest: check failed as required",
			"check",
			c.name,
			"err",
			err,
		)
	}

	// Health, against the dead stub: a pass here means the shallow
	// check cannot detect a dead engine. (The broken stub's health is
	// green on purpose — that is the case the behavior checks, not
	// the probe, must catch.)
	healthErr := checkHealth(ctx, dead.url)
	report.add("health", healthErr)
	if healthErr == nil {
		failures = append(
			failures,
			"check health PASSED against the dead engine — the lane's detection is "+
				"broken",
		)
	} else {
		log.Info(
			"selftest: check failed as required",
			"check",
			"health",
			"err",
			healthErr,
		)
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
		log.Info(
			"selftest: supervisor flipped unhealthy as required",
			"stub",
			"broken",
		)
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
		return fmt.Errorf(
			"selftest: the lane cannot detect a broken engine (%d detection failures)",
			len(failures),
		)
	}
	fmt.Fprintf(
		os.Stderr,
		"engine-lane: selftest passed — every check fails against the broken "+
			"engine, no supervisor reaches active\n",
	)
	return nil
}

// supervisorRefusesActive runs a real supervisor in URL mode against
// one of the stubs and asserts the verdict: wantUnhealthy expects the
// green-health stub to flip unhealthy BECAUSE ITS BENCHMARK FAILED —
// the member-facing alert must name the self-benchmark, so a future
// supervisor that misattributes the failure still fails this control
// — and !wantUnhealthy expects the dead-health stub to never reach
// active.
func supervisorRefusesActive(
	ctx context.Context,
	stubURL string,
	log *slog.Logger,
	wantUnhealthy bool,
) error {
	capture := &logCapture{}
	supLog := slog.New(capture)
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
		Log:            supLog,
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
				return fmt.Errorf(
					"supervisor advertised active against a broken engine",
				)
			}
			if c.State == protocol.NodeStateUnhealthy {
				sawUnhealthy = true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if wantUnhealthy && !sawUnhealthy {
		return fmt.Errorf(
			"supervisor never flipped unhealthy against the green-health broken engine",
		)
	}
	if wantUnhealthy {
		if !capture.saidBenchmarkFailed() {
			return fmt.Errorf(
				"the unhealthy alert never named the self-benchmark (alerts seen: %s)",
				capture.summary(),
			)
		}
	}
	return nil
}

// logCapture is the slog handler the selftest points the supervisor
// at: it records the member-facing alert lines so the negative
// control can assert WHY the node went unhealthy, not just that it
// did.
type logCapture struct {
	mu     sync.Mutex
	alerts []string
}

func (c *logCapture) Enabled(
	_ context.Context,
	_ slog.Level,
) bool {
	return true
}

func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	if !strings.Contains(r.Message, "engine unhealthy") {
		return nil
	}
	params := strings.Builder{}
	r.Attrs(func(a slog.Attr) bool {
		params.WriteString(a.Value.String())
		return true
	})
	c.mu.Lock()
	c.alerts = append(c.alerts, params.String())
	c.mu.Unlock()
	return nil
}

func (c *logCapture) WithAttrs(attrs []slog.Attr) slog.Handler { return c }

func (c *logCapture) WithGroup(name string) slog.Handler { return c }

func (c *logCapture) saidBenchmarkFailed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.alerts {
		if strings.Contains(a, "self-benchmark failed") {
			return true
		}
	}
	return false
}

func (c *logCapture) summary() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.alerts) == 0 {
		return "none"
	}
	return strings.Join(c.alerts, " | ")
}

// acceptAllVerifier is the selftest's trust-gate stand-in: the
// broken-engine verdict is the supervisor's health/benchmark
// machinery, not the catalog gate, so the gate here simply opens.
type acceptAllVerifier struct{}

func (acceptAllVerifier) Verified(
	model string,
) (digest, artifact, assurance string, ok bool) {
	return "sha256:stub", "/dev/null", protocol.AssuranceHashVerified, true
}

func (acceptAllVerifier) Generation() uint64 { return 1 }

func (acceptAllVerifier) Wait(
	ctx context.Context,
	gen uint64,
) bool {
	return true
}

// stub is the deliberately broken engine stand-in: real HTTP, wrong
// behavior, every route shape-shaped.
type stub struct {
	server *http.Server
	url    string
}

// brokenStubRoutes: green health, broken behavior — the exact
// shape a shallow health check waves through and a benchmark
// catches. The behavioral routes answer 200 with plausible but
// WRONG payloads, so the suite's decode-and-compare machinery is
// what fails, not the transport: the selftest pins that the checks
// catch a lying engine, not a dead socket.
func brokenStubRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/slots", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// A well-formed array whose every assertion-relevant field is
		// wrong: ids out of order, no context — the check must decode
		// this and fail on its own assertions, not on transport or
		// decode errors.
		fmt.Fprint(w, `[{"id":1,"n_ctx":0},{"id":0,"n_ctx":0}]`)
	})
	mux.HandleFunc(
		"/apply-template",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"prompt":"<wrong> template"}`)
		},
	)
	mux.HandleFunc(
		"/v1/chat/completions",
		func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(requestBody(req), `"stream":true`) {
				// Stream: shaped SSE whose text lies, [DONE] included.
				fmt.Fprint(
					w,
					"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n"+
						"data: {\"choices\":[{\"delta\":{\"content\":\"stub\"}}]}\n\n"+
						"data: [DONE]\n\n",
				)
				return
			}
			// Non-stream: a shaped body whose every field lies — wrong
			// content, wrong usage, no timings.
			fmt.Fprint(
				w,
				`{"choices":[{"message":{"content":"stub says no"},`+
					`"finish_reason":"stop"}],"usage":{"prompt_tokens":0,`+
					`"completion_tokens":0}}`,
			)
		},
	)
}

// requestBody re-reads a small request body (the stub's callers
// send tiny JSON; the chat handlers need the stream flag from it).
func requestBody(req *http.Request) string {
	b, _ := io.ReadAll(io.LimitReader(req.Body, 4096))
	return string(b)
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
