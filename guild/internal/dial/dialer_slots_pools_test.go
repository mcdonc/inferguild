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

// jobStartModelFrame is jobStartFrame with the model named — the
// per-endpoint suite dispatches two models.
func jobStartModelFrame(jobID, model string) *protocol.JobStart {
	j := jobStartFrame(jobID)
	j.Model = model
	return j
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
	stop, _ := runDialer(t, d)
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
	stop, _ := runDialer(t, d)
	defer stop()

	blocked.waitStarted(t, 2)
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
		drainAds(t, pump)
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
		waitIdleAd(t, pump)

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
	stop, _ := runDialer(t, d)
	defer stop()

	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a reject is missing")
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
		drainAds(t, pump)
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
		waitIdleAd(t, pump)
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
	stop, _ := runDialer(t, d)
	defer stop()

	blocked.waitStarted(t, 1)
	select {
	case <-scriptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the script never finished — a reject is missing")
	}
}
