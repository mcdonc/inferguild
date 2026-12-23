package relay_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #45: GET /v1/models — the Book of Rates as an API. Boring
// --- ids (the manifest's, verbatim), labels leaking live state
// --- (nodes hot, queue depth), rank present and stable, cost at
// --- groat face value, and the x-guild-* extras additive only —
// --- the OpenAI tolerance rule, both ways.

// modelsResp is the full client view of one list response, guild
// extensions included.
type modelsResp struct {
	Object string            `json:"object"`
	Data   []modelsEntryFull `json:"data"`
}

type modelsEntryFull struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
	Label   string `json:"label"`
	Rank    int    `json:"rank"`

	XGuildPriceInPer1k    int64 `json:"x-guild-price-in-per-1k"`
	XGuildPriceOutPer1k   int64 `json:"x-guild-price-out-per-1k"`
	XGuildNodes           int   `json:"x-guild-nodes"`
	XGuildQueueDepth      int   `json:"x-guild-queue-depth"`
	XGuildMaxOutputTokens int   `json:"x-guild-max-output-tokens"`
	XGuildReasoning       bool  `json:"x-guild-reasoning"`
	XGuildContext         int   `json:"x-guild-context"`
}

// openAIModel is the strict standard-client view: only the fields
// the OpenAI contract names. The endpoint's answer must decode
// into it whole — that is the tolerance rule from the client's
// side, pinned.
type openAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// getModels fetches and decodes one /v1/models response.
func getModels(t *testing.T, srv *httptest.Server) modelsResp {
	t.Helper()
	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models: status %d, want 200", resp.StatusCode)
	}
	var list modelsResp
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	return list
}

// advertiseQueued sends one capacity frame with slots and a queue
// depth — the shape the label's live-state reads.
func (n *fakeNode) advertiseQueued(
	state string,
	depth int,
	slots []protocol.ModelSlot,
) {
	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_q",
			TS:   time.Now().UTC(),
		},
		State:  state,
		GPU:    protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Models: slots,
		Queue:  protocol.QueueReport{Depth: depth},
		Tiers:  []string{"open"},
	})
}

// entryOf finds one entry by id in a decoded list.
func entryOf(t *testing.T, list modelsResp, id string) modelsEntryFull {
	t.Helper()
	for _, e := range list.Data {
		if e.ID == id {
			return e
		}
	}
	t.Fatalf("model %q not in the list (%d entries)", id, len(list.Data))
	return modelsEntryFull{}
}

// TestModelsListServesCatalog pins the list shape and field
// contract against a seeded catalog with one honest node serving
// both models: the OpenAI list shape, the manifest ids verbatim in
// curation order, stable ranks, the cost at groat face value —
// and the served set's live state (one node hot, its own queue
// report). The no-nodes posture is TestModelsUnservedAbsent's.
func TestModelsListServesCatalog(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		// fakeRates orders entries by id: m-alpha first, m-beta
		// second — the ranks below follow that curation order.
		"m-alpha": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:alpha",
		},
		"m-beta": {
			price:   protocol.Price{InPer1k: 3, OutPer1k: 30},
			ceiling: 1e9,
			digest:  "sha256:beta",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseQueued(protocol.NodeStateActive, 2, []protocol.ModelSlot{
		{ID: "m-alpha", SlotsFree: 1, Digest: "sha256:alpha",
			Assurance: protocol.AssuranceHashVerified},
		{ID: "m-beta", SlotsFree: 1, Digest: "sha256:beta",
			Assurance: protocol.AssuranceHashVerified},
	})
	waitActive(t, h, "n_a")

	list := getModels(t, srv)
	if list.Object != "list" {
		t.Fatalf("object %q, want list", list.Object)
	}
	if len(list.Data) != 2 {
		t.Fatalf("%d entries, want the catalog's 2", len(list.Data))
	}
	first, second := list.Data[0], list.Data[1]
	if first.ID != "m-alpha" || second.ID != "m-beta" {
		t.Fatalf("ids %q, %q — want the manifest ids verbatim, in order",
			first.ID, second.ID)
	}
	for i, e := range []modelsEntryFull{first, second} {
		if e.Object != "model" {
			t.Fatalf("%s: object %q, want model", e.ID, e.Object)
		}
		if e.Created <= 0 {
			t.Fatalf("%s: created %d, want a unix time", e.ID, e.Created)
		}
		if e.OwnedBy != "inferguild" {
			t.Fatalf("%s: owned_by %q", e.ID, e.OwnedBy)
		}
		if e.Rank != i {
			t.Fatalf(
				"%s: rank %d, want %d — stable curation order",
				e.ID,
				e.Rank,
				i,
			)
		}
		// Cost at groat face value: the manifest price, exactly —
		// no conversion, no fallback to the flag seam.
		want := []protocol.Price{
			{InPer1k: 1, OutPer1k: 2}, {InPer1k: 3, OutPer1k: 30},
		}[i]
		if e.XGuildPriceInPer1k != want.InPer1k ||
			e.XGuildPriceOutPer1k != want.OutPer1k {
			t.Fatalf(
				"%s: price %d/%d, want manifest %d/%d groats",
				e.ID,
				e.XGuildPriceInPer1k,
				e.XGuildPriceOutPer1k,
				want.InPer1k,
				want.OutPer1k,
			)
		}
		if e.XGuildNodes != 1 || e.XGuildQueueDepth != 2 {
			t.Fatalf(
				"%s: live state %d nodes/%d queued, want 1/2 — n_a serves both",
				e.ID,
				e.XGuildNodes,
				e.XGuildQueueDepth,
			)
		}
		// The catalog's context window rides out verbatim (#188):
		// the fake's entries all carry 32768.
		if e.XGuildContext != 32768 {
			t.Fatalf(
				"%s: x-guild-context %d, want 32768 — the manifest's",
				e.ID,
				e.XGuildContext,
			)
		}
	}

	// Rank is stable: a second read ranks the same models the same.
	again := getModels(t, srv)
	for _, e := range again.Data {
		if e.Rank != entryOf(t, list, e.ID).Rank {
			t.Fatalf("%s: rank moved between reads (%d → %d)",
				e.ID, entryOf(t, list, e.ID).Rank, e.Rank)
		}
	}
}

// TestModelsUnservedAbsent pins the served-set rule (#179): a
// catalog entry no connected node advertises is absent — /v1/models
// answers "what can I call right now", not the brochure, and the
// chat 404 stays as the honest backstop for the race. The listed
// entry keeps its catalog curation rank: omission must not
// renumber the survivors, or every connect would churn the order.
func TestModelsUnservedAbsent(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		// fakeRates sorts by id: m-cold is curation index 0,
		// m-served index 1 — the served entry's rank below.
		"m-cold": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:cold",
		},
		"m-served": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:served",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseQueued(protocol.NodeStateActive, 1, []protocol.ModelSlot{
		{ID: "m-served", SlotsFree: 1, Digest: "sha256:served",
			Assurance: protocol.AssuranceHashVerified},
	})
	waitActive(t, h, "n_a")

	list := getModels(t, srv)
	if len(list.Data) != 1 {
		t.Fatalf("%d entries, want 1 — m-cold is unserved and must not list",
			len(list.Data))
	}
	if list.Data[0].ID != "m-served" {
		t.Fatalf("entry %q, want m-served", list.Data[0].ID)
	}
	if list.Data[0].Rank != 1 {
		t.Fatalf("rank %d, want 1 — the catalog curation "+
			"index, kept across the omission",
			list.Data[0].Rank)
	}
}

// TestModelsDisconnectRemovesModels pins the served set's liveness
// (#179): a node disconnect removes its models from the list at the
// next request, and a reconnect restores them. The shrink is
// honesty — clients treat an unlisted model as uncalled.
func TestModelsDisconnectRemovesModels(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-ok": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	slot := []protocol.ModelSlot{
		{ID: "m-ok", SlotsFree: 1, Digest: "sha256:ok",
			Assurance: protocol.AssuranceHashVerified},
	}
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseQueued(protocol.NodeStateActive, 1, slot)
	waitActive(t, h, "n_a")
	if got := entryOf(t, getModels(t, srv), "m-ok"); got.XGuildNodes != 1 {
		t.Fatalf("%d nodes hot, want 1", got.XGuildNodes)
	}

	n.close()
	waitOffline(t, h, "n_a")
	list := getModels(t, srv)
	if len(list.Data) != 0 {
		t.Fatalf("%d entries after the disconnect, want 0 — nothing serves m-ok",
			len(list.Data))
	}

	// A reconnect restores the model: the new dial re-advertises,
	// and the intersection refills.
	n2 := dialFakeNode(t, srv, "n_a")
	n2.advertiseQueued(protocol.NodeStateActive, 1, slot)
	waitActive(t, h, "n_a")
	if got := entryOf(t, getModels(t, srv), "m-ok"); got.XGuildNodes != 1 {
		t.Fatalf("%d nodes hot after the reconnect, want 1", got.XGuildNodes)
	}
}

// TestModelsDeclaredRungServes pins the served set's rung scoping
// (#179 under #44/#84): the digest proof gates only the rung that
// claims hashed bytes. A declared slot names no bytes, so nothing
// is attestable, and the router routes it (TestDeclaredSlotRoutes
// WithoutDigest) — refusing the count here would hide a routable
// model from the list, the mirror image of the lie this issue
// kills. Only a hash-verified slot's digest is judged.
func TestModelsDeclaredRungServes(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-decl": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:decl",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseQueued(protocol.NodeStateActive, 1, []protocol.ModelSlot{
		// Declared rung, digest empty — the wire shape a declared
		// slot carries. A foreign digest reads the same: no bytes
		// are claimed, so none are judged.
		{ID: "m-decl", SlotsFree: 1, Digest: "",
			Assurance: protocol.AssuranceDeclared},
	})
	waitActive(t, h, "n_a")

	decl := entryOf(t, getModels(t, srv), "m-decl")
	if decl.XGuildNodes != 1 {
		t.Fatalf("%d nodes hot, want 1 — the declared slot routes, so it serves",
			decl.XGuildNodes)
	}
}

// TestModelsCatalogNoNodesEmpty pins the steady state between
// catalog and registry: a Book of Rates configured with nothing
// connected is an honest empty list (#179) — the shape, not an
// error — and a lone paused node serves nothing, so it stays
// empty.
func TestModelsCatalogNoNodesEmpty(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-ok": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	list := getModels(t, srv)
	if list.Object != "list" || list.Data == nil || len(list.Data) != 0 {
		t.Fatalf("%+v, want an empty list", list)
	}

	n := dialFakeNode(t, srv, "n_a")
	n.advertiseQueued(protocol.NodeStatePaused, 1, []protocol.ModelSlot{
		{ID: "m-ok", SlotsFree: 1, Digest: "sha256:ok",
			Assurance: protocol.AssuranceHashVerified},
	})
	for i := 0; i < 100; i++ {
		if _, ok := h.Get("n_a"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if list := getModels(t, srv); len(list.Data) != 0 {
		t.Fatalf("%d entries with only a paused node, want 0",
			len(list.Data))
	}
}

// TestModelsLabelLeaksLiveState pins the label's live state: nodes
// hot counts the connected, active nodes whose advertisement
// carries the model under its manifest digest (a slot with a
// foreign digest is as unroutable as it is uncounted, #44 — at the
// hash rung, which is what this slot claims), the
// queue figure sums the hot nodes' own queue reports, and the list
// itself serves the intersection (#179): a node advertising a
// catalog-listed model under a lying digest serves nothing, so its
// model is absent, and a model the catalog does not list never
// appears.
func TestModelsLabelLeaksLiveState(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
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
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	// n_a is honest; n_b carries the honest slot, a foreign-digest
	// slot for a listed model, and a slot for a model the catalog
	// does not list at all.
	n_a := dialFakeNode(t, srv, "n_a")
	n_a.advertiseQueued(protocol.NodeStateActive, 3, []protocol.ModelSlot{
		{
			ID:        "m-ok",
			SlotsFree: 1,
			Digest:    "sha256:ok",
			Assurance: protocol.AssuranceHashVerified,
		},
	})
	n_b := dialFakeNode(t, srv, "n_b")
	n_b.advertiseQueued(protocol.NodeStateActive, 4, []protocol.ModelSlot{
		{
			ID:        "m-ok",
			SlotsFree: 1,
			Digest:    "sha256:ok",
			Assurance: protocol.AssuranceHashVerified,
		},
		{
			ID:        "m-forg",
			SlotsFree: 1,
			Digest:    "sha256:lying",
			Assurance: protocol.AssuranceHashVerified,
		},
		{
			ID:        "m-rogue",
			SlotsFree: 1,
			Digest:    "sha256:lying",
			Assurance: protocol.AssuranceHashVerified,
		},
	})
	waitActive(t, h, "n_a")
	waitActive(t, h, "n_b")

	list := getModels(t, srv)
	if len(list.Data) != 1 {
		t.Fatalf("%d entries, want 1 — m-forg's only slot lies about the "+
			"digest and m-rogue is nobody's to list", len(list.Data))
	}
	ok := entryOf(t, list, "m-ok")
	if want := "M Ok · 2 nodes hot · queue 7"; ok.Label != want {
		t.Fatalf("label %q, want %q", ok.Label, want)
	}
	if ok.XGuildNodes != 2 || ok.XGuildQueueDepth != 7 {
		t.Fatalf("live state %d nodes/%d queued, want 2/7",
			ok.XGuildNodes, ok.XGuildQueueDepth)
	}
}

// TestModelsLabelSingularNode pins the singular phrasing and the
// state filter: a paused node holds the model warm but serves
// nothing, so it is not hot.
func TestModelsLabelSingularNode(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-ok": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:ok",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n_a := dialFakeNode(t, srv, "n_a")
	n_a.advertiseQueued(protocol.NodeStateActive, 2, []protocol.ModelSlot{
		{
			ID:        "m-ok",
			SlotsFree: 1,
			Digest:    "sha256:ok",
			Assurance: protocol.AssuranceHashVerified,
		},
	})
	n_b := dialFakeNode(t, srv, "n_b")
	n_b.advertiseQueued(protocol.NodeStatePaused, 5, []protocol.ModelSlot{
		{
			ID:        "m-ok",
			SlotsFree: 1,
			Digest:    "sha256:ok",
			Assurance: protocol.AssuranceHashVerified,
		},
	})
	waitActive(t, h, "n_a")
	// n_b is paused, deliberately: wait for its ad to land (the
	// state the label must refuse), not for active.
	for i := 0; i < 100; i++ {
		if n, ok := h.Get("n_b"); ok && n.Capacity != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	ok := entryOf(t, getModels(t, srv), "m-ok")
	if want := "M Ok · 1 node hot · queue 2"; ok.Label != want {
		t.Fatalf(
			"label %q, want %q — paused n_b is not hot and its queue is not the guild's",
			ok.Label,
			want,
		)
	}
}

// TestModelsStandardClientTolerance pins the tolerance rule from
// the client's side: the endpoint's answer decodes, whole, into
// the strict OpenAI shape — the x-guild-* and label/rank extras
// are additive only, ignorable by any standard client.
func TestModelsStandardClientTolerance(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-alpha": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:alpha",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseQueued(protocol.NodeStateActive, 2, []protocol.ModelSlot{
		{ID: "m-alpha", SlotsFree: 1, Digest: "sha256:alpha",
			Assurance: protocol.AssuranceHashVerified},
	})
	waitActive(t, h, "n_a")
	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	var strict struct {
		Object string        `json:"object"`
		Data   []openAIModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&strict); err != nil {
		t.Fatalf("a standard client cannot read the list: %v", err)
	}
	if strict.Object != "list" || len(strict.Data) != 1 ||
		strict.Data[0].ID != "m-alpha" || strict.Data[0].Object != "model" ||
		strict.Data[0].Created <= 0 || strict.Data[0].OwnedBy == "" {
		t.Fatalf("strict decode lost the OpenAI contract: %+v", strict)
	}
}

// TestModelsMethodNotAllowed pins the method gate: the endpoint is
// a read, GET only, answered in the OpenAI error shape — with the
// Allow header naming the one method that works.
func TestModelsMethodNotAllowed(t *testing.T) {
	_, srv := startRelay(t, nil)
	resp, err := http.Post(
		srv.URL+"/v1/models",
		"application/json",
		strings.NewReader("{}"),
	)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status %d, want 405", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); allow != http.MethodGet {
		t.Fatalf("Allow %q, want GET", allow)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.Error.Code != "method_not_allowed" ||
		body.Error.Type != "invalid_request_error" {
		t.Fatalf("error %+v, want the OpenAI-shaped method refusal", body.Error)
	}
}

// TestModelsNoCatalogEmpty pins the no-catalog posture: the list
// endpoint still answers — an honest empty list, the pre-catalog
// guildhall's nothing, not an error.
func TestModelsNoCatalogEmpty(t *testing.T) {
	_, srv := startRelay(t, nil)
	list := getModels(t, srv)
	if list.Object != "list" {
		t.Fatalf("object %q, want list", list.Object)
	}
	if list.Data == nil {
		t.Fatal("data is null — an empty list must render as [], not null")
	}
	if len(list.Data) != 0 {
		t.Fatalf(
			"%d entries, want an empty list — no Book of Rates, nothing to publish",
			len(list.Data),
		)
	}
}
