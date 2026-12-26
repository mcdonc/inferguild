package dial_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/protocol"
)

func challengeDispatchFrame(challengeID string) *protocol.ChallengeDispatch {
	zero := 0.0
	return &protocol.ChallengeDispatch{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeChallengeDispatch,
			MID: "fake_cd", TS: time.Now().UTC(),
		},
		Challenge: challengeID,
		Model:     "mock-1",
		Signature: "ed25519:stub",
		Probes: []protocol.ChallengeProbe{
			{
				ID: "p1", Kind: protocol.ChallengeLogprob,
				Messages: []protocol.ChatMessage{
					{Role: "user", Content: json.RawMessage(`"profile"`)},
				},
				MaxTokens: 8, Temperature: &zero, TopLogprobs: 2,
			},
			{
				ID: "p2", Kind: protocol.ChallengeCanary,
				Messages: []protocol.ChatMessage{
					{Role: "user", Content: json.RawMessage(`"canary"`)},
				},
				MaxTokens: 4,
			},
		},
	}
}

func resultFor(d *protocol.ChallengeDispatch) *protocol.ChallengeResult {
	res := &protocol.ChallengeResult{Challenge: d.Challenge, Model: d.Model}
	for _, p := range d.Probes {
		res.Probes = append(
			res.Probes,
			protocol.ProbeResult{Probe: p.ID, FinishReason: "stop"},
		)
	}
	return res
}

// startScriptedFake runs one script per connection and returns the
// fake plus a wait the test body MUST call before returning: the
// script's assertions run on the server's goroutine, and a body
// that returns without waiting lets t.Cleanup cancel the dialer's
// handshake mid-flight — the script never runs, no assertion ever
// executes, and the test passes having connected to nothing. Every
// script-driven test in this suite goes through here so the trap
// cannot come back (the challenge and pause tests sat in it: their
// coverage was zero while their results were green).
//
// wait() returns when the FIRST script invocation completes. The
// close goes through a sync.Once because the wrapper runs once per
// accepted connection and the dialer redials on a 5ms floor after
// the script ends: a second connection would close the channel
// again, and the recovered panic would kill that script — and its
// assertions — silently, the exact vacuity shape this helper
// exists to remove. Later invocations still run the script in
// full; only the signal is once.
func startScriptedFake(
	t *testing.T,
	script func(*fakeGuildhall, *websocket.Conn),
) (*fakeGuildhall, func()) {
	t.Helper()
	done := make(chan struct{})
	var once sync.Once
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer once.Do(func() { close(done) })
		script(f, conn)
	})
	return f, func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal(
				"the script never finished — the dialer never connected",
			)
		}
	}
}

func waitDrainingAd(
	t *testing.T,
	p *framePump,
	f *fakeGuildhall,
	conn *websocket.Conn,
	next func(),
) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case fr, ok := <-p.ch:
			if !ok {
				t.Fatal("connection closed while waiting for the draining ad")
			}
			if c, isC := fr.msg.(*protocol.Capacity); isC &&
				c.State == protocol.NodeStateDraining {
				next()
				return
			}
		case <-deadline:
			t.Fatal("no draining advertisement within 2s")
		}
	}
}

// TestChallengeDispatchRunsAndEmits pins the §9 happy path: a
// challenge.dispatch reaches the wired runner on its own goroutine,
// and the emitted challenge.result goes out as a full frame —
// envelope stamped by the session, set and probe ids carried.
func TestChallengeDispatchRunsAndEmits(t *testing.T) {
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, challengeDispatchFrame("ch_9"))

		res := pump.recvType(
			t,
			protocol.TypeChallengeResult,
			2*time.Second,
		).(*protocol.ChallengeResult)
		if res.Challenge != "ch_9" || res.Model != "mock-1" {
			t.Errorf("result identity: %+v", res)
		}
		if len(res.Probes) != 2 || res.Probes[0].Probe != "p1" ||
			res.Probes[1].Probe != "p2" {
			t.Errorf("probe results: %+v", res.Probes)
		}
		if res.MID == "" || res.TS.IsZero() || res.V != protocol.Version {
			t.Errorf(
				"result envelope not stamped by the session: %+v",
				res.Envelope,
			)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Challenges = func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		emit(resultFor(d))
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()
	wait()
}

func TestChallengeSkippedWhenUnwired(t *testing.T) {
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, challengeDispatchFrame("ch_1"))
		pump.recvNothingJob(t, 300*time.Millisecond)
	})

	d := dial.New(dialjobConfig(f.url()))
	stop := runDialer(t, d)
	defer stop()
	wait()
}

func TestChallengeSkippedWhenPaused(t *testing.T) {
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, challengeDispatchFrame("ch_2"))
		pump.recvNothingJob(t, 300*time.Millisecond)
	})

	cfg := dialjobConfig(f.url())
	cfg.Challenges = func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		t.Error("a paused daemon ran a challenge set")
	}
	cfg.Paused = func() bool { return true }
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()
	wait()
}

func TestChallengeSkippedWhenDraining(t *testing.T) {
	connected := make(chan struct{})
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		close(connected)
		waitDrainingAd(t, pump, f, conn, func() {
			f.send(conn, challengeDispatchFrame("ch_3"))
			pump.recvNothingJob(t, 400*time.Millisecond)
		})
	})

	cfg := dialjobConfig(f.url())
	cfg.Challenges = func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		t.Error("a draining daemon ran a challenge set")
	}
	dd := dial.New(cfg)
	stop := runDialer(t, dd)
	defer stop()
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("the session never came up before Drain")
	}
	dd.Drain()
	wait()
}

func TestChallengeDispatchOverDefaultReadLimit(t *testing.T) {
	big := challengeDispatchFrame("ch_big")
	prompt := strings.Repeat(
		"challenge prompt filler — ",
		1600,
	)
	big.Probes[0].Messages = []protocol.ChatMessage{
		{Role: "user", Content: mustJSON(t, prompt)},
	}
	frame, err := json.Marshal(big)
	if err != nil {
		t.Fatalf("marshal dispatch: %v", err)
	}
	if len(frame) <= 32*1024 {
		t.Fatalf(
			"fixture is only %d bytes; it must exceed the 32 KiB default it guards "+
				"against",
			len(frame),
		)
	}

	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, big)

		res := pump.recvType(
			t,
			protocol.TypeChallengeResult,
			2*time.Second,
		).(*protocol.ChallengeResult)
		if res.Challenge != "ch_big" {
			t.Errorf("result identity: %+v", res)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Challenges = func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		emit(resultFor(d))
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()
	wait()
}

func mustJSON(t *testing.T, s string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return b
}
