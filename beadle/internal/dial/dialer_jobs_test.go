package dial_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/beadle/internal/dial"
	"github.com/mcdonc/inferguild/protocol"
)

// framePump is the fake guildhall's read side: one goroutine drains
// the connection into a channel, because coder/websocket closes the
// connection when a Read's context is cancelled — per-read timeouts
// cannot back the scripts, a pump can. Each frame carries its
// envelope, lifted from the raw bytes at decode time (Message is an
// interface; the envelope is on the concrete types).
type framePump struct {
	ch     chan pumpedFrame
	closed chan struct{}
}

// pumpedFrame is one decoded frame plus its envelope.
type pumpedFrame struct {
	msg protocol.Message
	env protocol.Envelope
}

// startPump begins draining conn. Run it after readHello — the hello
// is the script's own first read, everything after belongs to the
// pump.
func startPump(conn *websocket.Conn) *framePump {
	p := &framePump{ch: make(chan pumpedFrame, 64), closed: make(chan struct{})}
	go func() {
		defer close(p.closed)
		for {
			typ, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				return
			}
			msg, err := protocol.Decode(b)
			if err != nil {
				return
			}
			var env protocol.Envelope
			if err := json.Unmarshal(b, &env); err != nil {
				return
			}
			p.ch <- pumpedFrame{msg: msg, env: env}
		}
	}()
	return p
}

// recvType returns the next frame of the wanted type, skipping the
// capacity heartbeat's advertisements — the cadence never stops for
// a script. Fails on timeout, a closed connection, or a different
// non-capacity frame first.
func (p *framePump) recvType(
	t *testing.T,
	want string,
	d time.Duration,
) protocol.Message {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case fr, ok := <-p.ch:
			if !ok {
				t.Fatalf("connection closed while waiting for %s", want)
			}
			if fr.env.Type == want {
				return fr.msg
			}
			if fr.env.Type != protocol.TypeCapacity {
				t.Fatalf("want %s, got %s", want, fr.env.Type)
			}
		case <-deadline:
			t.Fatalf("no %s frame within %v", want, d)
		}
	}
}

// recvNothingJob asserts the silence §5 promises after job.cancel:
// no stream.* frame (capacity's cadence is fine) within d.
func (p *framePump) recvNothingJob(t *testing.T, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case fr, ok := <-p.ch:
			if !ok {
				return
			}
			if fr.env.Type != protocol.TypeCapacity {
				t.Fatalf(
					"frame after cancel: %s — §5 promises silence",
					fr.env.Type,
				)
			}
		case <-deadline:
			return
		}
	}
}

// jobStartFrame is the fake guildhall's §5 dispatch.
func jobStartFrame(jobID string) *protocol.JobStart {
	stream := true
	return &protocol.JobStart{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeJobStart,
			MID: "fake_js", TS: time.Now().UTC(),
		},
		Job:   jobID,
		Model: "mock-1",
		Tier:  "open",
		Request: protocol.ChatRequest{
			Messages: []protocol.ChatMessage{
				{Role: "user", Content: []byte(`"hi"`)},
			},
			Stream: &stream,
		},
	}
}

// jobCancelFrame is §5's "the client went away".
func jobCancelFrame(jobID string) *protocol.JobCancel {
	return &protocol.JobCancel{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeJobCancel,
			MID: "fake_jc", TS: time.Now().UTC(),
		},
		Job: jobID,
	}
}

// dialjobConfig is testConfig with the fake guildhall's URL and
// room for the test's Jobs handler (nil by default — the unwired
// beadle).
func dialjobConfig(url string) dial.Config {
	cfg := testConfig()
	cfg.URL = url
	return cfg
}

// TestJobStartRunsAndEmits pins the happy job path: a job.start runs
// Config.Jobs on its own goroutine, and the emitted events reach the
// guildhall as full frames — envelope stamped by the session (mid,
// ts, v, type), job id carried, exactly one terminal event.
func TestJobStartRunsAndEmits(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_9"))

		delta := pump.recvType(
			t,
			protocol.TypeStreamDelta,
			2*time.Second,
		).(*protocol.StreamDelta)
		if delta.Job != "j_9" || delta.Text != "part one" {
			t.Errorf("delta %+v", delta)
		}
		if delta.MID == "" || delta.TS.IsZero() || delta.V != protocol.Version {
			t.Errorf(
				"delta envelope not stamped by the session: %+v",
				delta.Envelope,
			)
		}

		done := pump.recvType(
			t,
			protocol.TypeStreamDone,
			2*time.Second,
		).(*protocol.StreamDone)
		if done.Job != "j_9" || done.FinishReason != "stop" ||
			done.UsageReport.PromptTokens != 3 {
			t.Errorf("done %+v", done)
		}
	})

	d := dial.New(dialjobConfig(f.url()))
	stop := runDialer(t, d)
	defer stop()
}

// TestJobCancelAbortsJob pins §5's cancel path: job.cancel ends the
// running handler's context — the engine request aborts with it —
// and the session emits nothing further for that job.
func TestJobCancelAbortsJob(t *testing.T) {
	canceled := make(chan struct{}, 1)
	started := make(chan struct{}, 1)
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_1"))
		<-started // the handler is running
		f.send(conn, jobCancelFrame("j_1"))
		pump.recvNothingJob(t, 300*time.Millisecond)
	})

	cfg := dialjobConfig(f.url())
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			canceled <- struct{}{}
		case <-time.After(2 * time.Second):
			t.Errorf("job context not canceled by job.cancel")
		}
		// Nothing further is emitted — §5: a cancelled job needs
		// neither done nor error.
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("handler never observed cancellation")
	}
}

// TestJobStartRejectedWhenUnwired pins the phase-0 honesty: a beadle
// without a Jobs handler declines every job — job-level reject, the
// session stays open.
func TestJobStartRejectedWhenUnwired(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_2"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_2" || rej.Reason != "unwired" {
			t.Errorf("reject %+v", rej)
		}
	})

	d := dial.New(dialjobConfig(f.url())) // no Jobs configured
	stop := runDialer(t, d)
	defer stop()
}

// TestDrainFinishesInFlightAndRejectsNew pins §1.5 end to end on the
// wire: Drain advertises draining immediately (the §1.3 on-change
// half), a job.start that arrives now is rejected, the in-flight job
// finishes cleanly, and Run returns nil instead of redialing.
func TestDrainFinishesInFlightAndRejectsNew(t *testing.T) {
	inFlight := make(chan struct{}, 1)
	release := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_3"))

		delta := pump.recvType(
			t,
			protocol.TypeStreamDelta,
			2*time.Second,
		).(*protocol.StreamDelta)
		if delta.Text != "before drain" {
			t.Errorf("delta text %q", delta.Text)
		}
		inFlight <- struct{}{}

		// Drain happened between the two reads: an advertisement
		// saying draining arrives on change (§1.3) — the immediate
		// one from the drain watcher, or the next cadence tick,
		// which also says draining by then. Ads queued before the
		// drain may still say active, so poll for the flip.
		draining := false
		deadline := time.After(2 * time.Second)
	drainLoop:
		for {
			select {
			case fr, ok := <-pump.ch:
				if !ok {
					t.Fatalf("connection closed before the draining advertisement")
				}
				if fr.env.Type == protocol.TypeCapacity &&
					fr.msg.(*protocol.Capacity).State == protocol.NodeStateDraining {
					draining = true
					break drainLoop
				}
			case <-deadline:
				t.Fatalf("no draining advertisement within 2s")
			}
		}
		if !draining {
			t.Fatalf("unreachable")
		}

		f.send(conn, jobStartFrame("j_4"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_4" || rej.Reason != "draining" {
			t.Errorf("reject %+v", rej)
		}

		close(release) // let the in-flight job finish
		done := pump.recvType(
			t,
			protocol.TypeStreamDone,
			2*time.Second,
		).(*protocol.StreamDone)
		if done.Job != "j_3" || done.FinishReason != "stop" {
			t.Errorf("in-flight done %+v", done)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.DrainWait = 2 * time.Second
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		emit(&protocol.StreamDelta{Job: job.Job, Text: "before drain"})
		<-release
		emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
	}
	d := dial.New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	<-inFlight
	d.Drain()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after Drain: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after drain")
	}
}

// recvCapacity returns the next capacity advertisement, skipping
// other frames.
func (p *framePump) recvCapacity(
	t *testing.T,
	d time.Duration,
) *protocol.Capacity {
	t.Helper()
	m := p.recvType(t, protocol.TypeCapacity, d)
	return m.(*protocol.Capacity)
}

// recvCapacitySkipStreams is recvCapacity tolerating the job's own
// stream frames between advertisements — the crossing pokes land
// while a job's events are still in flight.
func (p *framePump) recvCapacitySkipStreams(
	t *testing.T,
	d time.Duration,
) *protocol.Capacity {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case fr, ok := <-p.ch:
			if !ok {
				t.Fatalf("connection closed while waiting for a capacity frame")
			}
			if c, isC := fr.msg.(*protocol.Capacity); isC {
				return c
			}
		case <-deadline:
			t.Fatalf("no capacity frame within %v", d)
		}
	}
}

// TestJobCrossingPokesAdvertisement pins #21's on-change half for
// the queue: a job crossing the node from idle to busy — and back
// to idle — emits an advertisement within milliseconds, not on the
// heartbeat's schedule (pinned slow here, 10s, so a frame inside
// 500ms can only be the poke), and the poked frames carry the
// crossed depth.
func TestJobCrossingPokesAdvertisement(t *testing.T) {
	release := make(chan struct{})
	sawBusy := make(chan struct{})
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_cross"))

		pump.recvCapacity(t, 2*time.Second) // the post-welcome ad
		// The poked frames carry the crossed depth, not the
		// pre-crossing one: the count is read under the same lock the
		// crossing detection holds — a counter incremented on the
		// job's own goroutine would race the poke (review finding 2).
		busy := pump.recvCapacitySkipStreams(
			t,
			500*time.Millisecond,
		) // idle→busy poke
		if busy.Queue.Depth != 1 {
			t.Fatalf(
				"poked frame's queue depth = %d, want 1 — the crossing it exists to "+
					"deliver",
				busy.Queue.Depth,
			)
		}
		sawBusy <- struct{}{}
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		idle := pump.recvCapacitySkipStreams(
			t,
			500*time.Millisecond,
		) // busy→idle poke
		if idle.Queue.Depth != 0 {
			t.Fatalf(
				"poked frame's queue depth = %d, want 0 after the last job finished",
				idle.Queue.Depth,
			)
		}
	})
	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second // the heartbeat will not fire
	cfg.Jobs = func(
		_ context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		<-release
		emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-sawBusy:
	case <-time.After(2 * time.Second):
		t.Fatal("the idle→busy poke never arrived")
	}
	close(release)
	// The script's last assertion (the busy→idle poke) must land
	// while the session is still alive — a fatal in its goroutine
	// after the test ends is a panic, not a failure report.
	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal(
			"the script never finished — a poke or the done frame is missing",
		)
	}
}
