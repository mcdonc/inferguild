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
	if code := runControl(discardLog(), "bogus", bogusCmd, nil); code != 1 {
		t.Fatalf("unknown-command exit code %d, want 1", code)
	}

}
