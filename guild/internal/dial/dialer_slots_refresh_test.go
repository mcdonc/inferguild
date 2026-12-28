package dial_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/protocol"
)

// TestOverloadedGateResizesOnAdvertisement pins the refresh: the
// semaphore is sized at every advertisement, so a source whose
// answer moved (the supervisor's probe saw an engine restarted
// with another slot count) re-opens the gate within a poke. The
// proof is the poke, not a frame count: with the heartbeat parked
// and the queue drained, the one frame Notify produces was
// preceded — same loop iteration, program order — by the refresh
// that read the new value. (Counting received frames cannot prove
// this: an ad produced before the store can sit queued behind it,
// and CI's two-core runner showed exactly that masquerade.)
func TestOverloadedGateResizesOnAdvertisement(t *testing.T) {
	blocked := newBlockingJobs()
	var slots atomic.Int64
	slots.Store(1)
	var d *dial.Dialer
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)

		f.send(conn, jobStartFrame("j_r1"))
		f.send(conn, jobStartFrame("j_r2"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_r2" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_r2 overloaded", rej)
		}

		slots.Store(2)
		drainAds(t, pump)
		d.Notify()
		pump.recvCapacity(t, 2*time.Second)
		f.send(conn, jobStartFrame("j_r3"))
		close(blocked.release)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second
	cfg.Jobs = blocked.Run
	cfg.Slots = func() (map[string]int, map[string]string) {
		return slotsReport(int(slots.Load()))
	}
	d = dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()

	blocked.waitStarted(t, 2)
	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a done frame is missing")
	}
}

// TestOverloadGateShrinkRefusesUntilReturn pins the shrink half of
// the refresh (#381's own rule, per pool now): a count that drops
// below the permits held refuses new jobs — nothing is cancelled —
// and the refusal lifts only when the running jobs hand their
// permits back. j_h3 meets the shrunken gate; j_h4 runs after both
// permits are home and parks on the one it takes; j_h5's refusal
// proves the count truly became 1 and not a clamp up to the permits
// held.
func TestOverloadGateShrinkRefusesUntilReturn(t *testing.T) {
	release12 := make(chan struct{})
	release4 := make(chan struct{})
	started := make(chan string, 4)
	var slots atomic.Int64
	slots.Store(2)
	var d *dial.Dialer
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		pump.recvCapacity(t, 2*time.Second) // the session-start ad (depth 0)

		f.send(conn, jobStartFrame("j_h1"))
		f.send(conn, jobStartFrame("j_h2"))
		// Both claims are in before the shrink lands: the started
		// signals prove both handlers registered, so both permits are
		// held — the busy-crossing poke's refresh cannot read the
		// shrunken value before the second claim.
		<-started
		<-started
		slots.Store(1)
		drainAds(t, pump)
		d.Notify()
		pump.recvCapacity(t, 2*time.Second)

		f.send(conn, jobStartFrame("j_h3"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_h3" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_h3 overloaded against the shrunken pool", rej)
		}

		close(release12)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		waitIdleAd(t, pump)
		f.send(conn, jobStartFrame("j_h4"))
		<-started // j_h4 holds the one permit the shrink left
		f.send(conn, jobStartFrame("j_h5"))
		rejH5 := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rejH5.Job != "j_h5" || rejH5.Reason != protocol.CodeOverloaded {
			t.Fatalf(
				"reject %+v, want j_h5 overloaded — the count is 1, not 2",
				rejH5,
			)
		}
		close(release4)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second
	cfg.Jobs = func(
		_ context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		started <- job.Job
		if job.Job == "j_h4" {
			<-release4
		} else {
			<-release12
		}
		emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
	}
	cfg.Slots = func() (map[string]int, map[string]string) {
		return slotsReport(int(slots.Load()))
	}
	d = dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a done frame is missing")
	}
}
