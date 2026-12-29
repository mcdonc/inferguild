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

// dropModelID is the model id the delist directive frames carry in
// these tests.
const dropModelID = "mock-1"

// modelDropFrame is the hall's §11 delist directive (#473): the
// member delisted the model, so this node drops it from its engine
// config.
func modelDropFrame() *protocol.ModelDrop {
	return &protocol.ModelDrop{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeModelDrop,
			MID:  "fake_md",
			TS:   time.Now().UTC(),
		},
		Model: dropModelID,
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
		f.send(conn, modelDropFrame())
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.DropModel = func(model string) (bool, string, error) {
		probe.saw(model)
		return true, "", nil
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the wired DropModel to see the directive", 2*time.Second,
		func() bool { return probe.count() >= 1 })
	if got := probe.last(); got != dropModelID {
		t.Errorf("callback model = %q, want %q", got, dropModelID)
	}
}

// TestModelDropKeepsLogsOneLine pins the fix for the contradictory
// logs: when the config keeps the model (the drop did not land),
// the session logs the kept outcome and never also logs a drop.
func TestModelDropKeepsLogsOneLine(t *testing.T) {
	logBuf := &lockedBuffer{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, modelDropFrame())
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Log = newLockedLogger(logBuf)
	cfg.DropModel = func(model string) (bool, string, error) {
		return false, "the config's last model", nil
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the kept note in the log", 2*time.Second, func() bool {
		return strings.Contains(
			logBuf.String(), "model kept in the engine config",
		)
	})
	if strings.Contains(
		logBuf.String(), "model dropped from the engine config",
	) {
		t.Error("the kept path also logged a drop: contradictory lines")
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
		f.send(conn, modelDropFrame())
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
		f.send(conn, modelDropFrame())
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Log = newLockedLogger(logBuf)
	cfg.DropModel = func(model string) (bool, string, error) {
		return false, "", errors.New("drop refused: last model")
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

// TestModelDropBadFrameRefused pins the other half of refusal: a
// model.drop that fails validation — an empty model id — never
// reaches the DropModel callback. The session logs the refusal and
// keeps serving.
func TestModelDropBadFrameRefused(t *testing.T) {
	logBuf := &lockedBuffer{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, &protocol.ModelDrop{
			Envelope: protocol.Envelope{
				V:    protocol.Version,
				Type: protocol.TypeModelDrop,
				MID:  "fake_bad",
				TS:   time.Now().UTC(),
			},
			Model: "", // empty: ValidateModelDrop refuses it
		})
		pump.recvCapacity(t, 2*time.Second)
	})

	probe := &dropProbe{}
	cfg := dialjobConfig(f.url())
	cfg.Log = newLockedLogger(logBuf)
	cfg.DropModel = func(model string) (bool, string, error) {
		probe.saw(model)
		return true, "", nil
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the refusal in the log", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "model.drop refused")
	})
	if probe.count() != 0 {
		t.Error("the refused frame reached the DropModel callback")
	}
}
