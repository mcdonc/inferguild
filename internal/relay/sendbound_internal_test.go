package relay

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// parkedCatalog blocks its first Snapshot call until released: the
// session registers but its handshake never finishes, so the hub
// holds the session in the registry without it being ready.
type parkedCatalog struct {
	parked  chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *parkedCatalog) Snapshot() (int, protocol.Catalog, string) {
	p.once.Do(func() { close(p.parked) })
	<-p.release
	return 1, protocol.Catalog{}, "sig"
}

// TestCancelAtNodeLogsNonOfflineFailure pins the debug leg of #508's
// cancel bound: a node whose handshake is parked — Send waits on it,
// the SendTimeout expires, and the failure is a deadline rather than
// an offline answer — leaves a trace. The offline answer stays
// silent: the node-down path expects it, and a node already gone
// cannot work a dead job.
func TestCancelAtNodeLogsNonOfflineFailure(t *testing.T) {
	p := &parkedCatalog{
		parked:  make(chan struct{}),
		release: make(chan struct{}),
	}
	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_x": "tok"},
		Catalog: p,
	})
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		close(p.release)
		srv.Close()
		h.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, srv.URL+"/node", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	hello := &protocol.Hello{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeHello,
			MID: "m_c1", TS: time.Now().UTC(),
		},
		NodeID: "n_x",
		Token:  "tok",
		Daemon: protocol.DaemonReport{
			Name: "daemon", Version: "test",
			Engine: "llama.cpp b0", OS: "linux",
		},
	}
	b, err := protocol.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("hello: %v", err)
	}
	select {
	case <-p.parked:
	case <-time.After(2 * time.Second):
		t.Fatal("the handshake's catalog snapshot never parked")
	}
	// The session is registered but not ready: Send waits on it.
	testutil.WaitFor(t, func() bool {
		n, ok := h.Get("n_x")
		return ok && n.Connected
	})

	var buf bytes.Buffer
	r := &Relay{
		cfg: Config{
			Hub:         h,
			SendTimeout: 50 * time.Millisecond,
			Now:         time.Now,
		},
		hub: h,
		log: slog.New(slog.NewTextHandler(&buf,
			&slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	r.cancelAtNode(&job{id: "j_1", nodeID: "n_x"})
	if !strings.Contains(buf.String(), "job.cancel failed") {
		t.Fatalf("the non-offline cancel failure left no trace: %q",
			buf.String())
	}
}
