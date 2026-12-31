package dial_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// failCreds is a stored identity whose discard fails.
type failCreds struct{ stubCreds }

func (failCreds) Clear() error { return errors.New("disk read-only") }

// A stored token the guildhall rejects, and the discard of that
// token fails too: the failure is logged, the daemon survives.
func TestAuthFailDiscardTokenClearFails(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, errorFrame(protocol.CodeAuthFailed))
	})
	logBuf := &syncBuffer{}
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Credentials = failCreds{stubCreds{id: testNodeID, tok: testToken}}
	cfg.Log = newLogger(logBuf)
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	testutil.Poll(t, "discard-failure log", 2*time.Second, func() bool {
		return strings.Contains(
			logBuf.String(), "discarding rejected node token failed")
	})
}

// The handshake's reply faults: no answer, a binary frame, and
// garbage text. Each ends in a redial, never a crash.
func TestWelcomeFaults(t *testing.T) {
	for name, script := range map[string]func(
		*fakeGuildhall, *websocket.Conn,
	){
		"hall closes without answering": func(
			f *fakeGuildhall, conn *websocket.Conn,
		) {
			f.readHello(conn)
		},
		"binary reply": func(f *fakeGuildhall, conn *websocket.Conn) {
			f.readHello(conn)
			ctx, cancel := context.WithTimeout(
				context.Background(), 2*time.Second)
			defer cancel()
			_ = conn.Write(ctx, websocket.MessageBinary, []byte("x"))
		},
		"garbage text reply": func(
			f *fakeGuildhall, conn *websocket.Conn,
		) {
			f.readHello(conn)
			f.sendRaw(conn, []byte("garbage"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := startFake(t, script)
			cfg := testConfig()
			cfg.URL = f.url()
			d := dial.New(cfg)
			stop, _ := runDialer(t, d)
			defer stop()
			testutil.Poll(t, "redial after handshake fault", 2*time.Second, func() bool {
				return f.conns.Load() >= 2
			})
		})
	}
}

// An error frame after the welcome is logged, not fatal: the hub
// keeps its side alive, and so does this one.
func TestErrorFrameAfterWelcomeLogged(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		f.send(conn, errorFrame("internal"))
		<-f.hold
	})
	logBuf := &syncBuffer{}
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Log = newLogger(logBuf)
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	testutil.Poll(t, "error-frame log", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "guildhall error")
	})
}

// Pings the guildhall answers reset the miss count: the connection
// stays up past many intervals.
func TestPingSuccessKeepsConnection(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		rctx, rcancel := context.WithCancel(context.Background())
		defer rcancel()
		go func() { <-f.hold; rcancel() }()
		for {
			if _, _, err := conn.Read(rctx); err != nil {
				return
			}
		}
	})
	logBuf := &syncBuffer{}
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Log = newLogger(logBuf)
	cfg.PingInterval = 10 * time.Millisecond
	cfg.PingTimeout = 50 * time.Millisecond
	cfg.MaxMisses = 3
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	// The window: with a 10ms ping interval and MaxMisses=3, three
	// unanswered pings would have reconnected inside 150ms.
	// Answered pings leave no counter of their own.
	time.Sleep(150 * time.Millisecond)
	if n := f.conns.Load(); n != 1 {
		t.Errorf("connections = %d, want 1 — pings are answered", n)
	}
	if strings.Contains(logBuf.String(), "missed pings") {
		t.Error("answered pings logged a miss")
	}
}

// A challenge result the wire cannot carry (a NaN logprob fails the
// marshal): the send failure is logged at debug, the session lives.
func TestChallengeResultSendFails(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		f.send(conn, challengeDispatchFrame("ch_nan"))
		<-f.hold
	})
	logBuf := &syncBuffer{}
	cfg := dialjobConfig(f.url())
	cfg.Log = newLogger(logBuf)
	nan := math.NaN()
	cfg.Challenges = func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		emit(&protocol.ChallengeResult{
			Challenge: d.Challenge,
			Model:     d.Model,
			Probes: []protocol.ProbeResult{{
				Probe:    "p1",
				Logprobs: []protocol.TokenLogprob{{Token: "x", Logprob: nan}},
			}},
		})
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	testutil.Poll(t, "challenge send-failure log", 2*time.Second, func() bool {
		return strings.Contains(
			logBuf.String(), "challenge result send failed")
	})
}

// A job event the session cannot stamp (a type outside the stream
// family): the send failure is logged, the job keeps running.
func TestJobEventBadTypeSendFails(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		f.send(conn, jobStartFrame("j_bad"))
		<-f.hold
	})
	logBuf := &syncBuffer{}
	cfg := dialjobConfig(f.url())
	cfg.Log = newLogger(logBuf)
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		emit(&protocol.Error{
			Envelope: protocol.Envelope{
				V: protocol.Version, Type: protocol.TypeError,
				MID: "bad", TS: time.Now().UTC(),
			},
			Code:    "internal",
			Message: "not a stream frame",
		})
		<-ctx.Done()
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	testutil.Poll(t, "job send-failure log", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "job event send failed")
	})
}

// A stream.error the job emits reaches the hall with the session's
// envelope stamped on it.
func TestJobStreamErrorStamped(t *testing.T) {
	f, wait := startScriptedFake(t, func(
		f *fakeGuildhall, conn *websocket.Conn,
	) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_se"))
		fr := pump.recvType(
			t, protocol.TypeStreamError, 2*time.Second,
		).(*protocol.StreamError)
		if fr.Job != "j_se" || fr.Message != "engine died" {
			t.Errorf("stream error: %+v", fr)
		}
	})
	cfg := dialjobConfig(f.url())
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		emit(&protocol.StreamError{
			Job:     job.Job,
			Code:    "engine_error",
			Message: "engine died",
		})
		<-ctx.Done()
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()
}

// Propose with no live session drops the draft; with one, the frame
// goes out stamped.
func TestProposeGoneAndLive(t *testing.T) {
	d := dial.New(testConfig())
	err := d.Propose(&protocol.ModelPropose{Model: "m"})
	if err == nil ||
		!strings.Contains(err.Error(), "no live guildhall session") {
		t.Fatalf("propose on a dead dialer: %v", err)
	}

	f, wait := startScriptedFake(t, func(
		f *fakeGuildhall, conn *websocket.Conn,
	) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		fr := pump.recvType(
			t, protocol.TypeModelPropose, 2*time.Second,
		).(*protocol.ModelPropose)
		if fr.Model != "m_live" {
			t.Errorf("propose model: %+v", fr)
		}
	})
	d2 := dial.New(dialjobConfig(f.url()))
	stop, _ := runDialer(t, d2)
	defer stop()
	testutil.Poll(t, "connected", 2*time.Second, func() bool {
		return d2.Serving().Connected
	})
	if err := d2.Propose(&protocol.ModelPropose{
		Model: "m_live", Quant: "q4_0", Context: 8192, Engine: "llama.cpp",
	}); err != nil {
		t.Errorf("propose: %v", err)
	}
	wait()
}

// A drain with a job wedged in flight: the bounded wait times out,
// the timeout is logged, and the session closes anyway.
func TestDrainTimeoutWithJobInFlight(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		f.send(conn, jobStartFrame("j_wedge"))
		<-f.hold
	})
	logBuf := &syncBuffer{}
	started := make(chan struct{})
	var once sync.Once
	cfg := dialjobConfig(f.url())
	cfg.Log = newLogger(logBuf)
	cfg.DrainWait = 20 * time.Millisecond
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		once.Do(func() { close(started) })
		<-ctx.Done()
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the job never started")
	}
	d.Drain()
	testutil.Poll(t, "drain-timeout log", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "drain timed out")
	})
}

// Serving reads the capacity source and the pause authority even
// before Run: a wired-but-not-run dialer answers `guild status`.
func TestServingStates(t *testing.T) {
	cfg := testConfig()
	cfg.Capacity = func() *protocol.Capacity {
		c := testCapacity()
		c.Models = []protocol.ModelSlot{{ID: "m1"}}
		return c
	}
	cfg.Paused = func() bool { return true }
	d := dial.New(cfg)
	sv := d.Serving()
	if sv.State != protocol.NodeStatePaused {
		t.Errorf("state = %q, want paused", sv.State)
	}
	if len(sv.Models) != 1 || sv.Models[0] != "m1" {
		t.Errorf("models = %v, want [m1]", sv.Models)
	}
	if sv.Connected {
		t.Error("connected = true before Run")
	}
}

// A draining session reports the draining state and its job depth
// to Serving. The drain is held open by a wedged job: the session
// stays live for the whole bounded wait, so the states are
// observable, not a microsecond window.
func TestServingDrainingAndDepth(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		f.send(conn, jobStartFrame("j_wedge2"))
		<-f.hold
	})
	started := make(chan struct{})
	var once sync.Once
	cfg := dialjobConfig(f.url())
	cfg.DrainWait = 2 * time.Second
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		once.Do(func() { close(started) })
		<-ctx.Done()
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	testutil.Poll(t, "connected", 2*time.Second, func() bool {
		return d.Serving().Connected
	})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the job never started")
	}
	d.Drain()
	testutil.Poll(t, "draining state", 2*time.Second, func() bool {
		return d.Serving().State == protocol.NodeStateDraining
	})
	if depth := d.Serving().Depth; depth != 1 {
		t.Errorf("depth = %d, want 1 with the wedged job", depth)
	}
}

// Drain while disconnected: Run exits clean, whether the drain
// lands before the first dial or during a backoff wait.
func TestDrainWhileDisconnected(t *testing.T) {
	deadURL := func() dial.Config {
		cfg := testConfig()
		cfg.URL = "http://127.0.0.1:1"
		cfg.MinBackoff = 50 * time.Millisecond
		cfg.MaxBackoff = 50 * time.Millisecond
		return cfg
	}

	t.Run("drain before run", func(t *testing.T) {
		d := dial.New(deadURL())
		d.Drain()
		done := make(chan error, 1)
		go func() { done <- d.Run(context.Background()) }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not exit after a pre-Run drain")
		}
	})

	t.Run("drain during backoff", func(t *testing.T) {
		d := dial.New(deadURL())
		done := make(chan error, 1)
		go func() { done <- d.Run(context.Background()) }()
		// Let the first dial fail and the backoff start before the
		// drain lands.
		time.Sleep(5 * time.Millisecond)
		d.Drain()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not exit after a mid-backoff drain")
		}
	})
}

// The pause flip landing between the Paused() check and the gate's
// claim: the challenge is rejected as paused, and the runner never
// sees it.
func TestGateFlipRaceRejectsChallenge(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		f.send(conn, challengeDispatchFrame("ch_flip"))
		<-f.hold
	})
	logBuf := &syncBuffer{}
	cfg := dialjobConfig(f.url())
	cfg.Log = newLogger(logBuf)
	var d *dial.Dialer
	cfg.Paused = func() bool {
		// The flip lands between the Paused() check and the gate's
		// claim: the gate is held by the time claim runs.
		d.PauseJobs(time.Second)
		return false
	}
	cfg.Challenges = func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		t.Error("a challenge ran through a held gate")
	}
	d = dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	testutil.Poll(t, "challenge-skipped log", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "challenge skipped")
	})
}

// A challenge that arrives while the session is draining: the set
// is skipped with the draining reason, and the runner never sees
// it. The wedged job holds the drain open so the window is wide.
func TestChallengeSkippedWhileDraining(t *testing.T) {
	goSend := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		f.send(conn, jobStartFrame("j_wedge3"))
		<-goSend
		f.send(conn, challengeDispatchFrame("ch_drain"))
		<-f.hold
	})
	logBuf := &syncBuffer{}
	started := make(chan struct{})
	var once sync.Once
	cfg := dialjobConfig(f.url())
	cfg.Log = newLogger(logBuf)
	cfg.DrainWait = 2 * time.Second
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		once.Do(func() { close(started) })
		<-ctx.Done()
	}
	cfg.Challenges = func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		t.Error("a challenge ran through a draining session")
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the job never started")
	}
	d.Drain()
	testutil.Poll(t, "draining state", 2*time.Second, func() bool {
		return d.Serving().State == protocol.NodeStateDraining
	})
	close(goSend)
	testutil.Poll(t, "challenge-skipped log", 2*time.Second, func() bool {
		return strings.Contains(
			logBuf.String(), "challenge skipped") &&
			strings.Contains(logBuf.String(), "reason=draining")
	})
}
