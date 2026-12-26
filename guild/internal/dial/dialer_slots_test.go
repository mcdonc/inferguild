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

// waitIdleAd waits for the busy→idle poke's advertisement — a
// depth-0 capacity frame — and is the release proof for the job
// path: the idle crossing fires from the deferred cleanup, in the
// same jobsMu critical section that returns the job's permit.
// What it proves is queue.depth == 0, not slotUsed == 0 — a
// challenge holding a permit pokes nothing — so it is a barrier
// only where no challenge can hold one, which is every call site
// here. Sound only with the heartbeat parked long: the depth-0
// frames are the session-start ad (consumed first, or eaten by a
// recvType's capacity-skip before the dones are read) and this
// poke.
func waitIdleAd(t *testing.T, p *framePump, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case fr, ok := <-p.ch:
			if !ok {
				t.Fatal("connection closed while waiting for the idle ad")
			}
			if c, isC := fr.msg.(*protocol.Capacity); isC &&
				c.Queue.Depth == 0 {
				return
			}
		case <-deadline:
			t.Fatal("no depth-0 advertisement — the permit release never landed")
		}
	}
}

// drainAds consumes every advertisement already in flight, then
// waits out a quiet window — the resize proof's first half: the
// queue must hold nothing the poke's answer could be confused
// with. With the heartbeat parked long, nothing new arrives
// unprompted, and the quiet window outlasts any loop iteration
// caught mid-send.
func drainAds(t *testing.T, p *framePump, quiet time.Duration) {
	t.Helper()
	for {
		deadline := time.After(quiet)
		select {
		case fr, ok := <-p.ch:
			if !ok {
				return
			}
			if _, isC := fr.msg.(*protocol.Capacity); !isC {
				t.Fatalf("frame while draining: %s", fr.env.Type)
			}
		case <-deadline:
			return
		}
	}
}

// slotsReport is the overload suite's admission source answer:
// one pool keyed "e1" sized n, with the suite's model (mock-1)
// resolved to it. The endpoint keys are opaque to the session —
// any stable string groups a pool — so the tests name theirs
// plainly.
func slotsReport(n int) (map[string]int, map[string]string) {
	return map[string]int{"e1": n},
		map[string]string{"mock-1": "e1"}
}

// jobStartModelFrame is jobStartFrame with the model named — the
// per-endpoint suite dispatches two models.
func jobStartModelFrame(jobID, model string) *protocol.JobStart {
	j := jobStartFrame(jobID)
	j.Model = model
	return j
}

// TestJobStartRejectedWhenOverloaded pins §7's daemon half (#381):
// the third job.start against a two-slot gate is refused with
// reason "overloaded" — the gateway's reroute signal — while the
// two admitted jobs keep their handlers running. The permit is the
// admission: the reject arrives while the node still holds both
// jobs, which is exactly the burst the engine's 429 used to answer
// (#379). A permit released is a permit claimable: once the parked
// jobs retire, the next job.start runs instead of being refused.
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

		// The idle ad is the release proof (see waitIdleAd): both
		// permits are back before j_o4 is sent.
		close(blocked.release)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		waitIdleAd(t, pump, 2*time.Second)
		f.send(conn, jobStartFrame("j_o4"))
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second
	cfg.Jobs = blocked.Run
	cfg.Slots = func() (map[string]int, map[string]string) {
		return slotsReport(2)
	}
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

// TestOverloadGatePoolsPerEndpoint pins #403's daemon half: the
// admission pools are keyed per endpoint, so a burst that spends
// the 2-slot endpoint's budget is refused there while the 3-slot
// endpoint still admits — the model-blind node gate #381 shipped
// would have refused the 3-slot model's job on the smaller
// endpoint's burst (or, with a summed gate, let the smaller
// endpoint be over-driven).
func TestOverloadGatePoolsPerEndpoint(t *testing.T) {
	blocked := newBlockingJobs()
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)

		// The 2-slot pool: two admitted, the third refused.
		f.send(conn, jobStartModelFrame("j_pa", "mock-1"))
		f.send(conn, jobStartModelFrame("j_pb", "mock-1"))
		f.send(conn, jobStartModelFrame("j_pc", "mock-1"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_pc" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_pc overloaded", rej)
		}

		// The 3-slot pool is untouched by that burst: its model's
		// job still runs — the gate the burst met was mock-1's own
		// endpoint's, never the node's.
		f.send(conn, jobStartModelFrame("j_pd", "mock-2"))
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)

		close(blocked.release)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second
	// mock-1's jobs park (they hold the 2-slot pool's permits);
	// mock-2's answer at once, so the script reads j_pd's done while
	// the 2-slot pool is still spent — the admission, not the
	// retirement, is the proof.
	cfg.Jobs = func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		if job.Model == "mock-2" {
			emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
			return
		}
		blocked.Run(ctx, job, emit)
	}
	cfg.Slots = func() (map[string]int, map[string]string) {
		return map[string]int{"e1": 2, "e2": 3},
			map[string]string{"mock-1": "e1", "mock-2": "e2"}
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	// j_pa and j_pb hold the 2-slot pool; j_pd never parks
	blocked.waitStarted(t, 2)
	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a done frame is missing")
	}
}

// TestOverloadGateSharesPoolAcrossModels pins #403's trap: two
// models behind one endpoint share that endpoint's budget. A
// per-model count would give each id the endpoint's whole 2 slots
// and admit four jobs to a 2-slot engine; the pools key on the
// endpoint, so the third job — whichever model it names — meets a
// spent pool.
func TestOverloadGateSharesPoolAcrossModels(t *testing.T) {
	blocked := newBlockingJobs()
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)

		f.send(conn, jobStartModelFrame("j_sa", "mock-1"))
		f.send(conn, jobStartModelFrame("j_sb", "mock-2"))
		f.send(conn, jobStartModelFrame("j_sc", "mock-2"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_sc" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_sc overloaded — the ids share one pool", rej)
		}

		close(blocked.release)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second
	cfg.Jobs = blocked.Run
	cfg.Slots = func() (map[string]int, map[string]string) {
		return map[string]int{"shared": 2},
			map[string]string{"mock-1": "shared", "mock-2": "shared"}
	}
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
		drainAds(t, pump, 150*time.Millisecond)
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
// longer has. The idle ad after the cancel is the proof the
// deferred cleanup ran (cancelJob itself deletes the map entry and
// pokes nothing; the poke comes from the cleanup, after the
// release).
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
		pump.recvCapacity(t, 2*time.Second) // the session-start ad (depth 0)

		f.send(conn, jobStartFrame("j_c1"))
		<-started
		f.send(conn, jobCancelFrame("j_c1"))
		<-canceled
		waitIdleAd(t, pump, 2*time.Second)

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
	cfg.Heartbeat = 10 * time.Second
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
	cfg.Slots = func() (map[string]int, map[string]string) {
		return slotsReport(1)
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — j_c2's done is missing")
	}
}

// TestChallengeClaimsCapacityPermit pins the challenge half of the
// gate: a probe set is engine work, so a dispatch against a spent
// gate is skipped — the runner never runs, silence is the refusal,
// and the scheduler re-dispatches — and one against a gate with a
// free permit runs. The j_r2-style second job.start is the skip
// proof: readLoop handles frames in order, so j_2's overloaded
// reject says the dispatch before it was already decided.
func TestChallengeClaimsCapacityPermit(t *testing.T) {
	held := make(chan struct{})
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		pump.recvCapacity(t, 2*time.Second) // the session-start ad (depth 0)

		// One permit, spent on j_1; the dispatch that follows is
		// skipped — readLoop handles it after j_1's claim, with the
		// permit held.
		f.send(conn, jobStartFrame("j_1"))
		f.send(conn, challengeDispatchFrame("ch_full"))
		f.send(conn, jobStartFrame("j_2"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_2" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_2 overloaded", rej)
		}

		// The permit comes back with j_1's retirement; the idle ad
		// is the release proof, and the retried dispatch runs.
		close(held)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		waitIdleAd(t, pump, 2*time.Second)
		f.send(conn, challengeDispatchFrame("ch_retry"))
		res := pump.recvType(
			t,
			protocol.TypeChallengeResult,
			2*time.Second,
		).(*protocol.ChallengeResult)
		if res.Challenge != "ch_retry" {
			t.Fatalf("result %+v, want ch_retry", res)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second
	cfg.Jobs = func(
		_ context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		if job.Job == "j_1" {
			<-held
		}
		emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
	}
	cfg.Challenges = func(
		_ context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		if d.Challenge == "ch_full" {
			t.Errorf("the runner ran for %s — a full gate skips the set",
				d.Challenge)
			return
		}
		emit(resultFor(d))
	}
	cfg.Slots = func() (map[string]int, map[string]string) {
		return slotsReport(1)
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — the result frame is missing")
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

// TestOverloadGateHoldsClaimedPoolAcrossRemap pins the
// claim-key-travels rule (#403): a job claims from the pool its
// model resolved to *at claim time*, and the release returns the
// permit to that pool — never re-resolving. The proof shape: the
// report remaps mock-1 from e1 to e2 while j_r1 still holds e1's
// only permit (the refresh drops e1, closing it), a challenge
// dispatch takes e2's only permit under the new mapping, then j_r1
// retires ALONE. The idle ad is the release-proof barrier: it
// fires from the deferred cleanup, after the permit has gone back.
// j_r3's refusal after that barrier is the pin — a release that
// re-resolved the model would have landed on e2 and freed it, and
// j_r3 would run.
func TestOverloadGateHoldsClaimedPoolAcrossRemap(t *testing.T) {
	releaseR1 := make(chan struct{})
	chalDone := make(chan struct{})
	started := make(chan struct{}, 1)
	var mode atomic.Int64
	mode.Store(1)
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

		// Report 1: e1:1, mock-1 on e1. The start ad proves the
		// first refresh read it, so j_r1's claim met e1's gate.
		f.send(conn, jobStartFrame("j_r1"))
		<-started
		// The remap lands as a refresh: report 2 answers e2:1 with
		// mock-1 moved onto it, and e1 dropped (closed).
		mode.Store(2)
		drainAds(t, pump, 150*time.Millisecond)
		d.Notify()
		pump.recvCapacity(t, 2*time.Second)

		// The challenge claims e2's only permit under the new
		// mapping (a dispatch claims from its model's pool); j_r2's
		// refusal proves the claim landed before anything retired.
		f.send(conn, challengeDispatchFrame("ch_hold"))
		f.send(conn, jobStartFrame("j_r2"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_r2" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_r2 overloaded — the challenge holds e2", rej)
		}

		// j_r1 retires alone. The idle ad fires from its deferred
		// cleanup, after the permit returned — to e1, the closed
		// pool it was claimed from.
		close(releaseR1)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		waitIdleAd(t, pump, 2*time.Second)

		// The pin: e2's permit is still the challenge's. A release
		// that re-resolved mock-1 at retirement would have freed e2
		// and this job.start would run.
		f.send(conn, jobStartFrame("j_r3"))
		rej = pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_r3" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf(
				"reject %+v, want j_r3 overloaded — j_r1's release went to e2, not e1",
				rej,
			)
		}

		close(chalDone)
		res := pump.recvType(
			t,
			protocol.TypeChallengeResult,
			2*time.Second,
		).(*protocol.ChallengeResult)
		if res.Challenge != "ch_hold" {
			t.Fatalf("result %+v, want ch_hold", res)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second
	cfg.Jobs = func(
		_ context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	) {
		if job.Job == "j_r1" {
			started <- struct{}{}
			<-releaseR1
		}
		emit(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
	}
	cfg.Challenges = func(
		_ context.Context,
		dd *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	) {
		if dd.Challenge == "ch_hold" {
			<-chalDone
		}
		emit(resultFor(dd))
	}
	cfg.Slots = func() (map[string]int, map[string]string) {
		if mode.Load() == 1 {
			return map[string]int{"e1": 1},
				map[string]string{"mock-1": "e1"}
		}
		return map[string]int{"e2": 1},
			map[string]string{"mock-1": "e2"}
	}
	d = dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a reject is missing")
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
		drainAds(t, pump, 150*time.Millisecond)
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
		waitIdleAd(t, pump, 2*time.Second)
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
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a done frame is missing")
	}
}

// TestOverloadGateUnknownModelClaimsLargestPool pins the fallback
// (#403): a job whose model the report does not name claims from
// the largest pool — the old single-gate ruling kept as the
// conservative floor — so its claim spends that pool's budget like
// any other (j_f2's refusal proves it), and a report with no pools
// closes the gate for it too (j_f3, j_f4): nothing has claimed a
// capacity yet, the pre-first-probe shape.
func TestOverloadGateUnknownModelClaimsLargestPool(t *testing.T) {
	blocked := newBlockingJobs()
	var mode atomic.Int64
	mode.Store(1)
	var d *dial.Dialer
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)

		// mystery-70b is named by no report; e1:1 is the largest
		// (only) pool, so j_f1 spends it.
		f.send(conn, jobStartModelFrame("j_f1", "mystery-70b"))
		f.send(conn, jobStartModelFrame("j_f2", "mystery-70b"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_f2" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_f2 overloaded — the fallback spent e1", rej)
		}

		// The report goes empty: the gate closes for the fallback
		// too, and stays closed after the permit returns (the pool
		// is closed, not deleted — its count is zero).
		mode.Store(2)
		drainAds(t, pump, 150*time.Millisecond)
		d.Notify()
		pump.recvCapacity(t, 2*time.Second)
		f.send(conn, jobStartModelFrame("j_f3", "mystery-70b"))
		rej = pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_f3" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf("reject %+v, want j_f3 overloaded against the closed gate", rej)
		}

		close(blocked.release)
		pump.recvType(t, protocol.TypeStreamDone, 2*time.Second)
		waitIdleAd(t, pump, 2*time.Second)
		f.send(conn, jobStartModelFrame("j_f4", "mystery-70b"))
		rej = pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_f4" || rej.Reason != protocol.CodeOverloaded {
			t.Fatalf(
				"reject %+v, want j_f4 still overloaded — the closed pool admits nothing",
				rej,
			)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Heartbeat = 10 * time.Second
	cfg.Jobs = blocked.Run
	cfg.Slots = func() (map[string]int, map[string]string) {
		if mode.Load() == 1 {
			return map[string]int{"e1": 1, "e2": 0},
				map[string]string{"mock-1": "e1"}
		}
		return nil, nil
	}
	d = dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	blocked.waitStarted(t, 1)
	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a reject is missing")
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
	cfg.Slots = func() (map[string]int, map[string]string) {
		return slotsReport(-3)
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — the reject is missing")
	}
}

// TestPausedOutranksOverloaded pins the reason precedence: a
// paused node says "paused" even with the gate shut, because the
// honest confession for a job.start on a paused node is the pause
// — the capacity number is not interesting until serving resumes.
func TestPausedOutranksOverloaded(t *testing.T) {
	scriptDone := make(chan struct{})
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		defer close(scriptDone)
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, jobStartFrame("j_pr"))
		rej := pump.recvType(
			t,
			protocol.TypeJobReject,
			2*time.Second,
		).(*protocol.JobReject)
		if rej.Job != "j_pr" || rej.Reason != "paused" {
			t.Fatalf("reject %+v, want j_pr paused", rej)
		}
	})

	cfg := dialjobConfig(f.url())
	cfg.Jobs = func(
		_ context.Context,
		_ *protocol.JobStart,
		_ func(protocol.Message),
	) {
		t.Errorf("the handler ran while paused")
	}
	cfg.Paused = func() bool { return true }
	cfg.Slots = func() (map[string]int, map[string]string) {
		return slotsReport(0)
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — the reject is missing")
	}
}
