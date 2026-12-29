package relay_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #294: the client error for a model the gateway cannot serve
// --- right now. A 404 model_not_found reads as "this model does not
// --- exist here" — the client gives up or falls back to another
// --- provider. A 503 overloaded reads as "retry later". A busy node
// --- frees its slots in seconds to minutes, so a model that is served
// --- but has no capacity must not answer the 404 that means "never".
// --- The split is capacity versus absence: served-but-full (and
// --- served-but-paused/unhealthy) is a 503; absent-from-the-registry
// --- (or unlisted by the catalog) is a 404. Policy-gated slots stay a
// --- 404 — the router's deliberate non-leakage, pinned in the gate
// --- tests.

func TestBusyVersusAbsent(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-busy":    {digest: "sha256:ok"},
		"m-missing": {digest: "sha256:ok"},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest("m-busy", 0, "sha256:ok")
	waitActive(t, h, "n_a")

	resp := postChat(t, srv, chatBody("m-busy", "hi", false))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf(
			"busy model: status %d, want 503 overloaded, not 404",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "overloaded" || typ != "server_error" {
		t.Fatalf(
			"busy envelope = %q/%q, want overloaded/server_error",
			code, typ,
		)
	}

	if m := n.recvMaybe(150 * time.Millisecond); m != nil {
		t.Fatalf("busy model received %T — no dispatch expected", m)
	}

	resp2 := postChat(t, srv, chatBody("m-missing", "hi", false))
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"missing model: status %d, want 404 model_not_found",
			resp2.StatusCode,
		)
	}
	_, typ2, code2 := errorEnvelope(t, resp2)
	if code2 != "model_not_found" || typ2 != "invalid_request_error" {
		t.Fatalf(
			"missing envelope = %q/%q, want "+
				"model_not_found/invalid_request_error",
			code2, typ2,
		)
	}
}

// TestPolicyGatedBeatsBusy pins the precedence when a model is both
// full and gated: one node advertises it active with zero free slots,
// a second advertises it with a free slot a dispatch gate refuses
// (here an assurance rung under the moot's floor). The classifier
// reads the advertisement, not the gate verdicts, so the free slot on
// the gated node makes the answer policy-gated — a 404 — rather than
// the 503 a full-only registry would give. The precedence is
// deliberate: the gate is the guild's word about a node, and
// non-leakage keeps it a 404 even when it harshens the answer.
func TestPolicyGatedBeatsBusy(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {

		cfg.AssuranceFloor = protocol.AssuranceHashVerified
	})
	nFull := dialFakeNode(t, srv, "n_a")
	nFull.advertise(protocol.NodeStateActive, "m-q4", 0)
	waitActive(t, h, "n_a")
	nGated := dialFakeNode(t, srv, "n_b")
	nGated.advertiseSlots(protocol.NodeStateActive, []protocol.ModelSlot{{
		ID: "m-q4", SlotsFree: 1, Assurance: protocol.AssuranceDeclared,
	}})
	waitActive(t, h, "n_b")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"full + gated: status %d, want 404 — policy-gated "+
				"beats busy, not overloaded",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "model_not_found" || typ != "invalid_request_error" {
		t.Fatalf(
			"envelope = %q/%q, want "+
				"model_not_found/invalid_request_error",
			code, typ,
		)
	}

	if m := nFull.recvMaybe(150 * time.Millisecond); m != nil {
		t.Fatalf("full node received %T — no dispatch expected", m)
	}
	if m := nGated.recvMaybe(150 * time.Millisecond); m != nil {
		t.Fatalf("gated node received %T — no dispatch expected", m)
	}
}

func TestModelResolution(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		slots int
	}{
		{"paused node", protocol.NodeStatePaused, 2},
		{"draining node", protocol.NodeStateDraining, 2},
		{"unhealthy node", protocol.NodeStateUnhealthy, 2},
		{"no free slots", protocol.NodeStateActive, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, srv := startRelay(t, nil)
			n := dialFakeNode(t, srv, "n_a")
			n.advertise(tc.state, "m-q4", tc.slots)
			testutil.Poll(t, "node n_a capacity", 2*time.Second, func() bool {
				nn, ok := h.Get("n_a")
				return ok && nn.Capacity != nil
			})

			resp := postChat(t, srv, chatBody("m-q4", "hi", false))
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf(
					"status %d, want 503 — served but no capacity",
					resp.StatusCode,
				)
			}
			_, typ, code := errorEnvelope(t, resp)
			if code != "overloaded" || typ != "server_error" {
				t.Fatalf(
					"envelope = %q/%q, want code overloaded, "+
						"type server_error",
					code, typ,
				)
			}
		})
	}
}

func TestUnknownModel(t *testing.T) {
	_, srv := startRelay(t, nil)
	resp := postChat(t, srv, chatBody("nope", "hi", false))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != "model_not_found" {
		t.Fatalf("error code %q", body.Error.Code)
	}
}

func TestRestartWindowAnswersUnavailable(t *testing.T) {
	t.Run("reconnecting", func(t *testing.T) {
		h, srv := startRelay(t, nil)
		n := dialFakeNode(t, srv, "n_a")
		n.advertise(protocol.NodeStateActive, "m-q4", 2)
		waitActive(t, h, "n_a")
		n.close()
		waitOffline(t, h, "n_a")

		n2 := dialFakeNode(t, srv, "n_a")
		resp := postChat(t, srv, chatBody("m-q4", "hi", false))
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf(
				"reconnecting: status %d, want 503 model_unavailable",
				resp.StatusCode,
			)
		}
		_, typ, code := errorEnvelope(t, resp)
		if code != "model_unavailable" || typ != "server_error" {
			t.Fatalf(
				"reconnecting envelope = %q/%q, want "+
					"model_unavailable/server_error",
				code, typ,
			)
		}

		if m := n2.recvMaybe(150 * time.Millisecond); m != nil {
			t.Fatalf(
				"reconnecting node received %T — carried memory must not route",
				m,
			)
		}
	})

	t.Run("verifying", func(t *testing.T) {
		h, srv := startRelay(t, nil)
		n := dialFakeNode(t, srv, "n_a")
		n.advertise(protocol.NodeStateActive, "m-q4", 2)
		waitActive(t, h, "n_a")

		n.advertiseSlots(protocol.NodeStateUnhealthy, []protocol.ModelSlot{{
			ID: "m-other", SlotsFree: 1, Assurance: protocol.AssuranceHashVerified,
		}})
		waitSlots(t, h, "n_a", []protocol.ModelSlot{{
			ID: "m-other", SlotsFree: 1, Assurance: protocol.AssuranceHashVerified,
		}})

		resp := postChat(t, srv, chatBody("m-q4", "hi", false))
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf(
				"verifying: status %d, want 503 model_unavailable",
				resp.StatusCode,
			)
		}
		_, typ, code := errorEnvelope(t, resp)
		if code != "model_unavailable" || typ != "server_error" {
			t.Fatalf(
				"verifying envelope = %q/%q, want "+
					"model_unavailable/server_error",
				code, typ,
			)
		}
		if m := n.recvMaybe(150 * time.Millisecond); m != nil {
			t.Fatalf(
				"verifying node received %T — must not dispatch to a "+
					"node not advertising the model",
				m,
			)
		}
	})
}

// TestRestartWindowExpiresToNotFound pins the window's bound: once a
// node has been gone past the restart window its memory retires and
// the answer reverts to the 404 — a node dead for good must not keep
// promising its return. The stamp is taken before the close and
// offline waits, which only add elapsed time, so the 120ms sleep puts
// elapsed well past the 50ms window and the memory is unambiguously
// old by the request.
func TestRestartWindowExpiresToNotFound(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.RestartWindow = 50 * time.Millisecond
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")
	n.close()
	waitOffline(t, h, "n_a")

	// The restart window is the behavior under test: the model must
	// be gone from the routing table once the window has passed, and
	// the window is a wall-clock span no state flip marks.
	time.Sleep(120 * time.Millisecond)
	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"past the window: status %d, want 404 model_not_found",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "model_not_found" || typ != "invalid_request_error" {
		t.Fatalf(
			"past the window: envelope = %q/%q, want "+
				"model_not_found/invalid_request_error",
			code, typ,
		)
	}
}

func TestRestartWindowDoesNotFireForActiveNode(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")

	n.advertise(protocol.NodeStateActive, "m-other", 1)
	waitSlots(t, h, "n_a", []protocol.ModelSlot{{
		ID: "m-other", SlotsFree: 1, Assurance: protocol.AssuranceHashVerified,
	}})

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"active node dropped the model: status %d, want 404 — "+
				"the restart window must not fire for an active node",
			resp.StatusCode,
		)
	}
	_, _, code := errorEnvelope(t, resp)
	if code != "model_not_found" {
		t.Fatalf(
			"active node dropped the model: code %q, want model_not_found",
			code,
		)
	}
}

func TestRestartWindowDoesNotFireForPausedOrDrainingNode(t *testing.T) {
	for _, state := range []string{
		protocol.NodeStatePaused, protocol.NodeStateDraining,
	} {
		t.Run(state, func(t *testing.T) {
			h, srv := startRelay(t, nil)
			n := dialFakeNode(t, srv, "n_a")
			n.advertise(protocol.NodeStateActive, "m-q4", 2)
			waitActive(t, h, "n_a")

			n.advertise(state, "m-other", 1)
			waitSlots(t, h, "n_a", []protocol.ModelSlot{{
				ID: "m-other", SlotsFree: 1,
				Assurance: protocol.AssuranceHashVerified,
			}})

			resp := postChat(t, srv, chatBody("m-q4", "hi", false))
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf(
					"%s node dropped the model: status %d, want 404 — "+
						"a deliberate frame is not a restart",
					state, resp.StatusCode,
				)
			}
			_, _, code := errorEnvelope(t, resp)
			if code != "model_not_found" {
				t.Fatalf(
					"%s node dropped the model: code %q, want "+
						"model_not_found",
					state, code,
				)
			}
		})
	}
}
