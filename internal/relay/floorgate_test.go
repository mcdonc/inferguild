package relay_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

func TestFloorGateStandsAsideWhenNoNodeServes(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "dev"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm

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
	if es, err := led.Entries(ctx); err != nil || len(es) != 0 {
		t.Fatalf("entries = %v (err %v), want none — nothing dispatched", es, err)
	}
	if bal, err := led.Balance(ctx, "dev"); err != nil || bal != 0 {
		t.Fatalf("balance %d (err %v), want 0", bal, err)
	}
}

func TestFloorGateStandsAsideWhenOnlyOtherModelsServe(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "dev"); err != nil {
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
