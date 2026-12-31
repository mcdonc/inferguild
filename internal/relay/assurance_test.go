package relay_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// advertiseRung sends one capacity frame whose slot carries the
// named rung. The wait at the end makes the call deterministic: a
// POST after advertiseRung reads this frame, never the previous
// one.
func advertiseRung(
	t *testing.T,
	h *hub.Hub,
	n *fakeNode,
	rung string,
) {
	slots := []protocol.ModelSlot{
		{ID: "m-q4", Assurance: rung, SlotsFree: 2},
	}
	// The hub degrades a legacy word in place (#536), so the stored
	// ad reads declared — the wait tracks the stored shape, never
	// the sent one.
	stored := []protocol.ModelSlot{
		{ID: "m-q4", Assurance: rung, SlotsFree: 2},
	}
	if rung == "" || rung == protocol.AssuranceLegacyHashVerified {
		stored[0].Assurance = protocol.AssuranceDeclared
	}
	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_c",
			TS:   time.Now().UTC(),
		},
		State:  protocol.NodeStateActive,
		GPU:    protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Models: slots,
		Queue:  protocol.QueueReport{},
	})
	waitSlots(t, h, n.nodeID, stored)
}

func expectNoDispatch(
	t *testing.T,
	srv *httptest.Server,
	jobs chan *protocol.JobStart,
	why string,
) {
	t.Helper()
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"%s: status %d, want 404 model_not_found",
			why,
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	noJob(t, jobs, why)
}

func TestAssuranceFloorGatesDispatch(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.AssuranceFloor = protocol.AssuranceChallengeVerified
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(t, h, n, protocol.AssuranceDeclared)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	expectNoDispatch(
		t,
		srv,
		jobs,
		"a declared rung below the moot's floor",
	)
}

type fakeVerdicts struct{ pass bool }

func (f *fakeVerdicts) Passing(nodeID, model string) bool { return f.pass }

// nodeVerdicts mints only the nodes its map names — the pin test
// needs one node passing while another serves the same model
// unminted.
type nodeVerdicts struct {
	mu   sync.Mutex
	pass map[string]bool
}

func (f *nodeVerdicts) set(nodeIDs []string, pass bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range nodeIDs {
		f.pass[id] = pass
	}
}

func (f *nodeVerdicts) Passing(nodeID, model string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pass[nodeID]
}

func TestChallengeVerdictMintsTheRung(t *testing.T) {
	verdicts := &fakeVerdicts{pass: false}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.AssuranceFloor = protocol.AssuranceChallengeVerified
		cfg.Challenges = verdicts
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(t, h, n, protocol.AssuranceDeclared)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	expectNoDispatch(
		t,
		srv,
		jobs,
		"a declared rung with no challenge verdict",
	)

	verdicts.pass = true
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"a passing challenge verdict: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the minted slot was never dispatched")
	}

	verdicts.pass = false
	expectNoDispatch(t, srv, jobs, "a lapsed challenge verdict")
}

func TestRequesterAssuranceFloor(t *testing.T) {
	verdicts := &fakeVerdicts{pass: false}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Challenges = verdicts
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(t, h, n, protocol.AssuranceDeclared)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	// The requester's word tightens the floor past the slot's rung
	// with no verdict behind it: the honest model_not_found.
	resp := postChatAssurance(
		t,
		srv,
		chatBody("m-q4", "hi", true),
		protocol.AssuranceChallengeVerified,
	)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"declared under the requester's challenge floor: status %d, want 404",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	noJob(t, jobs, "declared under the requester's challenge floor")

	verdicts.pass = true
	resp = postChatAssurance(
		t,
		srv,
		chatBody("m-q4", "hi", true),
		protocol.AssuranceChallengeVerified,
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"a minted slot under the requester's challenge floor: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	resp = postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"declared at the moot's default floor: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
}

func TestRequesterFloorCannotLoosenMootFloor(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.AssuranceFloor = protocol.AssuranceChallengeVerified
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(t, h, n, protocol.AssuranceDeclared)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	expectNoDispatch(
		t,
		srv,
		jobs,
		"the requester's word cannot lower the moot's floor",
	)
}

// TestGarbageAssuranceHeaderIs400 pins the header's vocabulary
// (#536): declared and challenge-verified are the words; the
// retired hash-verified rung is garbage like any typo, because a
// client asking for it is asking for a guarantee no node can
// claim.
func TestGarbageAssuranceHeaderIs400(t *testing.T) {
	_, srv := startRelay(t, nil)
	for _, word := range []string{
		"attested",
		"hash-verified",
		"HASH-VERIFIED",
		"hash_verified",
		"hash-verifed",
	} {
		resp := postChatAssurance(t, srv, chatBody("m-q4", "hi", true), word)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf(
				"assurance header %q: status %d, want 400",
				word,
				resp.StatusCode,
			)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
	}
}

// TestLegacyRungDegradesAndRoutes pins the transition's relay half
// (#536): an ad carrying the retired hash-verified word — the frame
// an old daemon still sends — lands in the registry as declared
// (the hub rewrote it in place), routes at the declared floor, and
// the dispatch reaches the node. No refusal, no delist.
func TestLegacyRungDegradesAndRoutes(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(t, h, n, protocol.AssuranceLegacyHashVerified)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"legacy rung: status %d, want 200 — the hub degraded it to declared",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the degraded slot was never dispatched")
	}
	// The registry holds the rewritten word, not the legacy one.
	nState, _ := h.Get("n_a")
	if c := nState.Capacity; c == nil ||
		c.Models[0].Assurance != protocol.AssuranceDeclared {
		t.Fatalf("the stored ad kept the legacy word: %+v", c.Models)
	}
}

func TestDeclaredSlotRoutes(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(t, h, n, protocol.AssuranceDeclared)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"declared slot at the declared floor: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case j := <-jobs:
		if j.Model != "m-q4" {
			t.Fatalf("dispatched model %q, want m-q4", j.Model)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the declared slot was never dispatched")
	}
}

func TestAssuranceFloorMovesThePin(t *testing.T) {
	verdicts := &nodeVerdicts{pass: map[string]bool{}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Challenges = verdicts
	})
	nB := dialFakeNode(t, srv, "n_b")
	advertiseRung(t, h, nB, protocol.AssuranceDeclared)
	waitActive(t, h, "n_b")
	jobsB := serveEvents(nB, []string{"one"}, protocol.UsageReport{})

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the pin's home was never dispatched")
	}

	// The verdicts mint only n_a: the floored request must leave the
	// declared home and land on the minted node.
	verdicts.set([]string{"n_a"}, true)
	nA := dialFakeNode(t, srv, "n_a")
	advertiseRung(t, h, nA, protocol.AssuranceDeclared)
	waitActive(t, h, "n_a")
	jobsA := serveEvents(nA, []string{"two"}, protocol.UsageReport{})

	resp = postChatAssurance(
		t,
		srv,
		chatBody("m-q4", "hi", true),
		protocol.AssuranceChallengeVerified,
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("floored request: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case j := <-jobsA:
		if j.Job == "" {
			t.Fatal("the minted node saw an empty job id")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the floored request never reached the minted node")
	}
	noJob(t, jobsB, "the declared home under a challenge floor")

	resp = postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("follow-up: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the broken pin did not re-scan from the registry order")
	}
}

func postChatAssurance(
	t *testing.T,
	srv *httptest.Server,
	body, assurance string,
) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if assurance != "" {
		req.Header.Set(relay.HeaderAssuranceMin, assurance)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST chat: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}
