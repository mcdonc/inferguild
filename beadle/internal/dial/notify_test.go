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

// countCapacity runs a fake guildhall whose script counts every
// capacity frame the dialer sends, and returns that counter.
func countCapacity(t *testing.T, f *fakeGuildhall) *atomic.Int64 {
	t.Helper()
	var capacity atomic.Int64
	f.script = func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		rctx, rcancel := context.WithCancel(context.Background())
		defer rcancel()
		go func() { <-f.hold; rcancel() }()
		for {
			typ, b, err := conn.Read(rctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			if msg, derr := protocol.Decode(b); derr == nil {
				if _, ok := msg.(*protocol.Capacity); ok {
					capacity.Add(1)
				}
			}
		}
	}
	return &capacity
}

// TestNotifyAdvertisesImmediately pins §1.3's "and on change" half:
// with a heartbeat too slow to fire, a Notify delivers an
// advertisement within milliseconds — an unhealthy flip must not
// wait out the heartbeat to reach the guildhall.
func TestNotifyAdvertisesImmediately(t *testing.T) {
	f := startFake(t, nil)
	capacity := countCapacity(t, f)
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Heartbeat = 10 * time.Second // the heartbeat will not fire
	d := dial.New(cfg)
	stop := runDialer(t, d)

	poll(t, "the first advertisement", 2*time.Second, func() bool {
		return capacity.Load() >= 1
	})
	d.Notify()
	poll(t, "the poked advertisement", 500*time.Millisecond, func() bool {
		return capacity.Load() >= 2
	})
	stop()
}

// TestNotifyCoalescesWhileDisconnected pins the parked-poke
// semantics: notifies with no live session park one token (two
// coalesce to one), and the next session's capacity loop delivers
// it as its second advertisement. No flip is lost to a dead
// connection.
func TestNotifyCoalescesWhileDisconnected(t *testing.T) {
	f := startFake(t, nil)
	capacity := countCapacity(t, f)
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Heartbeat = 10 * time.Second
	d := dial.New(cfg)

	d.Notify() // no session yet: parks
	d.Notify() // coalesces into the same token
	stop := runDialer(t, d)

	poll(t, "the parked poke's delivery", 2*time.Second, func() bool {
		return capacity.Load() >= 2
	})
	// Two ads — the session's opening one plus the parked poke —
	// and no third: the heartbeat is 10s and nothing else pokes.
	time.Sleep(150 * time.Millisecond)
	if got := capacity.Load(); got != 2 {
		t.Errorf(
			"advertisements = %d, want 2 — pokes must coalesce, not double-send",
			got,
		)
	}
	stop()
}
