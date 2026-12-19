package relay_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #44: the attestation gate — capacity ads carry manifest
// --- digests, and the guildhall routes only what the signed
// --- catalog confirms. Routing-only by design: an unverified slot
// --- never receives a job.start; nothing else about the node
// --- changes.

// TestUnknownDigestGetsNoDispatch pins the gate: a node advertising
// a digest the catalog does not know is not dispatched for that
// model — and its cataloged slot on the same node keeps routing.
// The gate skips the slot, never the node.
func TestUnknownDigestGetsNoDispatch(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	cat := &fakeRates{entries: map[string]fakeEntry{
		// The catalog's word: m-ok's digest is sha256:ok. m-forg is
		// LISTED — the headline fraud, foreign bytes under the signed
		// name. m-empty is listed with an empty digest: the pre-#43
		// beadle's shape, nothing to attest. m-bad is not in the
		// catalog at all. Every refusal path, one advertisement.
		"m-ok": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
		"m-forg": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
		"m-empty": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    100,
			BandDefault:  1e9,
			Catalog:      cat,
		}
	})
	// Every slot states its rung (#110: required everywhere): the
	// hash-verified slots claim the byte guarantee over their digest
	// — the gate the attestation test exists for — and m-empty is
	// the declared shape, listed with nothing hashed.
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseSlots(protocol.NodeStateActive, []protocol.ModelSlot{
		{ID: "m-bad", SlotsFree: 1, Digest: "sha256:lying",
			Assurance: protocol.AssuranceHashVerified}, // unlisted
		{
			ID:        "m-forg",
			SlotsFree: 1,
			Digest:    "sha256:lying",
			Assurance: protocol.AssuranceHashVerified,
		}, // listed, foreign bytes
		{
			ID:        "m-empty",
			SlotsFree: 1,
			Assurance: protocol.AssuranceDeclared,
		}, // listed, nothing hashed
		{ID: "m-ok", SlotsFree: 1, Digest: "sha256:ok",
			Assurance: protocol.AssuranceHashVerified}, // the honest slot
	})
	waitActive(t, h, "n_a")

	// One job-loop reader for both phases: the refused dispatch must
	// not produce a job.start; the cataloged one must.
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	// Every refused shape: no dispatch, the client sees the honest
	// model_not_found — the truth is in the guildhall's log, not the
	// client's error.
	for _, model := range []string{"m-bad", "m-forg"} {
		resp := postChat(t, srv, chatBody(model, "hi", true))
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf(
				"%s: status %d, want 404 model_not_found",
				model,
				resp.StatusCode,
			)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		select {
		case j := <-jobs:
			t.Fatalf("%s was dispatched anyway: job %s", model, j.Job)
		case <-time.After(150 * time.Millisecond):
		}
	}

	// The declared slot routes at its rung (#110): listed, no digest
	// claimed, no bytes attested — the catalog lists it, the default
	// price meters it.
	respEmpty := postChat(t, srv, chatBody("m-empty", "hi", true))
	if respEmpty.StatusCode != 200 {
		t.Fatalf(
			"declared listed model: status %d, want 200",
			respEmpty.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, respEmpty.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	var declaredJob string
	select {
	case j := <-jobs:
		declaredJob = j.Job
	case <-time.After(2 * time.Second):
		t.Fatal("the declared listed model never saw a job.start")
	}

	// The cataloged model on the same node: routes normally.
	resp2 := postChat(t, srv, chatBody("m-ok", "hi", true))
	if resp2.StatusCode != 200 {
		t.Fatalf("cataloged model: status %d, want 200", resp2.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp2.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	var okJob string
	select {
	case job := <-jobs:
		okJob = job.Job
		row := waitMetered(t, led, job.Job)
		want := groatsInOut(row.Prompt, row.Output, 1, 2)
		es := waitEntries(t, led, 2)
		// Two dispatches landed: the declared one (the default rate)
		// and the cataloged one (its manifest price). Entries are
		// journal order; the assertions pick by model.
		byJob := map[string]ledger.Entry{}
		for _, e := range es {
			byJob[e.Job] = e
		}
		wantSpendEntry(
			t, byJob[declaredJob], "dev", "op", declaredJob, "n_a", "m-empty", 1,
		)
		wantSpendEntry(t, byJob[okJob], "dev", "op", okJob, "n_a", "m-ok", want)
	case <-time.After(2 * time.Second):
		t.Fatal("the cataloged model never saw the job.start")
	}
}

// TestRepublishedCatalogRoutesNewDispatches pins the liveness half:
// a catalog that gains the model routes new dispatches for it
// without a reconnect — the gate reads the Book of Rates live at
// dispatch, the same liveness the pricing seam has. (The real path
// is the service's watch reload firing hub.PublishCatalog; the
// fake's set stands in at the same seam.)
func TestRepublishedCatalogRoutesNewDispatches(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	cat := &fakeRates{entries: map[string]fakeEntry{}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    100,
			BandDefault:  1e9,
			Catalog:      cat,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-new", 1, "sha256:new")
	waitActive(t, h, "n_a")

	// Before the republish: the catalog does not know the model, and
	// the slot does not route.
	jobs := serveEvents(n, []string{"first"}, protocol.UsageReport{}, "stop")
	resp := postChat(t, srv, chatBody("m-new", "hi", true))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"pre-republish: status %d, want 404 model_not_found",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case j := <-jobs:
		t.Fatalf("dispatched before the catalog knew the digest: job %s", j.Job)
	case <-time.After(150 * time.Millisecond):
	}

	// The founder publishes the entry — the reload that republishes
	// catalog.update to the node. Same node, same advertisement, no
	// reconnect: the next dispatch routes.
	cat.set(
		"m-new",
		fakeEntry{
			price:   protocol.Price{InPer1k: 3, OutPer1k: 4},
			ceiling: 1e9,
			digest:  "sha256:new",
		},
	)
	resp = postChat(t, srv, chatBody("m-new", "hi", true))
	if resp.StatusCode != 200 {
		t.Fatalf("post-republish: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		want := groatsInOut(row.Prompt, row.Output, 3, 4)
		es := waitEntries(t, led, 1)
		wantSpendEntry(t, es[0], "dev", "op", row.Job, "n_a", "m-new", want)
	case <-time.After(2 * time.Second):
		t.Fatal("the republished catalog never reached dispatch")
	}
}

// TestNoCatalogSkipsTheGate pins the seam boundary: with no Book of
// Rates configured, there is nothing to attest against — every slot
// routes, the pre-catalog world. The digest on the wire is carried
// but unjudged; the gate exists only where a catalog does.
func TestNoCatalogSkipsTheGate(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = identity.NewMap(testTokens)
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    100,
		}
		// Billing.Catalog nil: no Book of Rates.
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-any", 1, "sha256:whatever")
	waitActive(t, h, "n_a")

	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)
	resp := postChat(t, srv, chatBody("m-any", "hi", true))
	if resp.StatusCode != 200 {
		t.Fatalf(
			"status %d, want 200 — the pre-catalog seam still routes",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}
