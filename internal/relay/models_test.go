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

	XGuildPriceInPer1k       int64 `json:"x-guild-price-in-per-1k"`
	XGuildPriceOutPer1k      int64 `json:"x-guild-price-out-per-1k"`
	XGuildNodes              int   `json:"x-guild-nodes"`
	XGuildQueueDepth         int   `json:"x-guild-queue-depth"`
	XGuildReasoningMinTokens int   `json:"x-guild-reasoning-min-tokens"`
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

// TestModelsListServesCatalog pins the list against a seeded
// catalog and no nodes: the OpenAI list shape, the manifest ids
// verbatim in curation order, stable ranks, the cost at groat face
// value — and every cataloged model listed even with zero hot
// nodes (the picker shows what the guild offers; dispatching to an
// empty registry is the router's 404, not the list's business).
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
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})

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
		if e.XGuildNodes != 0 || e.XGuildQueueDepth != 0 {
			t.Fatalf(
				"%s: live state %d nodes/%d queued, want zero — nothing is connected",
				e.ID,
				e.XGuildNodes,
				e.XGuildQueueDepth,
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

// TestModelsLabelLeaksLiveState pins the label's live state: nodes
// hot counts the connected, active nodes whose advertisement
// carries the model under its manifest digest (a slot with a
// foreign digest is as unroutable as it is uncounted, #44), the
// queue figure sums the hot nodes' own queue reports, and the list
// itself serves the catalog — a node advertising a model the
// catalog does not list never appears.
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
	if len(list.Data) != 2 {
		t.Fatalf(
			"%d entries, want the catalog's 2 — m-rogue is nobody's to list",
			len(list.Data),
		)
	}
	ok := entryOf(t, list, "m-ok")
	if want := "M Ok · 2 nodes hot · queue 7"; ok.Label != want {
		t.Fatalf("label %q, want %q", ok.Label, want)
	}
	if ok.XGuildNodes != 2 || ok.XGuildQueueDepth != 7 {
		t.Fatalf("live state %d nodes/%d queued, want 2/7",
			ok.XGuildNodes, ok.XGuildQueueDepth)
	}
	// The foreign-digest slot counts for nothing: m-forg lists
	// (the catalog names it) but with the cold truth.
	forg := entryOf(t, list, "m-forg")
	if want := "M Forg · 0 nodes hot · queue 0"; forg.Label != want {
		t.Fatalf("label %q, want %q", forg.Label, want)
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
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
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
