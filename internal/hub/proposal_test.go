package hub_test

// The model.propose wire (#119, §11): member-authenticated, shaped
// like the catalog entry it drafts, forwarded to the hall's queue
// callback — and refused everywhere the rule says refuse.

import (
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// testProposal is a well-formed draft: one gguf container, measured
// files, claimed quant and context.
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

// validHex is a well-formed sha256 field value for the fixtures:
// a short head, then zero padding to the full 64 characters.
var validHex = "9f2c6a1b" + strings.Repeat("0", 56)

// expectLinkPending reads one frame and pins it as link.pending —
// the §2 opener's reply a linking session waits for.
func expectLinkPending(
	t *testing.T,
	c *testClient,
) *protocol.LinkPending {
	t.Helper()
	msg := c.recvFrame(t, 2*time.Second)
	p, ok := msg.(*protocol.LinkPending)
	if !ok {
		t.Fatalf("want link.pending, got %T", msg)
	}
	return p
}

// proposalsOf captures what the hub's OnProposal callback received.
type proposalsOf struct {
	got []struct {
		node string
		p    *protocol.ModelPropose
	}
}

// TestProposeForwardsToQueue pins the happy path: an authenticated
// session's well-formed draft reaches the queue callback with the
// node id it arrived on.
func TestProposeForwardsToQueue(t *testing.T) {
	seen := &proposalsOf{}
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnProposal = func(nodeID string, p *protocol.ModelPropose) {
			seen.got = append(seen.got, struct {
				node string
				p    *protocol.ModelPropose
			}{nodeID, p})
		}
	})
	_ = h
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.send(t, testProposal("qwen3-14b-q4"))
	deadline := time.Now().Add(2 * time.Second)
	for len(seen.got) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(seen.got) != 1 {
		t.Fatalf("queue callback saw %d proposals, want 1", len(seen.got))
	}
	if seen.got[0].node != testNodeID {
		t.Errorf("proposal attributed to %q, want %q",
			seen.got[0].node, testNodeID)
	}
	if seen.got[0].p.Model != "qwen3-14b-q4" {
		t.Errorf("proposal model = %q, want qwen3-14b-q4",
			seen.got[0].p.Model)
	}
	c.recvNothing(t, 200*time.Millisecond) // a good draft draws no reply
}

// TestProposeRefusedBeforeHello pins the member-auth check: a
// linking session has no node identity, nothing to attribute the
// draft to, and the frame is a bad_message — never stored.
func TestProposeRefusedBeforeHello(t *testing.T) {
	var called int
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnProposal = func(nodeID string, p *protocol.ModelPropose) {
			called++
		}
	})
	_ = h
	c := dialNode(t, srv, true)
	c.send(t, testLinkRequest())
	expectLinkPending(t, c)
	c.send(t, testProposal("sneaky-model"))
	expectError(t, c, protocol.CodeBadMessage)
	time.Sleep(100 * time.Millisecond)
	if called != 0 {
		t.Fatal("the queue callback ran for an unauthenticated draft")
	}
}

// TestProposeRefusedShapes pins the wire's shape refusals: an
// unknown container, an empty model, a file count the format
// cannot hold, a missing quant — each a bad_message, and the
// callback never fires.
func TestProposeRefusedShapes(t *testing.T) {
	var called int
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnProposal = func(nodeID string, p *protocol.ModelPropose) {
			called++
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
		time.Sleep(50 * time.Millisecond)
		if called != 0 {
			t.Fatalf("%s: the queue callback ran for a malformed draft", name)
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
