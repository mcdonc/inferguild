package relay_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// TestModelNotFoundIsTransientAcrossNodeOutage pins #220: a
// model_not_found 404 is a pure function of the registry at dispatch
// time. It appears only while no node is routable for the model, and
// the moment a node redials and re-advertises, the model routes
// again — no residual state keeps the error alive for the client.
//
// The live shape this guards: a hall restart (nixos-rebuild switch)
// bounces the node's connection for a few seconds. While the node is
// gone the guild honestly answers 404; when it redials under the same
// id and re-advertises, service resumes. The regression risk is state
// that outlives the outage — a session pin to the dead connection, an
// offline registry entry a reconnect fails to clear, a served set
// cached as empty — turning a transient 404 into a sticky one. Step
// three is the guard: if recovery leaves any of that behind, the
// post-reconnect request 404s instead of 200.
func TestModelNotFoundIsTransientAcrossNodeOutage(t *testing.T) {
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

	// Outage: the node's connection is torn down. While it is gone
	// nothing is routable, and the honest answer is the 404 — this
	// is the only window the error may appear in.
	n.close()
	waitOffline(t, h, "n_a")

	resp = postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("while the node is down: status %d, want 404", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != "model_not_found" {
		t.Fatalf("outage error code %q, want model_not_found", body.Error.Code)
	}

	// Recovery: the same node id redials and re-advertises. The
	// model must route again. A 404 here means recovery left
	// residual state behind and the 404 went sticky — the exact
	// regression this test exists to catch.
	n2 := dialFakeNode(t, srv, "n_a")
	n2.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")
	jobs2 := serveEvents(n2, []string{"hi"}, protocol.UsageReport{}, "stop")

	resp = postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"after the node redials: status %d, want 200 — the 404 went sticky",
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
