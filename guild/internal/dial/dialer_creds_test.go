package dial_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// rotatingCreds is a stored identity the test can rotate mid-run —
// the shape `guild attach` produces when it mints a fresh token
// while the daemon is between sessions.
type rotatingCreds struct {
	mu      sync.Mutex
	id      string
	tok     string
	cleared bool
}

func (c *rotatingCreds) Current() (string, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok == "" {
		return "", "", false
	}
	return c.id, c.tok, true
}

func (c *rotatingCreds) Save(id, tok string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.id, c.tok, c.cleared = id, tok, false
	return nil
}

func (c *rotatingCreds) Clear() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tok = ""
	c.cleared = true
	return nil
}

func (c *rotatingCreds) isCleared() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cleared
}

// tokenLog records every token the fake guildhall saw in a hello —
// the assertion surface for "which identity did the dialer use".
type tokenLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *tokenLog) add(tok string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, tok)
}

func (l *tokenLog) count(tok string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, t := range l.seen {
		if t == tok {
			n++
		}
	}
	return n
}

func (l *tokenLog) total() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

// gatekeeper is the fake guildhall's auth: it holds the one token
// each node_id may hello with — the hall half of a rotation.
type gatekeeper struct {
	mu     sync.Mutex
	accept map[string]string
}

func (g *gatekeeper) valid(hello *protocol.Hello) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	want, known := g.accept[hello.NodeID]
	return known && hello.Token == want
}

func (g *gatekeeper) set(nodeID, tok string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.accept[nodeID] = tok
}

// readHelloShort is readHello with the caller's timeout: the
// identity-less redials of the discard test never hello, and the
// default 2s park would pace the whole test.
func readHelloShort(
	t *testing.T, conn *websocket.Conn, wait time.Duration,
) *protocol.Hello {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	typ, b, err := conn.Read(ctx)
	if err != nil {
		return nil
	}
	if typ != websocket.MessageText {
		return nil
	}
	msg, err := protocol.Decode(b)
	if err != nil {
		return nil
	}
	hello, ok := msg.(*protocol.Hello)
	if !ok {
		return nil
	}
	return hello
}

// TestCredsRotationPickedUpOnRedial pins the mid-session rotation
// shape (#242: attach mints while the daemon runs): a session that
// dies and redials hellos with the identity as it is stored NOW,
// not as the last handshake cached it — a rotated token
// authenticates on the very next dial, with no auth_failed detour.
func TestCredsRotationPickedUpOnRedial(t *testing.T) {
	creds := &rotatingCreds{id: testNodeID, tok: testToken}
	gate := &gatekeeper{accept: map[string]string{testNodeID: testToken}}
	tokens := &tokenLog{}
	drop := make(chan struct{})

	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		hello := readHelloShort(t, conn, 2*time.Second)
		if hello == nil {
			return
		}
		tokens.add(hello.Token)
		if !gate.valid(hello) {
			f.send(conn, errorFrame(protocol.CodeAuthFailed))
			conn.Close(websocket.StatusPolicyViolation, protocol.CodeAuthFailed)
			return
		}
		f.send(conn, welcomeFrame())
		if f.conns.Load() == 1 {
			// The first session ends only when the test rotates: the
			// hall closes the connection, and the redial that follows
			// is the assertion's subject.
			select {
			case <-drop:
				conn.Close(websocket.StatusNormalClosure, "rotating")
			case <-f.hold:
			}
			return
		}
		<-f.hold
	})
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Credentials = creds
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()

	testutil.Poll(t, "the first session on the old token", 2*time.Second,
		func() bool {
			return tokens.total() == 1
		})

	// The rotation: the hall moves to a new token and the stored
	// identity follows — the member ran `guild attach` mid-run.
	newTok := testToken + "-rotated"
	if err := creds.Save(testNodeID, newTok); err != nil {
		t.Fatal(err)
	}
	gate.set(testNodeID, newTok)
	close(drop)

	testutil.Poll(t, "the redial's hello on the rotated token", 4*time.Second,
		func() bool {
			return tokens.count(newTok) >= 1
		})
	testutil.Poll(t, "the rotated session established", 4*time.Second,
		func() bool {
			return f.conns.Load() >= 2
		})
	if got := tokens.count(testToken); got > 1 {
		t.Errorf(
			"%d hellos carried the old token after the rotation, want 1",
			got,
		)
	}
}

// TestRejectedTokenIsDiscarded pins connect's auth_failed discard
// (#242): a stored token the guildhall rejects is cleared — the
// next attempt warns "no node identity stored" (pending attach)
// instead of looping auth_failed against a spent secret forever,
// and no hello after the discard carries the spent token.
func TestRejectedTokenIsDiscarded(t *testing.T) {
	creds := &rotatingCreds{id: testNodeID, tok: "spent-token"}
	logBuf := &lockedBuffer{}
	tokens := &tokenLog{}
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		hello := readHelloShort(t, conn, 250*time.Millisecond)
		if hello != nil {
			tokens.add(hello.Token)
			f.send(conn, errorFrame(protocol.CodeAuthFailed))
			conn.Close(
				websocket.StatusPolicyViolation,
				protocol.CodeAuthFailed,
			)
		}
	})
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Credentials = creds
	cfg.Log = newLockedLogger(logBuf)
	cfg.MinBackoff = 5 * time.Millisecond
	cfg.MaxBackoff = 10 * time.Millisecond
	d := dial.New(cfg)
	stop, _ := runDialer(t, d)
	defer stop()

	testutil.Poll(t, "the rejected token's discard", 2*time.Second, func() bool {
		return creds.isCleared()
	})
	testutil.Poll(t, "the pending-attach warning", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "no node identity stored")
	})
	if strings.Contains(logBuf.String(), "spent-token") {
		t.Error("the log contains the token")
	}

	// After the discard the loop is an identity loop: dials keep
	// coming (the dialer retries toward a pending attach), but none
	// hellos with the spent secret again.
	testutil.Poll(t, "more dials after the discard", 2*time.Second, func() bool {
		return f.conns.Load() >= 4
	})
	spent := tokens.count("spent-token")
	// The window in which a re-hello carrying the discarded token
	// would show up.
	time.Sleep(200 * time.Millisecond)
	if got := tokens.count("spent-token"); got != spent {
		t.Errorf(
			"%d more hellos carried the discarded token after Clear",
			got-spent,
		)
	}
}
