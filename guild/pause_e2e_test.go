package main

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/ctl"
	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/pause"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/protocol"
)

// pauseStack is the daemon's whole #22 wiring — the authority, its
// effects (wirePause), the probe's reports, the dialer's Paused
// seam, the control socket — exactly as main assembles it, run
// against a real hub and a real mock engine.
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

// startPauseStack builds and runs the stack. The probe's timings
// are the engine tests' milliseconds; the hub keeps its default
// 10s heartbeat, so any registry flip inside the polls is the
// on-change poke, not the cadence.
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
	// The catalog loop (#43): the gates read the signed manifest like
	// production's do.
	cl := newCatalogLoop(t, "mock-8b-q4")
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
		Identity:          e2eIdentity,
		URL:               mockSrv.URL,
		Models:            []engine.ModelSpec{{ID: "mock-8b-q4"}},
		GPUProbe:          gpu.OS,
		HealthInterval:    20 * time.Millisecond,
		BenchInterval:     10 * time.Second,
		RequestTimeout:    2 * time.Second,
		ProbeInterval:     15 * time.Millisecond,
		ProbeFloor:        time.Millisecond,
		ProbeRecoverCount: 2,
		ProbeTimeout:      2 * time.Second,
		// The hold on re-entry (#268) shrunk to a few ticks, so the
		// end-to-end recovery test runs in milliseconds.
		PauseCooldown: 150 * time.Millisecond,
		OnContention:  func(reason string) { auth.AutoPause(reason) },
		OnRecovery:    func() { auth.AutoResume() },
		Verifier:      cl.Store, // no verified manifest, no advertisement (#43)
		Log:           log,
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

// registryState reports the node's state as the guildhall sees it.
func (s *pauseStack) registryState() (string, bool) {
	n, ok := s.h.Get("n_p22")
	if !ok {
		return "", false
	}
	return n.State, n.Connected
}

// TestControlSocketPauseResume is the manual path's acceptance over
// the whole stack: `guild pause` (the CLI's own transport, ctl.Call)
// lands a paused advertisement in the guildhall's registry within
// moments — the hub's heartbeat is 10s, so only the on-change poke
// explains the speed — the connection stays up (§3: paused is an
// advertisement, not a disconnect), and `guild resume` returns the
// node to active with the engine re-proven.
func TestControlSocketPauseResume(t *testing.T) {
	s := startPauseStack(t)
	poll(t, "node active in the registry", 3*time.Second, func() bool {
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
	poll(t, "node paused in the registry", 3*time.Second, func() bool {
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
	poll(t, "node active again after resume", 3*time.Second, func() bool {
		st, _ := s.registryState()
		return st == protocol.NodeStateActive
	})
}

// TestProbePauseEndToEnd is the automatic path's acceptance over
// the whole stack, with the TTFT injected through the mock engine:
// the collapse pauses the node in the guildhall (the member's GPU
// is busy; the router stops seeing it), and the pace's recovery
// resumes it. A manual pause in the middle parks the probe —
// stickiness, end to end: recovery readings arrive and the node
// stays paused until `guild resume`.
func TestProbePauseEndToEnd(t *testing.T) {
	s := startPauseStack(t)
	poll(t, "node active in the registry", 3*time.Second, func() bool {
		st, conn := s.registryState()
		return conn && st == protocol.NodeStateActive
	})

	// Foreign load: TTFT collapses.
	s.mock.SetTokenDelay(400 * time.Millisecond)
	poll(t, "node auto-paused in the registry", 3*time.Second, func() bool {
		st, _ := s.registryState()
		return st == protocol.NodeStatePaused
	})

	// The coast clears: the probe recovers, the auto pause ends.
	s.mock.SetTokenDelay(3 * time.Millisecond)
	poll(t, "node active again after recovery", 5*time.Second, func() bool {
		st, _ := s.registryState()
		return st == protocol.NodeStateActive
	})

	// Stickiness: a manual pause out-ranks the probe. Collapse and
	// recovery both arrive under it, and neither lifts the pause.
	path := s.ctl.Path()
	if resp, err := ctl.Call(path, "pause"); err != nil || !resp.OK {
		t.Fatalf("manual pause: resp %+v err %v", resp, err)
	}
	poll(t, "node paused in the registry", 3*time.Second, func() bool {
		st, _ := s.registryState()
		return st == protocol.NodeStatePaused
	})
	s.mock.SetTokenDelay(400 * time.Millisecond)
	s.mock.SetTokenDelay(3 * time.Millisecond)
	time.Sleep(150 * time.Millisecond) // readings that must not lift it
	if st, _ := s.registryState(); st != protocol.NodeStatePaused {
		t.Fatalf("probe reading lifted a manual pause: state %s", st)
	}
	if resp, err := ctl.Call(path, "resume"); err != nil || !resp.OK {
		t.Fatalf("resume: resp %+v err %v", resp, err)
	}
	poll(t, "node active after guild resume", 3*time.Second, func() bool {
		st, _ := s.registryState()
		return st == protocol.NodeStateActive
	})
}

// TestRunControlCLI pins the CLI's own plumbing (the same code
// `guild pause` runs): no daemon is exit 1 with the path named,
// a live daemon answers with the state it landed on.
func TestRunControlCLI(t *testing.T) {
	dir := t.TempDir()
	// No daemon at the default path: the clear error, exit 1.
	if code, _, _ := execGuild(t, "pause", "--state", dir); code != 1 {
		t.Fatalf("no-daemon exit code %d, want 1", code)
	}

	auth := pause.New(nil)
	// The handler reads the dialer for the status command; this test
	// exercises pause/resume only, so a dialer with nothing running
	// behind it is the honest shape (no Run, no session, and no
	// capacity source — which Serving guards, never dereferences).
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
	// The ctl layer's unknown-command refusal: no CLI verb carries
	// it, but the runner's error path is the same one the verbs run.
	bogusCmd := newControlCmd("pause", "pause")
	if err := bogusCmd.ParseFlags([]string{"--state", dir}); err != nil {
		t.Fatal(err)
	}
	if code := runControl(discardLog(), "bogus", bogusCmd, nil); code != 1 {
		t.Fatalf("unknown-command exit code %d, want 1", code)
	}
	// The no-flags shape is deliberately unpinned here: it resolves
	// defaultStateDir(), which on a real box holds the operator's
	// running daemon — a unit test reaching it would pause the real
	// daemon. The explicit --state cases above pin the error path.
}
