package relay_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// advertiseRung sends one capacity frame whose slot carries the
// named rung and (for the hash lane) the manifest digest. Declared
// slots come from an attached engine only (the hub refuses a
// guild-built declared claim — #84's arrival cross-check), so the
// frame carries the attached mode whenever the rung needs it. The
// wait at the end makes the call deterministic: a POST after
// advertiseRung reads this frame, never the previous one.
func advertiseRung(
	t *testing.T,
	h *hub.Hub,
	n *fakeNode,
	state, rung, digest string,
) {
	engine := protocol.EngineReport{}
	if rung == protocol.AssuranceDeclared {
		engine = protocol.EngineReport{
			Family: "vllm",
			Mode:   protocol.EngineModeAttached,
		}
	}
	slots := []protocol.ModelSlot{
		{ID: "m-q4", Digest: digest, Assurance: rung, SlotsFree: 2},
	}
	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_c",
			TS:   time.Now().UTC(),
		},
		State:  state,
		GPU:    protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Engine: engine,
		Models: slots,
		Queue:  protocol.QueueReport{},
	})
	waitSlots(t, h, n.nodeID, slots)
}

func expectNoDispatch(
	t *testing.T,
	srv *httptest.Server,
	n *fakeNode,
	jobs chan *protocol.JobStart,
	model, why string,
) {
	t.Helper()
	resp := postChat(t, srv, chatBody(model, "hi", true))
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
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.AssuranceFloor = protocol.AssuranceChallengeVerified
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
		"a declared rung below the moot's floor",
	)

	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceHashVerified,
		"sha256:ok",
	)
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"hash-verified at a challenge floor: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the hash-verified slot was never dispatched")
	}
}

type fakeVerdicts struct{ pass bool }

func (f *fakeVerdicts) Passing(nodeID, model string) bool { return f.pass }

func TestEntryMinimumGatesDispatch(t *testing.T) {
	verdicts := &fakeVerdicts{pass: true}
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {
			price:    protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling:  1e9,
			digest:   "sha256:ok",
			assurMin: protocol.AssuranceHashVerified,
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Challenges = verdicts
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
		"a declared rung under the entry's hash-verified minimum",
	)

	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceHashVerified,
		"sha256:ok",
	)
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"hash-verified under the entry's minimum: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the hash-verified slot was never dispatched")
	}

	// The leg where the two readings diverge: the gate judges the
	// minted rung, not the ad's word. Under a challenge-verified
	// entry minimum, an advertised declared slot refuses when judged
	// by its ad (rank 0 < 1) and routes when judged by its mint
	// (rank 1 ≥ 1, the verdict still passing). A regression to
	// judging the advertised word would fail here.
	cat.set("m-q4", fakeEntry{
		price:    protocol.Price{InPer1k: 1, OutPer1k: 2},
		ceiling:  1e9,
		digest:   "sha256:ok",
		assurMin: protocol.AssuranceChallengeVerified,
	})
	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	resp = postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"a minted challenge rung under the entry's minimum: status %d, want 200",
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
}

func TestChallengeVerdictMintsTheRung(t *testing.T) {
	verdicts := &fakeVerdicts{pass: false}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.AssuranceFloor = protocol.AssuranceChallengeVerified
		cfg.Challenges = verdicts
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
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
	expectNoDispatch(t, srv, n, jobs, "m-q4", "a lapsed challenge verdict")

	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceHashVerified,
		"sha256:ok",
	)
	resp = postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"hash-verified without a verdict: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
}

func TestRequesterAssuranceFloor(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceHashVerified,
		"sha256:ok",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	resp := postChatAssurance(
		t,
		srv,
		chatBody("m-q4", "hi", true),
		protocol.AssuranceHashVerified,
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"hash-verified at the hash floor: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the hash-verified slot was never dispatched")
	}

	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	resp = postChatAssurance(
		t,
		srv,
		chatBody("m-q4", "hi", true),
		protocol.AssuranceHashVerified,
	)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"a declared rung under the requester's hash floor: status %d, want 404",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	noJob(t, jobs, "a declared rung under the requester's hash floor")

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
	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
		"the requester's word cannot lower the moot's floor",
	)
}

func TestGarbageAssuranceHeaderIs400(t *testing.T) {
	_, srv := startRelay(t, nil)
	for _, word := range []string{
		"attested",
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

func TestDeclaredSlotRoutesWithoutDigest(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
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

func TestHashRungNeedsAttestedDigest(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceHashVerified,
		"",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
		"a hash-verified claim with no digest",
	)

	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceHashVerified,
		"sha256:lying",
	)
	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
		"a hash-verified claim with a foreign digest",
	)

	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceHashVerified,
		"sha256:ok",
	)
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("attested hash slot: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	advertiseRung(
		t,
		h,
		n,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	resp = postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"declared slot beside a catalog: status %d, want 200",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
}

func TestAssuranceFloorMovesThePin(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	nB := dialFakeNode(t, srv, "n_b")
	advertiseRung(
		t,
		h,
		nB,
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	waitActive(t, h, "n_b")
	jobsB := serveEvents(nB, []string{"one"}, protocol.UsageReport{}, "stop")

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

	nA := dialFakeNode(t, srv, "n_a")
	advertiseRung(
		t,
		h,
		nA,
		protocol.NodeStateActive,
		protocol.AssuranceHashVerified,
		"sha256:ok",
	)
	waitActive(t, h, "n_a")
	jobsA := serveEvents(nA, []string{"two"}, protocol.UsageReport{}, "stop")

	resp = postChatAssurance(
		t,
		srv,
		chatBody("m-q4", "hi", true),
		protocol.AssuranceHashVerified,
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
			t.Fatal("the hash-verified node saw an empty job id")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the floored request never reached the hash-verified node")
	}
	noJob(t, jobsB, "the declared home under a hash floor")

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

func TestMixedRungSlotsGateAndRoute(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
		"m-q4x": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok2",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.AssuranceFloor = protocol.AssuranceHashVerified
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")

	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_c",
			TS:   time.Now().UTC(),
		},
		State: protocol.NodeStateActive,
		GPU:   protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Engine: protocol.EngineReport{
			Family: "vllm",
			Mode:   protocol.EngineModeAttached,
		},
		Models: []protocol.ModelSlot{
			{ID: "m-q4", Assurance: protocol.AssuranceDeclared, SlotsFree: 1},
			{
				ID:        "m-q4x",
				Digest:    "sha256:ok2",
				Assurance: protocol.AssuranceHashVerified,
				SlotsFree: 1,
			},
		},
		Queue: protocol.QueueReport{},
	})
	waitSlots(t, h, "n_a", []protocol.ModelSlot{
		{ID: "m-q4", Assurance: protocol.AssuranceDeclared, SlotsFree: 1},
		{
			ID:        "m-q4x",
			Digest:    "sha256:ok2",
			Assurance: protocol.AssuranceHashVerified,
			SlotsFree: 1,
		},
	})
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"declared model under a hash floor: status %d, want 404 — the gate "+
				"refuses the slot",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)

	resp = postChat(t, srv, chatBody("m-q4x", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"attested model under a hash floor: status %d, want 200 via the "+
				"attested slot",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the attested slot was never dispatched")
	}

	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_c",
			TS:   time.Now().UTC(),
		},
		State: protocol.NodeStateActive,
		GPU:   protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Engine: protocol.EngineReport{
			Family: "vllm",
			Mode:   protocol.EngineModeAttached,
		},
		Models: []protocol.ModelSlot{
			{
				ID:        "m-q4x",
				Digest:    "sha256:lying",
				Assurance: protocol.AssuranceHashVerified,
				SlotsFree: 1,
			},
		},
		Queue: protocol.QueueReport{},
	})
	waitSlots(t, h, "n_a", []protocol.ModelSlot{
		{
			ID:        "m-q4x",
			Digest:    "sha256:lying",
			Assurance: protocol.AssuranceHashVerified,
			SlotsFree: 1,
		},
	})
	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4x",
		"every free slot failed its rung's proof",
	)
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
