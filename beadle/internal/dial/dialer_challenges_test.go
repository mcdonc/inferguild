package dial_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/beadle/internal/dial"
	"github.com/mcdonc/inferguild/protocol"
)

// challengeDispatchFrame is the fake guildhall's §9 dispatch: one
// logprob probe, one canary.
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

// resultFor is the runner stand-in's answer: one result frame, one
// entry per probe.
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

// waitDrainingAd reads frames until the advertisement says draining
// — Drain's first effect is that out-of-band frame, and everything
// a drain-skips test does waits for it.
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
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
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
}

// TestChallengeSkippedWhenUnwired pins the pre-challenge beadle's
// shape: dispatches to a dialer with no Challenges handler are
// ignored — silence, and the connection stays up.
func TestChallengeSkippedWhenUnwired(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, challengeDispatchFrame("ch_1"))
		pump.recvNothingJob(t, 300*time.Millisecond)
	})

	d := dial.New(dialjobConfig(f.url())) // no Challenges configured
	stop := runDialer(t, d)
	defer stop()
}

// TestChallengeSkippedWhenPaused pins local-first over challenge
// traffic (#22, #91): a paused beadle answers no set — nothing is
// emitted, so the guildhall's scheduler re-dispatches later.
func TestChallengeSkippedWhenPaused(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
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
		t.Error("a paused beadle ran a challenge set")
	}
	cfg.Paused = func() bool { return true }
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()
}

// TestChallengeSkippedWhenDraining pins §1.5 over challenge
// traffic: a draining beadle answers no set.
func TestChallengeSkippedWhenDraining(t *testing.T) {
	var dd *dial.Dialer
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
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
		t.Error("a draining beadle ran a challenge set")
	}
	dd = dial.New(cfg)
	stop := runDialer(t, dd)
	defer stop()
	dd.Drain()
}

// TestChallengeDispatchOverDefaultReadLimit pins the read budget:
// coder/websocket reads at 32 KiB unless told otherwise, and §9's
// caps bound probe count and tokens, never prompt size — a legal
// dispatch rides a bigger frame than the default. The session sets
// the guild's limit, so a frame-sized set is answered, not a
// message-too-big close.
func TestChallengeDispatchOverDefaultReadLimit(t *testing.T) {
	big := challengeDispatchFrame("ch_big")
	prompt := strings.Repeat(
		"challenge prompt filler — ",
		1600,
	) // ~42 KB of content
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

	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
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
}

// mustJSON encodes s as a JSON string value for a ChatMessage's
// raw content field.
func mustJSON(t *testing.T, s string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return b
}
