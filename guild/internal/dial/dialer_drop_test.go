package dial_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// modelDropFrame is the hall's §11 delist directive (#473): the
// member delisted the model, so this node drops it from its engine
// config.
func modelDropFrame(model string) *protocol.ModelDrop {
	return &protocol.ModelDrop{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeModelDrop,
			MID:  "fake_md",
			TS:   time.Now().UTC(),
		},
		Model: model,
	}
}

// dropProbe records the models the wired DropModel callback saw, safe
// to read from the test goroutine while the session's read loop
// writes it.
type dropProbe struct {
	mu     sync.Mutex
	models []string
}

func (p *dropProbe) saw(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.models = append(p.models, model)
}

func (p *dropProbe) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.models)
}

func (p *dropProbe) last() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.models) == 0 {
		return ""
	}
	return p.models[len(p.models)-1]
}

// TestModelDropCallsCallback pins the delist directive's daemon half
// (#473): a model.drop reaches the wired DropModel callback with the
// model id, and the session stays up afterwards.
func TestModelDropCallsCallback(t *testing.T) {
	probe := &dropProbe{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, modelDropFrame("mock-1"))
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.DropModel = func(model string) error {
		probe.saw(model)
		return nil
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the wired DropModel to see the directive", 2*time.Second,
		func() bool { return probe.count() >= 1 })
	if got := probe.last(); got != "mock-1" {
		t.Errorf("callback model = %q, want %q", got, "mock-1")
	}
}

// TestModelDropUnwiredKeepsSessionAlive pins the honesty of the
// optional callbacks: with no DropModel wired, a model.drop is
// ignored (logged), and the session keeps serving.
func TestModelDropUnwiredKeepsSessionAlive(t *testing.T) {
	logBuf := &lockedBuffer{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, modelDropFrame("mock-1"))
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url()) // DropModel stays nil
	cfg.Log = newLockedLogger(logBuf)
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the ignored-directive note in the log", 2*time.Second,
		func() bool {
			return strings.Contains(
				logBuf.String(), "no engine config wired")
		})
}

// TestModelDropRefusalKeepsSessionAlive pins the refused half: a
// DropModel that errors is logged, never fatal — the session keeps
// serving what the catalog still vouches for.
func TestModelDropRefusalKeepsSessionAlive(t *testing.T) {
	logBuf := &lockedBuffer{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, modelDropFrame("mock-1"))
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Log = newLockedLogger(logBuf)
	cfg.DropModel = func(model string) error {
		return errors.New("drop refused: last model")
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the refusal in the log", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "did not land")
	})
	if !strings.Contains(logBuf.String(), "drop refused: last model") {
		t.Error("the log never carries the refusal's reason")
	}
}
