package relay_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// TestModelUnavailableIsTransientAcrossNodeOutage pins #220's
// non-stickiness against the #317 answer: while the model's only
// node is down — moments after it served — the guild answers the
// retryable 503 model_unavailable, and the moment the node redials
// and re-advertises, the model routes again. No residual state keeps
// either answer alive for the client.
//
// The live shape this guards: a hall restart (nixos-rebuild switch)
// bounces the node's connection for a few seconds. While the node is
// gone the guild answers "restarting, retry shortly" (the node served
// the model seconds ago, so this is the restart window, #317); when it
// redials under the same id and re-advertises, service resumes. The
// regression risk is state that outlives the outage — a session pin to
// the dead connection, an offline registry entry a reconnect fails to
// clear, a served set cached as empty — turning a transient answer
// into a sticky one. Step three is the guard: if recovery leaves any
// of that behind, the post-reconnect request errors instead of 200.
func TestModelUnavailableIsTransientAcrossNodeOutage(t *testing.T) {
	h, srv := startRelay(t, nil)

	// Up and serving: the request routes to the node and completes.
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")
	jobs := serveEvents(n, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("while the node serves: status %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the first request never reached the node")
	}

	// Outage: the node's connection is torn down. It served the model
	// moments ago, so the honest answer is the restart window's 503
	// model_unavailable (#317) — "retry shortly," not the 404 that
	// means "never."
	n.close()
	waitOffline(t, h, "n_a")

	resp = postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf(
			"while the node is down: status %d, want 503 model_unavailable",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "model_unavailable" || typ != "server_error" {
		t.Fatalf(
			"outage envelope = %q/%q, want model_unavailable/server_error",
			code, typ,
		)
	}

	// Recovery: the same node id redials and re-advertises. The
	// model must route again. An error here means recovery left
	// residual state behind and the answer went sticky — the exact
	// regression this test exists to catch.
	n2 := dialFakeNode(t, srv, "n_a")
	n2.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")
	jobs2 := serveEvents(n2, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp = postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"after the node redials: status %d, want 200 — "+
				"the answer went sticky",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case <-jobs2:
	case <-time.After(2 * time.Second):
		t.Fatal("the post-recovery request never reached the node")
	}
}
