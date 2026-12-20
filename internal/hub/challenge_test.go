package hub_test

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// --- §9's answer half (#90): challenge.result arrives from the
// daemon, the hub validates the frame's addressing, and the
// scheduler's callback gets it. The verdict is the callback's word,
// never this frame's.

// testChallengeResult is a well-addressed result frame.
func testChallengeResult(challenge, model string) *protocol.ChallengeResult {
	return &protocol.ChallengeResult{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeChallengeResult,
			MID:  "n_cr",
			TS:   time.Now().UTC(),
		},
		Challenge: challenge,
		Model:     model,
		Probes: []protocol.ProbeResult{{
			Probe:       "p_canary",
			Text:        "gamma",
			UsageReport: protocol.UsageReport{PromptTokens: 5, OutputTokens: 1},
		}},
	}
}

// TestChallengeResultForwarded pins the callback wiring: a
// well-addressed result reaches the scheduler callback with the
// node's identity, and a guildhall with no callback wired touches
// and drops the same frame — the session lives either way.
func TestChallengeResultForwarded(t *testing.T) {
	got := make(chan *protocol.ChallengeResult, 1)
	_, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnChallenge = func(nodeID string, res *protocol.ChallengeResult) {
			got <- res
		}
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.send(t, testChallengeResult("ch_1", "m-q4"))
	select {
	case res := <-got:
		if res.Challenge != "ch_1" || res.Model != "m-q4" {
			t.Errorf("forwarded result is %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the result never reached the scheduler callback")
	}
}

// TestChallengeResultWithoutCallback pins the no-probe-file shape:
// no OnChallenge wired, a well-addressed result is stored nowhere
// and answered with nothing — the session stays.
func TestChallengeResultWithoutCallback(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.send(t, testChallengeResult("ch_1", "m-q4"))
	waitFor(t, 2*time.Second, func() bool {
		_, ok := nodeState(t, h, testNodeID)
		return ok
	})
	// No error frame follows: read would deliver one as the next
	// message; the absence is asserted by the session's health below.
	c.send(t, testCapacity(protocol.NodeStateActive))
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil
	})
}

// TestChallengeResultBadAddressing pins the wire rule: a result that
// names neither its set nor its model is a bad message — the
// scheduler's id check cannot judge a frame with no id.
func TestChallengeResultBadAddressing(t *testing.T) {
	for _, tc := range []struct{ challenge, model string }{
		{"", "m-q4"},
		{"ch_1", ""},
		{"", ""},
	} {
		h, srv := startTestHub(t, func(cfg *hub.Config) {
			cfg.OnChallenge = func(string, *protocol.ChallengeResult) {
				t.Error(
					"a badly addressed result reached the scheduler callback",
				)
			}
		})
		c := dialNode(t, srv, true)
		c.send(t, testHello(testNodeID, testToken))
		expectWelcome(t, c)

		c.send(t, testChallengeResult(tc.challenge, tc.model))
		expectError(t, c, protocol.CodeBadMessage)

		n, _ := nodeState(t, h, testNodeID)
		if !n.Connected {
			t.Fatalf(
				"challenge/model %q/%q: the session died on a bad result",
				tc.challenge,
				tc.model,
			)
		}
	}
}

// TestDuplicateModelSlotRefused pins the wire rule the per-rung
// pricing hangs on (#92's review): an advertisement naming one
// model twice is a bad message. The relay routes to the first free
// slot and bills the rung it judged there; a declared slot beside a
// hash-verified twin would make that rung ambiguous.
func TestDuplicateModelSlotRefused(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	dup := testCapacity(protocol.NodeStateActive)
	dup.Engine.Mode = protocol.EngineModeAttached
	dup.Models = []protocol.ModelSlot{
		{ID: "m-q4", Assurance: protocol.AssuranceDeclared, SlotsFree: 1},
		{
			ID:        "m-q4",
			Digest:    "sha256:ok",
			Assurance: protocol.AssuranceHashVerified,
			SlotsFree: 1,
		},
	}
	c.send(t, dup)
	expectError(t, c, protocol.CodeBadMessage)

	n, _ := nodeState(t, h, testNodeID)
	if n.Capacity != nil {
		t.Errorf("the duplicate-slot ad stored anyway: %+v", n.Capacity.Models)
	}
	if !n.Connected {
		t.Error("the session died on a duplicate model slot")
	}

	// Two different models are the honest shape, and they store.
	ok := testCapacity(protocol.NodeStateActive)
	ok.Engine.Mode = protocol.EngineModeAttached
	ok.Models = []protocol.ModelSlot{
		{ID: "m-q4", Assurance: protocol.AssuranceDeclared, SlotsFree: 1},
		{
			ID:        "m-q4x",
			Digest:    "sha256:ok",
			Assurance: protocol.AssuranceHashVerified,
			SlotsFree: 1,
		},
	}
	c.send(t, ok)
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil && len(n.Capacity.Models) == 2
	})
}
