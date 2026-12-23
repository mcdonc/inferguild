package relay_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #259: the gate stands aside when no node serves the model ---

// TestFloorGateStandsAsideWhenNoNodeServes pins #259: when no node
// advertises the model, the escape's rule holds vacuously — nothing
// dispatches, nothing charges — and the request answers with
// pickNode's honest model_not_found instead of below_floor. This is
// the solo guild mid-restart: the founder's balance sits at 0, the
// worst case exceeds the floor's slack, and the old shape answered
// 402 for the whole window the only node was down.
func TestFloorGateStandsAsideWhenNoNodeServes(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "dev"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		// Worst case 200 groats (200,000-token budget at 1 grot per
		// K) against a −100 floor: a balance-0 member cannot pay it.
		// No node is connected at all — the only node is mid-restart.
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    200000,
		}
	})

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"status %d, want 404 — no node serves the model, so "+
				"model_not_found answers, not below_floor",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "model_not_found" || typ != "invalid_request_error" {
		t.Fatalf(
			"envelope = %q/%q, want code model_not_found, type invalid_request_error",
			code, typ,
		)
	}
	if es, err := led.Entries(); err != nil || len(es) != 0 {
		t.Fatalf("entries = %v (err %v), want none — nothing dispatched", es, err)
	}
	if bal, err := led.Balance("dev"); err != nil || bal != 0 {
		t.Fatalf("balance %d (err %v), want 0", bal, err)
	}
}

// TestFloorGateStandsAsideWhenOnlyOtherModelsServe pins the other
// shape of #259: a node is connected, but it advertises a different
// model. The serving loop skips it, so the rule still holds
// vacuously and model_not_found answers. This is the node-up-but-
// model-not-loaded window.
func TestFloorGateStandsAsideWhenOnlyOtherModelsServe(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "dev"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    200000,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-other", 1)
	waitActive(t, h, "n_a")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"status %d, want 404 — the node serves m-other, not m-q4",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "model_not_found" || typ != "invalid_request_error" {
		t.Fatalf(
			"envelope = %q/%q, want code model_not_found, type invalid_request_error",
			code, typ,
		)
	}
	if m := n.recvMaybe(200 * time.Millisecond); m != nil {
		t.Fatalf("node saw %T after a 404 — no dispatch for m-q4", m)
	}
}

// --- #261: a rejected member is flagged for the assembly ---

// TestFloorGateFlagsExhaustedMember pins #261: when the gate rejects
// below_floor, the member is flagged in the ledger — the after-path is
// a flag the assembly can see, not a silent wall. The flag ensures the
// member on the way (the gate runs ahead of the posting path's
// EnsureMember), so a first-timer is flagged too. The ensured member
// shows in `member list` until served or attested — an accepted side
// effect of flagging at the gate, acknowledged in FlagFloorExhausted.
// No identity store is
// configured here, so the self-deal escape never stands aside and the
// gate keeps its pure form: a balance-0 member cannot pay the estimate.
func TestFloorGateFlagsExhaustedMember(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: 0,
			MaxTokens:    500,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	// Balance 0 at floor 0 cannot pay the 1-groat estimate: reject.
	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402", resp.StatusCode)
	}

	// The reject flagged the member, and the flag ensured them.
	events, err := led.Events("dev")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(events) == 0 ||
		events[len(events)-1].Kind != ledger.EventFloorExhausted {
		t.Fatalf("events = %+v; want a trailing floor_exhausted flag", events)
	}
}
