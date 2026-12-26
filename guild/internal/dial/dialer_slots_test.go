package dial_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/protocol"
)

// blockingJobs is the Jobs callback of the overload suite: every
// job parks on the release gate and then answers one done. The
// park holds the capacity permit, which is the thing under test —
// a handler that returned at once would hand the permit back
// before the next job.start could meet a spent gate.
type blockingJobs struct {
	started chan string
	release chan struct{}
}

func newBlockingJobs() *blockingJobs {
	return &blockingJobs{
		started: make(chan string, 16),
		release: make(chan struct{}),
	}
}

func (b *blockingJobs) Run(
	_ context.Context,
	job *protocol.JobStart,
	emit func(protocol.Message),
) {
	b.started <- job.Job
	<-b.release
	emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
}

// waitStarted collects n handler starts, proving n job.starts were
// admitted (not silently rejected).
func (b *blockingJobs) waitStarted(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-b.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of %d jobs started", i, n)
		}
	}
}

// TestJobStartRejectedWhenOverloaded pins §7's daemon half (#381):
// the third job.start against a two-slot gate is refused with
// reason "overloaded" — the gateway's reroute signal — while the
// two admitted jobs keep their handlers running. The permit is the
// admission: the reject arrives while the node still holds both
// jobs, which is exactly the burst the engine's 429 used to answer
// (#379). A permit released is a permit claimable: once the parked
// jobs finish, the next job.start runs instead of being refused.
func TestJobStartRejectedWhenOverloaded(t *testing.T) {
	blocked := newBlockingJobs()
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)

		f.send(conn, jobStartFrame("j_o1"))
		f.send(conn, jobStartFrame("j_o2"))
		f.send(conn, jobStartFrame("j_o3"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_o3" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_o3 overloaded", rej)
		}

		close(blocked.release)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		f.send(conn, jobStartFrame("j_o4"))
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Jobs = blocked.Run
	cfg.Slots = func() int { return 2 }
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	blocked.waitStarted(t, 2)
	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a done frame is missing")
	}
}

// TestOverloadedGateResizesOnAdvertisement pins the refresh: the
// semaphore is sized at every advertisement, so a source whose
// answer moved (the supervisor's probe saw an engine restarted
// with another slot count) re-opens the gate within a heartbeat.
// Two capacity frames after the move guarantee the refresh that
// preceded the second one read the new value.
func TestOverloadedGateResizesOnAdvertisement(t *testing.T) {
	blocked := newBlockingJobs()
	var slots atomic.Int64
	slots.Store(1)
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
		pump.recvCapacity(t, 2*time.Second)
		pump.recvCapacity(t, 2*time.Second)
		f.send(conn, jobStartFrame("j_r3"))
		close(blocked.release)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Jobs = blocked.Run
	cfg.Slots = func() int { return int(slots.Load()) }
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	blocked.waitStarted(t, 2)
	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a done frame is missing")
	}
}

// TestCancelledJobFreesPermit pins the release path a cancellation
// rides: job.cancel ends the handler, and the deferred cleanup
// hands the permit back with the map entry — an aborted job cannot
// strand its slot and leave the node confessing an overload it no
// longer has.
func TestCancelledJobFreesPermit(t *testing.T) {
	canceled := make(chan struct{}, 1)
	started := make(chan struct{}, 1)
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)

		f.send(conn, jobStartFrame("j_c1"))
		<-started
		f.send(conn, jobCancelFrame("j_c1"))
		<-canceled

		f.send(conn, jobStartFrame("j_c2"))
		done := pump.recvType(
			t,
			protocol.TypeStreamDone,
			2*time.Second,
		).(*protocol.StreamDone)
		if done.Job != "j_c2" {
			t.Fatalf("done %+v, want j_c2 admitted after the cancel", done)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		if job.Job == "j_c1" {
			started <- struct{}{}
			<-ctx.Done()
			canceled <- struct{}{}
			return
		}
		emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
	}
	cfg.Slots = func() int { return 1 }
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — j_c2's done is missing")
	}
}

// TestOverloadGateUnwired pins the nil-Slots shape: no admission
// source, no gate — every job.start runs, the pre-#381 behavior a
// config without Slots keeps (the rest of the suite leans on it
// too; this one states it).
func TestOverloadGateUnwired(t *testing.T) {
	blocked := newBlockingJobs()
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		for i := 1; i <= 4; i++ {
			f.send(conn, jobStartFrame(fmt.Sprintf("j_u%d", i)))
		}
		// All four handlers park until the body releases them, so
		// the script stays alive for its dones — an early return
		// would close the connection and the dialer would re-run
		// the script on the reconnect.
		for i := 1; i <= 4; i++ {
			pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Jobs = blocked.Run // Slots stays nil
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	blocked.waitStarted(t, 4)
	close(blocked.release)
	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a done frame is missing")
	}
}

// TestOverloadGateClampsNegativeSource pins the fail-closed clamp:
// a Slots source answering garbage below zero closes the gate
// rather than opening it — the same honesty the advertisement
// validator applies to a broken Capacity source.
func TestOverloadGateClampsNegativeSource(t *testing.T) {
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_n1"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_n1" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_n1 overloaded", rej)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Jobs = func(
		_ context.Context,
		_ *protocol.JobStart,
		_ func(protocol.Message),
	) {
		t.Errorf("the handler ran past a closed gate")
	}
	cfg.Slots = func() int { return -3 }
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — the reject is missing")
	}
}
