package dial_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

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

func TestNotifyAdvertisesImmediately(t *testing.T) {
	f := startFake(t, nil)
	capacity := countCapacity(t, f)
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Heartbeat = 10 * time.Second
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)

	testutil.Poll(t, "the first advertisement", 2*time.Second, func() bool {
		return capacity.Load() >= 1
	})
	d.Notify()
	testutil.Poll(t, "the poked advertisement", 500*time.Millisecond, func() bool {
		return capacity.Load() >= 2
	})
	stop()
}

func TestNotifyCoalescesWhileDisconnected(t *testing.T) {
	f := startFake(t, nil)
	capacity := countCapacity(t, f)
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Heartbeat = 10 * time.Second
	d := dial.New(cfg)

	d.Notify()
	d.Notify()
	stop, _ := runDialer(t, d)

	testutil.Poll(t, "the parked poke's delivery", 2*time.Second, func() bool {
		return capacity.Load() >= 2
	})

	// The window in which a double-send would have surfaced as a
	// third advertisement.
	time.Sleep(150 * time.Millisecond)
	if got := capacity.Load(); got != 2 {
		t.Errorf(
			"advertisements = %d, want 2 — pokes must coalesce, not double-send",
			got,
		)
	}
	stop()
}
