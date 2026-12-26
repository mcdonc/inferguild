package dial_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/protocol"
)

// catalogUpdateFrame is the fake guildhall's §4 push: the whole
// Book of Rates, version and signature attached.
func catalogUpdateFrame(version int) *protocol.CatalogUpdate {
	return &protocol.CatalogUpdate{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCatalogUpdate,
			MID:  "fake_cu",
			TS:   time.Now().UTC(),
		},
		CatalogVersion: version,
		Signature:      "ed25519:fake_sig",
		Catalog: protocol.Catalog{
			Models: []protocol.ModelEntry{
				{ID: "mock-1", Quant: "q4_0", Context: 8192},
			},
		},
	}
}

// TestCatalogUpdatePassedToCallback pins the session's catalog half
// (§4): the update reaches the wired verifier whole — version,
// signature, and models — and the session stays up afterwards.
func TestCatalogUpdatePassedToCallback(t *testing.T) {
	versions := make(chan int, 2)
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, catalogUpdateFrame(7))

		// The cadence after the push is the survival assertion: a
		// catalog update, accepted or refused, is never fatal.
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Catalog = func(version int, cat protocol.Catalog, signature string) error {
		if signature != "ed25519:fake_sig" {
			t.Errorf("callback signature = %q", signature)
		}
		if len(cat.Models) != 1 || cat.Models[0].ID != "mock-1" {
			t.Errorf("callback catalog = %+v", cat.Models)
		}
		versions <- version
		return nil
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()
	wait()

	select {
	case v := <-versions:
		if v != 7 {
			t.Errorf("callback version = %d, want 7", v)
		}
	default:
		t.Error("the wired callback never saw the catalog update")
	}
}

// TestCatalogRefusalKeptSessionAlive pins the refused half: a
// verifier that refuses the snapshot (a bad signature, say) gets its
// error logged, and the previous catalog stays in force — the
// session keeps serving advertisements.
func TestCatalogRefusalKeptSessionAlive(t *testing.T) {
	logBuf := &lockedBuffer{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, catalogUpdateFrame(8))
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Log = newLockedLogger(logBuf)
	cfg.Catalog = func(version int, cat protocol.Catalog, signature string) error {
		return errors.New("refused: signature did not verify")
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()
	wait()

	if !strings.Contains(logBuf.String(), "catalog update refused") {
		t.Error("the log never names the refusal")
	}
}

// TestCatalogUnwiredWarns pins the fail-closed half: a dialer with
// no verifier wired logs the refusal-by-absence, and the session
// stays up.
func TestCatalogUnwiredWarns(t *testing.T) {
	logBuf := &lockedBuffer{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if f.readHello(conn) == nil {
			return
		}
		f.send(conn, welcomeFrame())
		pump := startPump(conn)
		f.send(conn, catalogUpdateFrame(9))
		pump.recvCapacity(t, 2*time.Second)
	})

	cfg := dialjobConfig(f.url())
	cfg.Log = newLockedLogger(logBuf)
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()
	wait()

	if !strings.Contains(logBuf.String(), "no verifier wired") {
		t.Error("the log never names the missing verifier")
	}
}
