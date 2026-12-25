package relay_test

// #275: the sensitivity tiers — the request-side split the ads
// already carried. The client declares a tier per request in the
// x-guild-sensitivity-tier header (absent: open); local is refused
// at the gateway; trusted narrows the router's candidate universe
// to the nodes whose owner the requester endorses; open routes as
// it always did.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// postChatTier sends one chat request with the sensitivity tier
// header set ("" sends no header — the open shape).
func postChatTier(
	t *testing.T,
	srv *httptest.Server,
	body, tier string,
) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tier != "" {
		req.Header.Set(relay.HeaderSensitivityTier, tier)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST chat: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// tierWorld is the two-node endorsement shape: n_a belongs to bram
// (unendorsed, first in the id order), n_b to dana (endorsed by the
// dev requester). The dev member is the relay's default identity.
type tierWorld struct {
	hub          *hub.Hub
	srv          *httptest.Server
	nA, nB       *fakeNode
	jobsA, jobsB chan *protocol.JobStart
}

// tierFixture brings up the world: ledger with dev's vouch for
// dana, identity bindings for both nodes, both nodes hot on m-q4.
func tierFixture(t *testing.T, withLedger bool) *tierWorld {
	t.Helper()
	var led *ledger.Store
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "bram"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	if err := idm.Bind("n_b", "dana"); err != nil {
		t.Fatalf("bind n_b: %v", err)
	}
	if withLedger {
		led = openTestLedger(t)
		for _, name := range []string{"dana", "bram"} {
			if err := led.EnsureMember(name); err != nil {
				t.Fatalf("EnsureMember(%s): %v", name, err)
			}
		}
		if err := led.RecordEndorsement("dev", "dana"); err != nil {
			t.Fatalf("RecordEndorsement: %v", err)
		}
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
	})
	w := &tierWorld{hub: h, srv: srv}
	w.nA = dialFakeNode(t, srv, "n_a")
	w.nA.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	w.jobsA = serveEvents(w.nA, []string{"hi"}, protocol.UsageReport{}, "stop")
	w.nB = dialFakeNode(t, srv, "n_b")
	w.nB.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_b")
	w.jobsB = serveEvents(w.nB, []string{"hi"}, protocol.UsageReport{}, "stop")
	return w
}

// TestSensitivityTierHeaderValidation pins the header's contract:
// absent reads as open (no 400, no refusal), an unknown word is a
// 400 naming the three, and local is the gateway's honest refusal —
// before any node is picked.
func TestSensitivityTierHeaderValidation(t *testing.T) {
	w := tierFixture(t, true)
	// An unknown word is refused by name.
	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "sealed")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown tier: status %d, want 400", resp.StatusCode)
	}
	msg, typ, code := errorEnvelope(t, resp)
	if typ != "invalid_request_error" || code != "bad_request" {
		t.Fatalf("unknown tier envelope: %s/%s", typ, code)
	}
	if !strings.Contains(msg, "local, trusted, or open") {
		t.Fatalf("unknown tier message does not name the tiers: %q", msg)
	}
	// Local is the local-only mode: the gateway refuses dispatch,
	// and the refusal names the remedy.
	resp = postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "local")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("local tier: status %d, want 400", resp.StatusCode)
	}
	msg, _, code = errorEnvelope(t, resp)
	if code != "local_tier_unsupported" {
		t.Fatalf("local tier code = %q, want local_tier_unsupported", code)
	}
	if !strings.Contains(msg, "never leaves") {
		t.Fatalf("local tier message does not explain the refusal: %q", msg)
	}
	// Neither refusal reached a node.
	noJob(t, w.jobsA, "the local/unknown refusal dispatched to n_a")
	noJob(t, w.jobsB, "the local/unknown refusal dispatched to n_b")
	// Absent reads as open: the request routes (n_a, the id-first
	// unendorsed node — open ignores endorsements).
	resp = postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("absent tier: status %d, want 200", resp.StatusCode)
	}
	select {
	case j := <-w.jobsA:
		if j.Tier != protocol.SensitivityOpen {
			t.Fatalf("job tier = %q, want open", j.Tier)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the open request never reached a node")
	}
}

// TestTrustedTierRoutesToEndorsedOnly pins the gate: a trusted
// request considers only the nodes whose owner the requester
// endorses — n_b (dana), never n_a (bram) — and the job.start
// carries the tier the node is serving.
func TestTrustedTierRoutesToEndorsedOnly(t *testing.T) {
	w := tierFixture(t, true)
	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("trusted: status %d, want 200", resp.StatusCode)
	}
	select {
	case j := <-w.jobsB:
		if j.Tier != protocol.SensitivityTrusted {
			t.Fatalf("job tier = %q, want trusted", j.Tier)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the trusted request never reached the endorsed node")
	}
	noJob(t, w.jobsA, "the trusted request reached the unendorsed node")
}

// TestTrustedTierNoLedgerFindsNoEndorsement pins the ledgerless
// shape: a hall with no ledger holds no vouches, so a trusted
// request finds no endorsed nodes — the honest model_not_found,
// not a silent widening to the whole registry.
func TestTrustedTierNoLedgerFindsNoEndorsement(t *testing.T) {
	w := tierFixture(t, false)
	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("trusted without a ledger: status %d, want 404", resp.StatusCode)
	}
	noJob(t, w.jobsA, "the ledgerless trusted request dispatched to n_a")
	noJob(t, w.jobsB, "the ledgerless trusted request dispatched to n_b")
}

// TestTrustedTierUnboundNodeIsNotEndorsed pins the binding's rule:
// a node with no member is not a candidate for a trusted request —
// there is no owner to have vouched, whatever the endorsement set
// says.
func TestTrustedTierUnboundNodeIsNotEndorsed(t *testing.T) {
	// A world with no bindings: the nodes stay hot, the owners go.
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = identity.NewMap(testTokens) // no Bind: unbound
	})
	nA := dialFakeNode(t, srv, "n_a")
	nA.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	jobsA := serveEvents(nA, []string{"hi"}, protocol.UsageReport{}, "stop")
	resp := postChatTier(t, srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("trusted with unbound nodes: status %d, want 404", resp.StatusCode)
	}
	noJob(t, jobsA, "the trusted request reached an unbound node")
}

// TestTrustedTierFullEndorsedNodeAnswersOverloaded pins the #294 ×
// #275 interaction on the busy side: a trusted request's candidate
// universe is the endorsed nodes only. The endorsed node (n_b) is
// full while the unendorsed node (n_a) holds a free slot — but n_a is
// not a candidate, so its capacity neither routes nor softens the
// answer. An endorsement-unaware classifier would read n_a's free
// slot and call the model policy-gated (404); the classifier honors
// the trust set, sees the endorsed node served-but-full, and answers
// 503 overloaded.
func TestTrustedTierFullEndorsedNodeAnswersOverloaded(t *testing.T) {
	w := tierFixture(t, true)
	// The endorsed node goes full; the unendorsed node keeps its slot.
	w.nB.advertise(protocol.NodeStateActive, "m-q4", 0)
	waitSlots(t, w.hub, "n_b", []protocol.ModelSlot{{
		ID: "m-q4", SlotsFree: 0, Assurance: protocol.AssuranceHashVerified,
	}})

	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf(
			"trusted, endorsed node full: status %d, want 503 overloaded",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "overloaded" || typ != "server_error" {
		t.Fatalf(
			"envelope = %q/%q, want overloaded/server_error", code, typ,
		)
	}
	noJob(t, w.jobsA, "the trusted request reached the unendorsed node")
	noJob(t, w.jobsB, "the trusted request reached the full endorsed node")
}

// TestTrustedTierUnendorsedOnlyAnswersNotFound pins the #294 × #275
// interaction on the absent side: only the unendorsed node (n_a)
// advertises the model, and it is full. An endorsement-unaware
// classifier would read n_a's advertisement and answer 503;
// the trusted request's universe excludes n_a, so the endorsed node
// (n_b) does not serve the model at all. The honest 404
// model_not_found answers — never the 503 that would leak an
// unendorsed node's capacity to a requester who does not trust it.
func TestTrustedTierUnendorsedOnlyAnswersNotFound(t *testing.T) {
	w := tierFixture(t, true)
	// The endorsed node stops serving m-q4; the unendorsed node keeps
	// it, but full.
	w.nB.advertise(protocol.NodeStateActive, "m-other", 1)
	w.nA.advertise(protocol.NodeStateActive, "m-q4", 0)
	waitSlots(t, w.hub, "n_b", []protocol.ModelSlot{{
		ID: "m-other", SlotsFree: 1, Assurance: protocol.AssuranceHashVerified,
	}})
	waitSlots(t, w.hub, "n_a", []protocol.ModelSlot{{
		ID: "m-q4", SlotsFree: 0, Assurance: protocol.AssuranceHashVerified,
	}})

	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"trusted, only unendorsed serving: status %d, want 404",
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
	noJob(t, w.jobsA, "the trusted request reached the unendorsed node")
	noJob(t, w.jobsB, "the trusted request reached the endorsed node")
}

// TestTrustedTierRestartWindowIgnoresUnendorsedMemory pins the #317 ×
// #275 interaction on the leak side: the unendorsed node (n_a) served
// m-q4 and is now offline with a fresh stamp — exactly the shape that
// produces the restart 503 — but it is not in a trusted request's
// universe. The endorsed node (n_b) dropped the model while staying
// active, so its deliberate frame does not count either. The honest
// 404 answers: a trusted requester must not be promised "retry
// shortly" about capacity it does not trust. An endorsement-unaware
// servedRecently would read n_a's offline stamp and leak the 503.
func TestTrustedTierRestartWindowIgnoresUnendorsedMemory(t *testing.T) {
	w := tierFixture(t, true)
	// The endorsed node drops m-q4 but stays active: its frame is a
	// deliberate claim, so it does not count as restarting.
	w.nB.advertise(protocol.NodeStateActive, "m-other", 1)
	waitSlots(t, w.hub, "n_b", []protocol.ModelSlot{{
		ID: "m-other", SlotsFree: 1, Assurance: protocol.AssuranceHashVerified,
	}})
	// The unendorsed node served m-q4 and goes offline, freezing a
	// fresh stamp on it — the leak shape, if endorsements were ignored.
	w.nA.close()
	waitOffline(t, w.hub, "n_a")

	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"trusted, unendorsed memory only: status %d, want 404 — "+
				"the restart window must not leak an unendorsed node",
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
	noJob(t, w.jobsA, "the trusted request reached the unendorsed node")
	noJob(t, w.jobsB, "the trusted request reached the endorsed node")
}

// TestTrustedTierRestartWindowFiresForEndorsedNode pins the positive
// direction of the #317 × #275 interaction: the endorsed node (n_b)
// served m-q4 and is offline within the window, so a trusted request's
// universe contains a node that recently served the model. The answer
// is the retryable 503 — the trust gate narrows the universe, it does
// not blunt the restart window inside it.
func TestTrustedTierRestartWindowFiresForEndorsedNode(t *testing.T) {
	w := tierFixture(t, true)
	// The unendorsed node drops m-q4, so the only fresh memory of it
	// is the endorsed node's.
	w.nA.advertise(protocol.NodeStateActive, "m-other", 1)
	waitSlots(t, w.hub, "n_a", []protocol.ModelSlot{{
		ID: "m-other", SlotsFree: 1, Assurance: protocol.AssuranceHashVerified,
	}})
	// The endorsed node goes offline, freezing a fresh stamp on m-q4.
	w.nB.close()
	waitOffline(t, w.hub, "n_b")

	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf(
			"trusted, endorsed node offline in window: status %d, "+
				"want 503 model_unavailable",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "model_unavailable" || typ != "server_error" {
		t.Fatalf(
			"envelope = %q/%q, want "+
				"model_unavailable/server_error",
			code, typ,
		)
	}
	noJob(t, w.jobsA, "the trusted request reached the unendorsed node")
	noJob(t, w.jobsB, "the trusted request reached the endorsed node")
}

// TestTrustedTierKeepsTheOpenPin pins the pin's survival: the
// trusted gate is the requester's policy, not a property of the
// home — an open request's warm pin survives a trusted detour, and
// the next open request lands home.
func TestTrustedTierKeepsTheOpenPin(t *testing.T) {
	w := tierFixture(t, true)
	// The open request pins n_a (id-first, unendorsed).
	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open: status %d, want 200", resp.StatusCode)
	}
	select {
	case <-w.jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the open request never reached n_a")
	}
	// The trusted request detours to the endorsed node; the pin
	// stays on n_a.
	resp = postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("trusted: status %d, want 200", resp.StatusCode)
	}
	select {
	case <-w.jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the trusted request never reached n_b")
	}
	// The next open request lands back home.
	resp = postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("follow-up open: status %d, want 200", resp.StatusCode)
	}
	select {
	case <-w.jobsA:
	case <-time.After(2 * time.Second):
		t.Fatal("the follow-up open request never landed back on n_a")
	}
	noJob(t, w.jobsB, "the follow-up open request detoured again")
}

// TestOpenTierIgnoresEndorsements pins the unchanged shape: open —
// absent or declared — routes anywhere, endorsements included. The
// id-first node (n_a, bram, unendorsed) takes the job.
func TestOpenTierIgnoresEndorsements(t *testing.T) {
	w := tierFixture(t, true)
	resp := postChatTier(t, w.srv, chatBody("m-q4", "hi", true), "open")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open: status %d, want 200", resp.StatusCode)
	}
	select {
	case j := <-w.jobsA:
		if j.Tier != protocol.SensitivityOpen {
			t.Fatalf("job tier = %q, want open", j.Tier)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the open request never reached n_a")
	}
}

// TestTrustedTierRoutesToTheEndorsedPin pins the pin branch's
// positive half: a trusted request whose pinned node's owner is
// endorsed routes straight to the pin — not to the scan. The scan
// skips the pinned home, so a detour can only land on n_a; landing
// on n_b proves the pin branch admitted the endorsed home.
func TestTrustedTierRoutesToTheEndorsedPin(t *testing.T) {
	led := openTestLedger(t)
	for _, name := range []string{"dana", "bram"} {
		if err := led.EnsureMember(name); err != nil {
			t.Fatalf("EnsureMember(%s): %v", name, err)
		}
	}
	// dev endorses both owners, so the scan's first pick (n_a by id
	// order) is a candidate too — the pin is what decides.
	if err := led.RecordEndorsement("dev", "dana"); err != nil {
		t.Fatalf("RecordEndorsement: %v", err)
	}
	if err := led.RecordEndorsement("dev", "bram"); err != nil {
		t.Fatalf("RecordEndorsement: %v", err)
	}
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "bram"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	if err := idm.Bind("n_b", "dana"); err != nil {
		t.Fatalf("bind n_b: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
	})
	w := &tierWorld{hub: h, srv: srv}
	// Only n_b stands when the pin forms: the open request pins it.
	w.nB = dialFakeNode(t, srv, "n_b")
	w.nB.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_b")
	w.jobsB = serveEvents(w.nB, []string{"hi"}, protocol.UsageReport{}, "stop")
	resp := postChatTier(t, srv, chatBody("m-q4", "hi", true), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open: status %d, want 200", resp.StatusCode)
	}
	select {
	case <-w.jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the open request never reached n_b")
	}
	// n_a joins: endorsed, so a detour to the scan would land on
	// it — the scan skips the pinned home. The pin on n_b is what
	// a trusted request must honor.
	w.nA = dialFakeNode(t, srv, "n_a")
	w.nA.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	w.jobsA = serveEvents(w.nA, []string{"hi"}, protocol.UsageReport{}, "stop")
	resp = postChatTier(t, srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("trusted: status %d, want 200", resp.StatusCode)
	}
	select {
	case <-w.jobsB:
	case <-time.After(2 * time.Second):
		t.Fatal("the trusted request never reached the pinned endorsed node")
	}
	noJob(t, w.jobsA, "the trusted request detoured to the scan's first pick")
}

// TestTrustedTierNoIdentityFailsClosed pins the fail-closed shape:
// with no identity store the node-to-owner bindings are unreadable,
// so no node matches the endorsement set — a trusted request finds
// no endorsed nodes and is answered model-not-found, never widened
// to the registry.
func TestTrustedTierNoIdentityFailsClosed(t *testing.T) {
	led := openTestLedger(t)
	if err := led.EnsureMember("dana"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := led.RecordEndorsement("dev", "dana"); err != nil {
		t.Fatalf("RecordEndorsement: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		// No Identity: the owner bindings are unreadable.
	})
	nB := dialFakeNode(t, srv, "n_b")
	nB.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_b")
	jobsB := serveEvents(nB, []string{"hi"}, protocol.UsageReport{}, "stop")
	resp := postChatTier(t, srv, chatBody("m-q4", "hi", true), "trusted")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("trusted without an identity store: status %d, want 404",
			resp.StatusCode)
	}
	noJob(t, jobsB, "the trusted request reached a node with no readable owner")
}
