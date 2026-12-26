package hub_test

import (
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

func testProposal(model string) *protocol.ModelPropose {
	return &protocol.ModelPropose{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeModelPropose,
			MID: "m_prop", TS: time.Now().UTC(),
		},
		Model:     model,
		Container: protocol.ContainerGGUF,
		Quant:     "q4_k_m",
		Context:   32768,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{
			{Name: model + ".gguf", SHA256: validHex, Bytes: 10485760000},
		},
	}
}

var validHex = "9f2c6a1b" + strings.Repeat("0", 56)

// proposalCapture is one draft the hub's OnProposal callback received.
// The callback runs on the session's goroutine and the test asserts
// from its own, so the capture travels over a channel — a slice shared
// by both goroutines is a data race, the append landing against the
// len and index reads (#349).
type proposalCapture struct {
	node string
	p    *protocol.ModelPropose
}

func TestProposeForwardsToQueue(t *testing.T) {
	proposals := make(chan proposalCapture, 4)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		// Non-blocking send: OnProposal runs on the session's read
		// goroutine and must not block it (hub.go's contract). The
		// channel starts empty, so the first capture always lands and
		// the test reads from the front; only excess duplicates can be
		// dropped, and any duplicate the test does receive fails it.
		cfg.OnProposal = func(nodeID string, p *protocol.ModelPropose) {
			select {
			case proposals <- proposalCapture{nodeID, p}:
			default:
			}
		}
	})
	_ = h
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.send(t, testProposal("qwen3-14b-q4"))
	var got proposalCapture
	select {
	case got = <-proposals:
	case <-time.After(2 * time.Second):
		t.Fatal("queue callback saw 0 proposals, want 1")
	}
	// Exactly one: a duplicate from the same frame is sent back-to-back
	// on the callback's goroutine, so it is already buffered when the
	// first is received and this short wait catches it.
	select {
	case extra := <-proposals:
		t.Fatalf("queue callback saw a duplicate proposal: %+v", extra)
	case <-time.After(200 * time.Millisecond):
	}
	if got.node != testNodeID {
		t.Errorf("proposal attributed to %q, want %q", got.node, testNodeID)
	}
	if got.p.Model != "qwen3-14b-q4" {
		t.Errorf("proposal model = %q, want qwen3-14b-q4", got.p.Model)
	}
	c.recvNothing(t, 200*time.Millisecond)
}

func TestProposeRefusedBeforeHello(t *testing.T) {
	// A channel, not a shared int: the callback writes and the test
	// reads, and an unsynchronized counter is the same race (#349).
	// The non-blocking send keeps the callback from ever blocking the
	// session goroutine.
	called := make(chan struct{}, 1)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnProposal = func(nodeID string, p *protocol.ModelPropose) {
			select {
			case called <- struct{}{}:
			default:
			}
		}
	})
	_ = h
	c := dialNode(t, srv, true)
	c.send(t, testProposal("sneaky-model"))
	expectError(t, c, protocol.CodeBadMessage)
	// Give an erroneous callback its window to fire; a receive that
	// lands is the race-free form of "called != 0".
	select {
	case <-called:
		t.Fatal("the queue callback ran for an unauthenticated draft")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestProposeRefusedShapes(t *testing.T) {
	// A channel, not a shared int — the same race-free "did it fire"
	// signal as TestProposeRefusedBeforeHello (#349).
	called := make(chan struct{}, 1)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnProposal = func(nodeID string, p *protocol.ModelPropose) {
			select {
			case called <- struct{}{}:
			default:
			}
		}
	})
	_ = h
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	cases := map[string]func(*protocol.ModelPropose){
		"empty model":    func(p *protocol.ModelPropose) { p.Model = "" },
		"bad container":  func(p *protocol.ModelPropose) { p.Container = "onnx" },
		"missing quant":  func(p *protocol.ModelPropose) { p.Quant = "" },
		"zero context":   func(p *protocol.ModelPropose) { p.Context = 0 },
		"missing engine": func(p *protocol.ModelPropose) { p.Engine = "" },
		"no files": func(p *protocol.ModelPropose) {
			p.Files = nil
		},
		"two gguf files": func(p *protocol.ModelPropose) {
			p.Files = append(p.Files, p.Files[0])
		},
		"path separator": func(p *protocol.ModelPropose) {
			p.Files[0].Name = "../escape.gguf"
		},
		"bad sha256": func(p *protocol.ModelPropose) {
			p.Files[0].SHA256 = "not-hex"
		},
		"zero bytes": func(p *protocol.ModelPropose) {
			p.Files[0].Bytes = 0
		},
	}
	for name, breakIt := range cases {
		p := testProposal("qwen3-14b-q4")
		breakIt(p)
		c.send(t, p)
		expectError(t, c, protocol.CodeBadMessage)
		select {
		case <-called:
			t.Fatalf("%s: the queue callback ran for a malformed draft", name)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// TestProposeWithoutQueueIsIgnored pins the no-queue hall: the
// frame is touched and dropped, no reply, no crash — the
// forward-compatibility rule's shape for a guildhall that holds no
// queue.
func TestProposeWithoutQueueIsIgnored(t *testing.T) {
	h, srv := startTestHub(t, nil)
	_ = h
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)
	c.send(t, testProposal("qwen3-14b-q4"))
	c.recvNothing(t, 200*time.Millisecond)
}
