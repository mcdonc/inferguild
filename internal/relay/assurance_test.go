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

// --- #84: the assurance ladder in the ad and the dispatch floor —
// the moot's configured floor and the requester's per-request one
// (whichever is stricter) gate which advertised rungs route. The
// refusal shape is engine_build_min's: routing-only, the node
// skipped, the client answered with the honest model_not_found.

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
		Tiers:  []string{"open"},
	})
	waitSlots(t, h, n.nodeID, slots)
}

// expectNoDispatch answers a request with the honest 404 and fails
// the test if a job.start reached the node anyway.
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

// TestAssuranceFloorGatesDispatch pins the moot's floor (#84): with
// the floor at challenge-verified, a declared-only node gets no
// dispatch — and the same node, re-advertising an attested hash
// slot, routes. The gate is per-request policy, not a registry
// change: the node stays connected and active throughout.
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

	// The same node claims the hash rung with an attested digest: the
	// floor admits it. (A daemon cannot send challenge-verified —
	// the mint is guildhall-side, #90 — so the hash rung, or a
	// challenge verdict through cfg.Challenges, is the way past this
	// floor.)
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

// fakeVerdicts is the challenge scheduler's seam (#90): the test's
// word on which node+model pairs currently pass. Flip `pass` between
// requests — a request reads it once, and no request is in flight
// while a test flips it.
type fakeVerdicts struct{ pass bool }

func (f *fakeVerdicts) Passing(nodeID, model string) bool { return f.pass }

// TestEntryMinimumGatesDispatch pins the entry minimum (#118): the
// cataloged entry requiring hash-verified is not routed to a node
// serving it at declared only — the weights-less-proxy shape stays
// unroutable with the entry present. The challenge mint cannot
// rescue the shape: a passing verdict lifts the rung to
// challenge-verified, and the entry still refuses it, because no
// mint mints bytes. Only the node advertising an attested hash slot
// routes. The gate is per-entry catalog policy, not a registry
// change: the node stays connected and active throughout.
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

	// Declared under a hash-verified entry minimum: no dispatch,
	// whatever the challenge verdict would mint on top.
	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
		"a declared rung under the entry's hash-verified minimum",
	)

	// The same node claims the hash rung with an attested digest: the
	// entry admits it — the only shape the founder's floor accepts.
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

// TestChallengeVerdictMintsTheRung pins the mint (#90, §9): at a
// challenge-verified floor, a declared slot routes only while its
// node's current challenge verdict stands — passing mints the rung,
// a lapsed verdict unmints it, and the ad's word is never the gate's
// input on its own. The verdict upgrades only: a hash-verified slot
// keeps routing with no verdict at all.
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

	// No verdict: the declared rung faces the floor alone.
	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
		"a declared rung with no challenge verdict",
	)

	// The verdict stands: the same declared slot routes.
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

	// The verdict lapses (a rotation the node has not answered): the
	// rung unmints, and the floor gates again.
	verdicts.pass = false
	expectNoDispatch(t, srv, n, jobs, "m-q4", "a lapsed challenge verdict")

	// The mint upgrades only: a hash-verified slot keeps routing
	// with no verdict at all — a failed challenge never downgrades
	// the ad's own claim.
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

// TestRequesterAssuranceFloor pins the requester's per-request floor
// (#84): a header asking for the hash rung refuses a hash-verified
// slot alone — and the same request without the header routes.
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

	// The rung the ad claims is hash-verified; the digest attests.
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

	// A weaker node under the same header: refused. The request
	// carries the header — expectNoDispatch posts without it, and
	// without it the declared slot routes at the moot's floor.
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

	// The header gone: the declared slot routes again — the floor is
	// per-request, never sticky.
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

// TestRequesterFloorCannotLoosenMootFloor pins the stricter-wins rule
// (#84): a requester naming declared under a moot floor of
// challenge-verified gets the moot's floor — policy is a floor, not
// a negotiation.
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

// TestGarbageAssuranceHeaderIs400 pins the header's value policy: an
// unknown rung word is a client error answered with the rungs a
// correct client sends — never silently read as declared, which
// would downgrade exactly the policy the client asked for.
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

// TestDeclaredSlotRoutesWithoutDigest pins the declared rung's wire
// shape (#84): a declared slot carries no digest, and it routes at a
// floor that admits it — with no Book of Rates configured, nothing
// is attestable and nothing needs to be; the rung is the claim.
func TestDeclaredSlotRoutesWithoutDigest(t *testing.T) {
	h, srv := startRelay(t, nil) // no catalog: the floor alone judges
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

// TestHashRungNeedsAttestedDigest pins the digest gate's scoping to
// the rung that claims hashed bytes (#44 under #84's ladder): a slot
// claiming hash-verified must name a digest the signed catalog
// confirms — an unknown digest, or an empty one, is refused even at
// a floor that admits the rung. A declared slot under the same
// catalog routes: its rung faced the floor, and no bytes were
// claimed.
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

	// The lying shape: the hash rung with nothing to attest. The
	// catalog is configured, so the claim needs the proof.
	expectNoDispatch(
		t,
		srv,
		n,
		jobs,
		"m-q4",
		"a hash-verified claim with no digest",
	)

	// Foreign bytes: the digest names something the guild never
	// signed.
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

	// The honest hash slot attests and routes.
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

	// The declared rung under the same catalog: no digest, no
	// attestation — the floor admitted it, so it routes.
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

// TestAssuranceFloorMovesThePin pins the pin half of the gate (#84,
// #46's shape): a session pinned to a declared home drops the pin
// when the requester's floor excludes the rung — the session moves
// the way a reroute moves it, and a later request under the default
// floor lands on the node again.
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

	// The pin forms on n_b (the only node serving the model).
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

	// A hash-verified node appears, sorting first in the registry.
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

	// The requester's floor refuses the declared home: the pin
	// breaks, the hash-verified node takes the job.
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

	// The pin is gone: the next unrunged request scans from the top
	// and lands on n_a (its rung clears every floor), not on the old
	// home.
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

// TestMixedRungSlotsGateAndRoute pins the per-slot loop's two
// halves (router.go's judge): under a hash floor, the loop gates a
// declared slot and still routes the attested hash slot beside it —
// and when every free slot fails its own claim's proof, the whole
// node gates. (The positive half cannot tell which slot took the
// job — job.start names no slot — but a bug that routed the declared
// slot would still have to survive TestHashRungNeedsAttestedDigest's
// single-slot refusals to reach a 200 here.)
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
	// One slot per model is the wire's rule (#92's review): a model
	// naming a declared slot beside a hash-verified twin would make
	// the billed rung ambiguous, so the duplicate ad is refused at
	// arrival (hub test) and this test routes across models
	// instead. The declared model gates at the hash floor; the
	// attested one routes. An attached engine (the only honest
	// source of a declared slot) carries both.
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
		Tiers: []string{"open"},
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

	// A foreign-digest hash claim gates the same way, alone: every
	// free slot for the model failed its rung's proof, and the
	// client sees the honest model_not_found.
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
		Tiers: []string{"open"},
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

// postChatAssurance sends one client request carrying the
// X-Guild-Assurance-Min header ("" sends none).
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
