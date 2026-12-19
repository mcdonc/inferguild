package dial_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/beadle/internal/dial"
	"github.com/mcdonc/inferguild/protocol"
)

// TestPauseAdvertisesAndRejects is the wire-level acceptance: while
// the authority holds the pause, every advertisement says paused —
// out-of-band, through the on-change poke, not at the next
// heartbeat — and a job.start that arrives anyway is rejected with
// reason "paused". The connection stays up (§3: paused is an
// advertisement, not a disconnect), and resume reopens serving.
func TestPauseAdvertisesAndRejects(t *testing.T) {
	var paused atomic.Bool
	var d *dial.Dialer
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)

		c := pump.recvCapacity(t, 2*time.Second)
		if c.State != protocol.NodeStateActive {
			t.Fatalf("first advertisement says %s, want active", c.State)
		}

		paused.Store(true)
		d.Notify() // the authority's change poke, as main forwards it
		// The paused advertisement is poked out-of-band: the
		// heartbeat here is a full second, so only the on-change
		// path can deliver inside this 200ms bound.
		c = pump.recvCapacity(t, 200*time.Millisecond)
		if c.State != protocol.NodeStatePaused {
			t.Fatalf("advertisement after pause says %s, want paused", c.State)
		}

		f.send(conn, jobStartFrame("j_p1"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_p1" || rej.Reason != "paused" {
			t.Fatalf("reject %+v, want reason paused", rej)
		}

		paused.Store(false)
		d.Notify()
		c = pump.recvCapacity(t, 200*time.Millisecond)
		if c.State != protocol.NodeStateActive {
			t.Fatalf("advertisement after resume says %s, want active", c.State)
		}

		f.send(conn, jobStartFrame("j_p2"))
		done := pump.recvType(
			t,
			protocol.TypeStreamDone,
			2*time.Second,
		).(*protocol.StreamDone)
		if done.Job != "j_p2" {
			t.Fatalf("done %+v", done)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = time.Second // the cadence must not be what carries the flip
	cfg.Jobs = func(
		_ context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
	}
	cfg.Paused = paused.Load
	d = dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()
}

// TestPauseJobsDrainsInflight pins the effects' order: the gate
// holds (a job.start that raced the flip is rejected), the
// in-flight job finishes, and the drain reports clean.
func TestPauseJobsDrainsInflight(t *testing.T) {
	started := make(chan struct{}, 1)
	held := make(chan struct{})
	released := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_d1"))
		<-held // the gate is up — main saw the handler start and held it
		f.send(conn, jobStartFrame("j_d2"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_d2" || rej.Reason != "paused" {
			t.Fatalf("reject %+v, want reason paused", rej)
		}
		// The in-flight job finishes — the bounded drain is a wait,
		// not a kill.
		close(released)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
	})
	cfg := dialjobConfig(f.url())
	cfg.Jobs = func(
		_ context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		started <- struct{}{}
		<-released
		emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	<-started
	// The first call both holds the gate and takes the bound: the
	// job is blocked, so it times out unclean — the effects continue
	// either way (the bound exists so a wedged job cannot hold VRAM
	// hostage).
	if d.PauseJobs(20 * time.Millisecond) {
		t.Fatal("drain reported clean with the job still running")
	}
	close(held)

	// The job finishes; the drain completes clean.
	drainDone := make(chan bool, 1)
	go func() { drainDone <- d.PauseJobs(2 * time.Second) }()
	select {
	case ok := <-drainDone:
		if !ok {
			t.Fatal("drain reported unclean with the job finished")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PauseJobs never returned after the job finished")
	}
	d.ResumeJobs()
}

// TestPauseJobsTimesOut pins the bound's other edge: a job that
// cannot finish does not hang the drain — unclean, immediately —
// and the job keeps running (the session's own teardown ends it).
func TestPauseJobsTimesOut(t *testing.T) {
	started := make(chan struct{}, 1)
	gate := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		startPump(conn)
		f.send(conn, jobStartFrame("j_t1"))
		<-started
		<-gate // held for the whole test; session teardown cancels it
	})

	cfg := dialjobConfig(f.url())
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		_ func(protocol.Message),
	) {
		started <- struct{}{}
		select {
		case <-gate:
		case <-ctx.Done(): // session teardown
		}
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	<-started
	if d.PauseJobs(50 * time.Millisecond) {
		t.Fatal("drain reported clean with the job still running")
	}
	close(gate)
}
