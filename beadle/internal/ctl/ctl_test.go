package ctl_test

import (
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/ctl"
)

// startCtl serves a handler over a socket in a temp dir, returning
// the socket path.
func startCtl(t *testing.T, handle func(ctl.Request) ctl.Response) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "beadle.sock")
	srv, err := ctl.Listen(path, slog.New(slog.DiscardHandler), handle)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return path
}

// TestPauseResumeRoundTrip pins the exchange: one JSON command in,
// one JSON verdict out, the authority's state carried back.
func TestPauseResumeRoundTrip(t *testing.T) {
	paused := false
	path := startCtl(t, func(req ctl.Request) ctl.Response {
		switch req.Cmd {
		case "pause":
			paused = true
			return ctl.Response{
				OK:     true,
				State:  "paused",
				Kind:   "manual",
				Reason: "beadle pause requested",
			}
		case "resume":
			paused = false
			return ctl.Response{OK: true, State: "active"}
		}
		return ctl.Response{OK: false, Error: "unknown command " + req.Cmd}
	})
	resp, err := ctl.Call(path, "pause")
	if err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.State != "paused" || resp.Kind != "manual" {
		t.Fatalf("pause response %+v", resp)
	}
	if !paused {
		t.Fatal("handler not called")
	}
	resp, err = ctl.Call(path, "resume")
	if err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.State != "active" || paused {
		t.Fatalf("resume response %+v paused=%v", resp, paused)
	}
}

// TestUnknownCommand pins the refusal shape: a command the daemon
// does not know answers OK=false with the error, not a dropped
// connection.
func TestUnknownCommand(t *testing.T) {
	path := startCtl(t, func(req ctl.Request) ctl.Response {
		return ctl.Response{OK: false, Error: "unknown command " + req.Cmd}
	})
	resp, err := ctl.Call(path, "self-destruct")
	if err != nil {
		t.Fatal(err)
	}
	if resp.OK || resp.Error == "" {
		t.Fatalf("response %+v", resp)
	}
}

// TestNoDaemon is the acceptance's CLI case: no socket, or nothing
// listening behind it, is ErrNoDaemon — a clear error, not a hang.
func TestNoDaemon(t *testing.T) {
	path := filepath.Join(t.TempDir(), "beadle.sock")
	_, err := ctl.Call(path, "pause")
	if !errors.Is(err, ctl.ErrNoDaemon) {
		t.Fatalf("err %v, want ErrNoDaemon", err)
	}

	// A stale socket file (daemon crashed, nothing accepting) is
	// the same verdict.
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	_, err = ctl.Call(path, "pause")
	if !errors.Is(err, ctl.ErrNoDaemon) {
		t.Fatalf("stale-socket err %v, want ErrNoDaemon", err)
	}
}

// TestStaleSocketRemovedOnListen pins the daemon's side: a
// leftover socket from a crashed daemon (nothing answering behind
// it) is removed so the new one can own the path.
func TestStaleSocketRemovedOnListen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "beadle.sock")
	// A real stale socket: bind, then close without unlinking.
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()

	srv, err := ctl.Listen(
		path,
		slog.New(slog.DiscardHandler),
		func(ctl.Request) ctl.Response {
			return ctl.Response{OK: true, State: "active"}
		},
	)
	if err != nil {
		t.Fatalf("listen over stale socket: %v", err)
	}
	if _, err := ctl.Call(path, "pause"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket still present after Close: %v", err)
	}
}

// TestListenRefusesLiveDaemon pins the singleton rule's local half:
// a socket something answers means a daemon owns it — the second
// one refuses to start, not silently steals the path.
func TestListenRefusesLiveDaemon(t *testing.T) {
	path := startCtl(
		t,
		func(ctl.Request) ctl.Response { return ctl.Response{OK: true} },
	)
	_, err := ctl.Listen(path, slog.New(slog.DiscardHandler),
		func(ctl.Request) ctl.Response { return ctl.Response{OK: true} })
	if err == nil {
		t.Fatal("second Listen over a live daemon's socket succeeded")
	}
	if !strings.Contains(err.Error(), "already listening") {
		t.Fatalf("err %v, want the already-listening refusal", err)
	}
	// The first daemon still owns the path.
	if resp, err := ctl.Call(path, "pause"); err != nil || !resp.OK {
		t.Fatalf("first daemon disturbed: resp %+v err %v", resp, err)
	}
}

// TestListenRefusesNonSocket pins the clobber guard: a regular file
// at the path is refused, not removed — a mistyped -control must not
// delete a member's file.
func TestListenRefusesNonSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "beadle.sock")
	if err := os.WriteFile(path, []byte("member data"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ctl.Listen(path, slog.New(slog.DiscardHandler),
		func(ctl.Request) ctl.Response { return ctl.Response{OK: true} })
	if err == nil {
		t.Fatal("Listen over a regular file succeeded")
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "member data" {
		t.Fatalf("file disturbed: %q err %v", b, err)
	}
}

// TestSlowEffectsStillAnswer pins the deadline split's point: a
// command whose effects run seconds (a pause's bounded drain) still
// answers — the reply's budget is ResponseTimeout, not the request
// side's ExchangeTimeout.
func TestSlowEffectsStillAnswer(t *testing.T) {
	path := startCtl(t, func(ctl.Request) ctl.Response {
		time.Sleep(
			3 * time.Second,
		) // past ExchangeTimeout, under ResponseTimeout
		return ctl.Response{OK: true, State: "paused", Kind: "manual"}
	})
	resp, err := ctl.Call(path, "pause")
	if err != nil {
		t.Fatalf("slow effects lost the answer: %v", err)
	}
	if !resp.OK || resp.State != "paused" {
		t.Fatalf("response %+v", resp)
	}
}

// TestCloseStopsServing pins the shutdown path: after Close, a
// command is a no-daemon error, not a wedged socket.
func TestCloseStopsServing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "beadle.sock")
	srv, err := ctl.Listen(
		path,
		slog.New(slog.DiscardHandler),
		func(ctl.Request) ctl.Response {
			return ctl.Response{OK: true, State: "active"}
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	_, err = ctl.Call(path, "pause")
	if !errors.Is(err, ctl.ErrNoDaemon) {
		t.Fatalf("err %v, want ErrNoDaemon", err)
	}
}
