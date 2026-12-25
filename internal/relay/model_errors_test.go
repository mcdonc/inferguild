package relay_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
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

// TestBusyVersusAbsent pins #294's two shapes side by side, with the
// catalog listing both models so the split is purely capacity versus
// absence. m-busy is advertised active with zero free slots — served,
// no capacity — and answers 503 overloaded. m-missing is listed but
// no node advertises it, and answers 404 model_not_found. The same
// fact — no node could take the job — gets the same code on the
// post-dispatch path; this is the pick-time half of that vocabulary.
func TestBusyVersusAbsent(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-busy":    {digest: "sha256:ok"},
		"m-missing": {digest: "sha256:ok"},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-busy", 0, "sha256:ok")
	waitActive(t, h, "n_a")

	// Served, no capacity → 503 overloaded, not 404.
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
	// A pick-time refusal dispatches nothing: the node saw no frame.
	if m := n.recvMaybe(150 * time.Millisecond); m != nil {
		t.Fatalf("busy model received %T — no dispatch expected", m)
	}

	// Listed but advertised by no node → 404 model_not_found.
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
		// The moot's floor is hash-verified; a declared slot is
		// under it, so the gated node's free slot is refused.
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
	// A pick-time refusal dispatches nothing.
	if m := nFull.recvMaybe(150 * time.Millisecond); m != nil {
		t.Fatalf("full node received %T — no dispatch expected", m)
	}
	if m := nGated.recvMaybe(150 * time.Millisecond); m != nil {
		t.Fatalf("gated node received %T — no dispatch expected", m)
	}
}

// TestModelResolution pins the pick rule: only an active node with
// the model and a free slot is routable. Every shape below is a node
// advertising the model but unable to take the job — paused,
// draining, unhealthy, or active with zero free slots. #294: these
// answer 503 overloaded, not 404. The model is served — it is in the
// advertisement — it just has no capacity right now, so the client
// hears "retry later," not "this model does not exist." (A model no
// node advertises, or the catalog does not list, still answers 404 —
// pinned by TestUnknownModel and the catalog tests.)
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
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if nn, ok := h.Get("n_a"); ok && nn.Capacity != nil {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}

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

// TestUnknownModel pins the 404: a model no node serves is not the
// guild's to answer.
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

// --- #317: the restart window. A model whose only server advertised
// --- it within the window and is now unreachable — re-dialed but not
// --- yet advertising, or unhealthy while it re-verifies — is "not
// --- now," not "never": the retryable 503 model_unavailable, not the
// --- 404 model_not_found. The window is bounded — past it the memory
// --- retires and the 404 returns — and it is classification-only:
// --- nothing dispatches to a node that has not re-advertised the
// --- model, and an active node that simply stopped carrying it is a
// --- 404, not a restart.

// TestRestartWindowAnswersUnavailable pins the retryable 503 across
// the two unreachable shapes the registry can tell apart from
// "never": a node that re-dialed under the same id but has not
// advertised yet (its restart memory crossed the reconnect), and a
// node that is advertising without the model while it re-verifies
// (unhealthy, the boot shape). Neither dispatches.
func TestRestartWindowAnswersUnavailable(t *testing.T) {
	t.Run("reconnecting", func(t *testing.T) {
		h, srv := startRelay(t, nil)
		n := dialFakeNode(t, srv, "n_a")
		n.advertise(protocol.NodeStateActive, "m-q4", 2)
		waitActive(t, h, "n_a")
		n.close()
		waitOffline(t, h, "n_a")

		// The same id redials; the restart memory crossed the
		// reconnect, but the fresh session has not advertised yet.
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
		// Classification-only: the un-advertised session must not
		// receive a job off the carried-over memory.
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
		// The node re-advertises unhealthy carrying a different
		// model: m-q4 is out of the frame while it re-verifies, and
		// the node is not active — the boot shape (#317's step 3).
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

// TestRestartWindowDoesNotFireForActiveNode pins the window's other
// bound: a node that is connected and active and simply not carrying
// the model has made its decision — the model went cold there, not
// the node going away — so the answer stays the 404, not the restart
// window's 503. This is also the shape #275's trust boundary leans
// on: an endorsed node that stopped serving a model must not read as
// "restarting" to a requester whose universe excludes the nodes that
// still serve it.
func TestRestartWindowDoesNotFireForActiveNode(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")
	// The node stays active but stops carrying m-q4.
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

// TestRestartWindowDoesNotFireForPausedOrDrainingNode pins the other
// half of the deliberate-claim boundary (#317): a connected node
// advertising paused or draining has made a deliberate statement about
// itself, so a model missing from that frame is not "restarting, retry
// shortly" even though its stamp is still inside the window. Paused
// means the member stopped it on purpose; draining means it is
// leaving — neither is a node coming back. Both answer the 404.
func TestRestartWindowDoesNotFireForPausedOrDrainingNode(t *testing.T) {
	for _, state := range []string{
		protocol.NodeStatePaused, protocol.NodeStateDraining,
	} {
		t.Run(state, func(t *testing.T) {
			h, srv := startRelay(t, nil)
			n := dialFakeNode(t, srv, "n_a")
			n.advertise(protocol.NodeStateActive, "m-q4", 2)
			waitActive(t, h, "n_a")
			// The node stays connected but stops carrying m-q4 and
			// announces paused / draining instead.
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
