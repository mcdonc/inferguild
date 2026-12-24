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
