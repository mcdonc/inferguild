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

// catalogProbe records what the wired catalog callback saw, safe to
// read from the test goroutine while the session's read loop writes
// it: the read loop processes the catalog.update after the first
// capacity frame is already out (the capacity loop starts first),
// so the body must poll for the handler's evidence rather than
// assert it synchronously.
type catalogProbe struct {
	mu       sync.Mutex
	versions []int
}

func (p *catalogProbe) saw(version int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.versions = append(p.versions, version)
}

func (p *catalogProbe) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.versions)
}

func (p *catalogProbe) last() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.versions) == 0 {
		return 0
	}
	return p.versions[len(p.versions)-1]
}

// pushCatalog is the scripted fake's catalog half: send the update,
// then prove the connection outlives it — one more capacity frame
// after the push. The frame is a survival check, not an ordering
// barrier: the callback's evidence is the body's poll.
func pushCatalog(
	t *testing.T,
	f *fakeGuildhall,
	conn *websocket.Conn,
	version int,
) {
	t.Helper()
	if f.readHello(conn) == nil {
		return
	}
	f.send(conn, welcomeFrame())
	pump := startPump(conn)
	f.send(conn, catalogUpdateFrame(version))
	pump.recvCapacity(t, 2*time.Second)
}

// TestCatalogUpdatePassedToCallback pins the session's catalog half
// (§4): the update reaches the wired verifier whole — version,
// signature, and models — and the session stays up afterwards.
func TestCatalogUpdatePassedToCallback(t *testing.T) {
	probe := &catalogProbe{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		pushCatalog(t, f, conn, 7)
	})

	cfg := dialjobConfig(f.url())
	cfg.Catalog = func(version int, cat protocol.Catalog, signature string) error {
		if signature != "ed25519:fake_sig" {
			t.Errorf("callback signature = %q", signature)
		}
		if len(cat.Models) != 1 || cat.Models[0].ID != "mock-1" {
			t.Errorf("callback catalog = %+v", cat.Models)
		}
		probe.saw(version)
		return nil
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the wired callback to see the update", 2*time.Second,
		func() bool { return probe.count() >= 1 })
	if got := probe.last(); got != 7 {
		t.Errorf("callback version = %d, want 7", got)
	}
}

// TestCatalogRefusalKeptSessionAlive pins the refused half: a
// verifier that refuses the snapshot (a bad signature, say) gets its
// error logged, and the previous catalog stays in force — the
// session keeps serving advertisements.
func TestCatalogRefusalKeptSessionAlive(t *testing.T) {
	logBuf := &lockedBuffer{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		pushCatalog(t, f, conn, 8)
	})

	cfg := dialjobConfig(f.url())
	cfg.Log = newLockedLogger(logBuf)
	cfg.Catalog = func(version int, cat protocol.Catalog, signature string) error {
		return errors.New("refused: signature did not verify")
	}
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the refusal in the log", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "catalog update refused")
	})
	if !strings.Contains(logBuf.String(), "refused: signature did not verify") {
		t.Error("the log never carries the refusal's reason")
	}
}

// TestCatalogUnwiredWarns pins the fail-closed half: a dialer with
// no verifier wired logs the refusal-by-absence, and the session
// stays up.
func TestCatalogUnwiredWarns(t *testing.T) {
	logBuf := &lockedBuffer{}
	f, wait := startScriptedFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		pushCatalog(t, f, conn, 9)
	})

	cfg := dialjobConfig(f.url())
	cfg.Log = newLockedLogger(logBuf)
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()
	wait()

	testutil.Poll(t, "the missing-verifier warning", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "no verifier wired")
	})
}
