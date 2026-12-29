package relay_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #45: GET /v1/models — the Book of Rates as an API. Boring
// --- ids (the manifest's, verbatim), labels leaking live state
// --- (nodes hot, queue depth), rank present and stable, cost at
// --- groat face value, and the x-guild-* extras additive only —
// --- the OpenAI tolerance rule, both ways.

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

type openAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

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
	})
}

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

func TestModelsListServesCatalog(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{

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

		if e.XGuildContext != 32768 {
			t.Fatalf(
				"%s: x-guild-context %d, want 32768 — the manifest's",
				e.ID,
				e.XGuildContext,
			)
		}
	}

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

	n2 := dialFakeNode(t, srv, "n_a")
	n2.advertiseQueued(protocol.NodeStateActive, 1, slot)
	waitActive(t, h, "n_a")
	if got := entryOf(t, getModels(t, srv), "m-ok"); got.XGuildNodes != 1 {
		t.Fatalf("%d nodes hot after the reconnect, want 1", got.XGuildNodes)
	}
}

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
	testutil.Poll(t, "node n_a to register", 2*time.Second, func() bool {
		_, ok := h.Get("n_a")
		return ok
	})
	if list := getModels(t, srv); len(list.Data) != 0 {
		t.Fatalf("%d entries with only a paused node, want 0",
			len(list.Data))
	}
}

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

	testutil.Poll(t, "node n_b to register with capacity", 2*time.Second,
		func() bool {
			n, ok := h.Get("n_b")
			return ok && n.Capacity != nil
		})

	ok := entryOf(t, getModels(t, srv), "m-ok")
	if want := "M Ok · 1 node hot · queue 2"; ok.Label != want {
		t.Fatalf(
			"label %q, want %q — paused n_b is not hot and its queue is not the guild's",
			ok.Label,
			want,
		)
	}
}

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
