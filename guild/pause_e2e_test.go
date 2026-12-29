package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/ctl"
	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/jobs"
	"github.com/mcdonc/inferguild/guild/internal/pause"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

type pauseStack struct {
	h    *hub.Hub
	hubS *httptest.Server
	mock *mockengine.Engine
	sup  *engine.Supervisor
	d    *dial.Dialer
	auth *pause.Authority
	ctl  *ctl.Server

	supCancel  context.CancelFunc
	dialCancel context.CancelFunc
	log        *syncBuffer
}

func startPauseStack(t *testing.T) *pauseStack {
	t.Helper()
	e, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
		TokenDelay: 3 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	mockSrv := httptest.NewServer(e.Handler())
	t.Cleanup(mockSrv.Close)

	logBuf := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logBuf, nil))

	cl := newCatalogLoop(t)
	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_p22": "ntok_p22"},
		Catalog: cl.Hub,
		Log:     log,
	})
	hubSrv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		hubSrv.Close()
		h.Close()
	})

	auth := pause.New(log)
	sup := engine.New(engine.Config{
		Identity:       e2eIdentity,
		URL:            mockSrv.URL,
		Models:         []engine.ModelSpec{{ID: "mock-8b-q4"}},
		GPUProbe:       gpu.OS,
		HealthInterval: 20 * time.Millisecond,
		BenchInterval:  10 * time.Second,
		RequestTimeout: 2 * time.Second,
		Verifier:       cl.Store,
		Log:            log,
	})
	d := dial.New(dial.Config{
		URL:         hubSrv.URL + "/node",
		Credentials: stubCreds{id: "n_p22", tok: "ntok_p22"},
		Daemon:      daemonReport(e2eIdentity),
		Capacity:    sup.Capacity,
		Catalog:     cl.Store.SetCatalog,
		Paused:      auth.Paused,
		Log:         log,
	})
	wirePause(auth, d, sup, 0)

	dir := t.TempDir()
	srv := startControl(dir, auth, d, log)
	if srv == nil {
		t.Fatal("control socket did not start")
	}
	t.Cleanup(func() { _ = srv.Close() })

	supCtx, supCancel := context.WithCancel(context.Background())
	t.Cleanup(supCancel)
	go func() { _ = sup.Run(supCtx) }()
	dialCtx, dialCancel := context.WithCancel(context.Background())
	t.Cleanup(dialCancel)
	go func() { _ = d.Run(dialCtx) }()
	go func() {
		for {
			select {
			case <-dialCtx.Done():
				return
			case <-sup.Changes():
				d.Notify()
			case <-auth.Changes():
				d.Notify()
			}
		}
	}()

	return &pauseStack{
		h: h, hubS: hubSrv, mock: e,
		sup: sup, d: d, auth: auth, ctl: srv,
		supCancel: supCancel, dialCancel: dialCancel, log: logBuf,
	}
}

func (s *pauseStack) registryState() (string, bool) {
	n, ok := s.h.Get("n_p22")
	if !ok {
		return "", false
	}
	return n.State, n.Connected
}

func TestControlSocketPauseResume(t *testing.T) {
	s := startPauseStack(t)
	testutil.Poll(t, "node active in the registry", 3*time.Second, func() bool {
		st, conn := s.registryState()
		return conn && st == protocol.NodeStateActive
	})

	path := s.ctl.Path()
	resp, err := ctl.Call(path, "pause")
	if err != nil {
		t.Fatalf("pause over the control socket: %v", err)
	}
	if !resp.OK || resp.State != protocol.NodeStatePaused ||
		resp.Kind != "manual" {
		t.Fatalf("pause response %+v", resp)
	}
	testutil.Poll(t, "node paused in the registry", 3*time.Second, func() bool {
		st, _ := s.registryState()
		return st == protocol.NodeStatePaused
	})
	if st, conn := s.registryState(); !conn {
		t.Fatalf(
			"connection dropped while paused (state %s) — §3 keeps it up",
			st,
		)
	}

	resp, err = ctl.Call(path, "resume")
	if err != nil {
		t.Fatalf("resume over the control socket: %v", err)
	}
	if !resp.OK || resp.State != protocol.NodeStateActive {
		t.Fatalf("resume response %+v", resp)
	}
	testutil.Poll(t, "node active again after resume", 3*time.Second, func() bool {
		st, _ := s.registryState()
		return st == protocol.NodeStateActive
	})
}

func TestRunControlCLI(t *testing.T) {
	dir := t.TempDir()

	if code, _, _ := execGuild(t, "pause", "--state", dir); code != 1 {
		t.Fatalf("no-daemon exit code %d, want 1", code)
	}

	auth := pause.New(nil)

	d := dial.New(dial.Config{
		Credentials: stubCreds{id: "n_p22", tok: "ntok_p22"},
	})
	srv := startControl(
		dir,
		auth,
		d,
		slog.New(slog.NewTextHandler(os.Stderr, nil)),
	)
	if srv == nil {
		t.Fatal("control socket did not start")
	}
	t.Cleanup(func() { _ = srv.Close() })

	if code, _, _ := execGuild(t, "pause", "--state", dir); code != 0 {
		t.Fatalf("pause exit code %d, want 0", code)
	}
	if !auth.Paused() {
		t.Fatal("CLI pause did not pause the authority")
	}
	if code, _, _ := execGuild(t, "resume", "--state", dir); code != 0 {
		t.Fatalf("resume exit code %d, want 0", code)
	}
	if auth.Paused() {
		t.Fatal("CLI resume did not resume the authority")
	}

	bogusCmd := newControlCmd("pause", "pause")
	if err := bogusCmd.ParseFlags([]string{"--state", dir}); err != nil {
		t.Fatal(err)
	}
	if code := runControl(discardLog(), "bogus", bogusCmd); code != 1 {
		t.Fatalf("unknown-command exit code %d, want 1", code)
	}

}

// inflightStack is the pause guarantee's full wire: a client-facing
// relay that routes jobs through the hub to this daemon's runner,
// the mock engine pacing one token slowly enough to pause inside a
// live generation, and the control socket that flips the authority.
type inflightStack struct {
	h      *hub.Hub
	srv    *httptest.Server
	auth   *pause.Authority
	d      *dial.Dialer
	cancel context.CancelFunc
	ctlP   string
}

func startInflightStack(t *testing.T, tokenDelay time.Duration) *inflightStack {
	t.Helper()

	cl := newCatalogLoop(t)
	e, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
		TokenDelay: tokenDelay,
	})
	if err != nil {
		t.Fatal(err)
	}
	engineSrv := httptest.NewServer(e.Handler())
	t.Cleanup(engineSrv.Close)

	logBuf := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logBuf, nil))

	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_inf": "ntok_inf"},
		Catalog: cl.Hub,
		Log:     log,
	})
	r := relay.New(
		relay.Config{Hub: h, Billing: &relay.Billing{Catalog: cl.Rates}},
	)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("/v1/chat/completions", r.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})

	auth := pause.New(log)
	sup := engine.New(engine.Config{
		Identity:       "mock-engine b0",
		URL:            engineSrv.URL,
		Models:         []engine.ModelSpec{{ID: "mock-8b-q4"}},
		GPUProbe:       gpu.OS,
		HealthInterval: 20 * time.Millisecond,
		BenchInterval:  10 * time.Second,
		Verifier:       cl.Store,
		Log:            log,
	})
	runner := jobs.New(jobs.Config{Resolve: sup.EngineURL, Log: log})
	// The dialer's deterministic jitter: the identity schedule.
	d := dial.New(dial.Config{
		URL:         srv.URL + "/node",
		Credentials: stubCreds{id: "n_inf", tok: "ntok_inf"},
		Daemon:      daemonReport("mock-engine b0"),
		Capacity:    sup.Capacity,
		Jobs:        runner.Run,
		Catalog:     cl.Store.SetCatalog,
		Paused:      auth.Paused,
		MinBackoff:  5 * time.Millisecond,
		MaxBackoff:  20 * time.Millisecond,
		Jitter:      func(d time.Duration) time.Duration { return d },
		Heartbeat:   25 * time.Millisecond,
		Log:         log,
	})
	// A pause drain far shorter than the live generation: the
	// effects' wait reports unclean and moves on while the request
	// is still streaming — exactly the raced shape the guarantee
	// must survive.
	wirePause(auth, d, sup, 100*time.Millisecond)

	dir := t.TempDir()
	ctlSrv := startControl(dir, auth, d, log)
	if ctlSrv == nil {
		t.Fatal("control socket did not start")
	}
	t.Cleanup(func() { _ = ctlSrv.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = d.Run(ctx) }()
	go func() { _ = sup.Run(ctx) }()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sup.Changes():
				d.Notify()
			case <-auth.Changes():
				d.Notify()
			}
		}
	}()

	testutil.Poll(t, "node active in the registry", 3*time.Second, func() bool {
		n, ok := h.Get("n_inf")
		return ok && n.Connected && n.State == protocol.NodeStateActive
	})
	return &inflightStack{
		h: h, srv: srv, auth: auth, d: d, cancel: cancel,
		ctlP: ctlSrv.Path(),
	}
}

// TestPauseDuringInflightRequest pins the guarantee issue #22's
// effects sequence makes over a live wire: a request that already
// started keeps its hours — it streams to its end even when the
// pause's bounded drain expires first — the registry flips paused
// while it streams, new work is refused while paused, and resume
// reopens the lane.
func TestPauseDuringInflightRequest(t *testing.T) {
	// 16 tokens at 40ms: a ~650ms generation, wide enough to pause
	// inside and short enough to keep the test quick.
	s := startInflightStack(t, 40*time.Millisecond)

	resp, err := http.Post(
		s.srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(
			`{"model":"mock-8b-q4","stream":true,`+
				`"messages":[{"role":"user","content":"hello guild"}]}`,
		),
	)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	// Read SSE lines until the first content delta: the generation
	// is live on the engine now.
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	live := false
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, `"content":"mock"`) {
			live = true
			break
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read SSE to the first delta: %v", err)
	}
	if !live {
		t.Fatal("the stream never produced a delta before the pause")
	}

	if respR, err := ctl.Call(s.ctlP, "pause"); err != nil ||
		!respR.OK || respR.State != protocol.NodeStatePaused {
		t.Fatalf("pause reply %+v, err %v", respR, err)
	}
	// The drain (100ms) expired unclean while the generation ran; the
	// registry still flips paused within the advertisement window.
	testutil.Poll(t, "node paused in the registry", 3*time.Second, func() bool {
		n, _ := s.h.Get("n_inf")
		return n.State == protocol.NodeStatePaused
	})
	if n, _ := s.h.Get("n_inf"); !n.Connected {
		t.Fatal("the connection dropped on pause — §3 keeps it up")
	}

	// New work while paused: the relay finds no active node and
	// refuses with capacity, not a crash and not a hang.
	refused, err := http.Post(
		s.srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(
			`{"model":"mock-8b-q4",`+
				`"messages":[{"role":"user","content":"second"}]}`,
		),
	)
	if err != nil {
		t.Fatalf("POST while paused: %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(refused.Body, 4096))
	refused.Body.Close()
	if refused.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf(
			"status while paused = %d (%s), want 503",
			refused.StatusCode,
			strings.TrimSpace(string(body)),
		)
	}

	// The in-flight request finishes: the rest of the stream runs to
	// [DONE] with the node paused — the live hour is lent to its end.
	sawDone := false
	sawMore := false
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, `"content":"mock"`) {
			sawMore = true
		}
		if strings.HasPrefix(line, "data: [DONE]") {
			sawDone = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read the paused stream's tail: %v", err)
	}
	if !sawMore {
		t.Error("the paused stream produced no further deltas")
	}
	if !sawDone {
		t.Error("the paused stream never reached [DONE]")
	}

	// Resume: the probe and re-benchmark re-prove the node, then new
	// work routes again.
	if respR, err := ctl.Call(s.ctlP, "resume"); err != nil ||
		!respR.OK || respR.State != protocol.NodeStateActive {
		t.Fatalf("resume reply %+v, err %v", respR, err)
	}
	testutil.Poll(t, "node active again after resume", 5*time.Second, func() bool {
		n, _ := s.h.Get("n_inf")
		return n.State == protocol.NodeStateActive
	})

	again, err := http.Post(
		s.srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(
			`{"model":"mock-8b-q4","stream":true,`+
				`"messages":[{"role":"user","content":"after resume"}]}`,
		),
	)
	if err != nil {
		t.Fatalf("POST after resume: %v", err)
	}
	defer again.Body.Close()
	if again.StatusCode != http.StatusOK {
		t.Fatalf("status after resume = %d", again.StatusCode)
	}
	payloads := ssePayloadsMain(t, again)
	if len(payloads) == 0 || payloads[len(payloads)-1] != "[DONE]" {
		t.Fatalf("the post-resume reply never finished: %d payloads", len(payloads))
	}
}

// ssePayloadsMain reads one SSE response's data lines — the e2e
// suite's ssePayloads for the internal test package.
func ssePayloadsMain(t *testing.T, resp *http.Response) []string {
	t.Helper()
	var out []string
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		out = append(out, strings.TrimPrefix(line, "data: "))
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	return out
}
