package relay_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// legacyHallCatalog opens the new hall's Book of Rates over a
// files-less founder file (#536): the declared facts and a
// challenge-verified rate override, never a manifest. The override
// gives the base-price pins below their teeth — the stronger rung's
// rate is in the book, and nothing in a legacy ad may reach it. The
// snapshot checks are the hall-side half of "catalog accepted": the
// service loaded the founder's file, signed it, and holds the model
// the legacy ad names.
func legacyHallCatalog(t *testing.T) *catalog.Service {
	t.Helper()
	dir := t.TempDir()
	if _, err := catalog.GenerateKey(
		filepath.Join(dir, "guild.pem"),
	); err != nil {
		t.Fatalf("catalog keygen: %v", err)
	}
	const founder = `{
	  "version": 7,
	  "models": [{
	    "id": "mock-8b-q4",
	    "quant": "q4_0",
	    "context": 8192,
	    "price": {"in_per_1k": 1, "out_per_1k": 2},
	    "tier_min": "t1",
	    "rates": {"challenge": {"in_per_1k": 3, "out_per_1k": 6}}
	  }]
	}`
	p := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(p, []byte(founder), 0o600); err != nil {
		t.Fatal(err)
	}
	svc, err := catalog.Open(catalog.Config{
		Path:    p,
		KeyPath: filepath.Join(dir, "guild.pem"),
	})
	if err != nil {
		t.Fatalf("catalog open: %v", err)
	}
	v, cat, sig := svc.Snapshot()
	if v != 7 || len(cat.Models) != 1 ||
		cat.Models[0].ID != "mock-8b-q4" || sig == "" {
		t.Fatalf(
			"the hall's signed catalog is not the founder's: v%d %d models",
			v, len(cat.Models),
		)
	}
	return svc
}

// startLegacyHall wires the stack a legacy daemon lands against: the
// relay, a ledger, the node binding, and the hall's real signed
// catalog. The model routes only because the catalog lists it (#79's
// membership rule), so a dispatch below is also the catalog's
// acceptance answering on the routing path.
func startLegacyHall(
	t *testing.T,
) (*hub.Hub, *httptest.Server, *ledger.Store) {
	t.Helper()
	led := openTestLedger(t)
	ctx := context.Background()
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			Catalog:      legacyHallCatalog(t),
			FloorDefault: -100,
			MaxTokens:    2048,
		}
	})
	return h, srv, led
}

// writeRaw sends bytes to the hub untouched — no struct decode and
// re-encode in the way. The legacy frames below inject fields the
// modern struct no longer holds, so the wire must carry them and the
// receiver's decode must do the ignoring.
func (n *fakeNode) writeRaw(b []byte) {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := n.conn.Write(ctx, websocket.MessageText, b); err != nil {
		n.t.Fatalf("node %s raw write: %v", n.nodeID, err)
	}
}

// advertiseLegacy sends the capacity frame an old daemon sends: the
// retired hash-verified word and a digest beside the model, injected
// into the raw JSON. The new ModelSlot has no digest field, so only
// the ignore-unknown-fields rule stands between this frame and a
// refusal — the pin fails if a decode ever rejects the shape.
func (n *fakeNode) advertiseLegacy(model string, slots int, digest string) {
	n.t.Helper()
	b, err := protocol.Marshal(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_legacy",
			TS:   time.Now().UTC(),
		},
		State: protocol.NodeStateActive,
		GPU:   protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Models: []protocol.ModelSlot{{
			ID: model, SlotsFree: slots,
			Assurance: protocol.AssuranceLegacyHashVerified,
		}},
		Queue: protocol.QueueReport{},
	})
	if err != nil {
		n.t.Fatalf("marshal legacy capacity: %v", err)
	}
	var frame map[string]any
	if err := json.Unmarshal(b, &frame); err != nil {
		n.t.Fatalf("re-read capacity frame: %v", err)
	}
	models, ok := frame["models"].([]any)
	if !ok || len(models) != 1 {
		n.t.Fatalf("capacity frame lost its model slot: %s", b)
	}
	slot, ok := models[0].(map[string]any)
	if !ok {
		n.t.Fatalf("capacity frame's model slot is not an object: %s", b)
	}
	slot["digest"] = digest
	b, err = json.Marshal(frame)
	if err != nil {
		n.t.Fatal(err)
	}
	n.writeRaw(b)
}

// routeAndBill runs one chat end to end and returns the journal's
// spend entry beside the job's metered row: the request routes, the
// node answers, the metered row lands, and the entry posts.
func routeAndBill(
	t *testing.T,
	srv *httptest.Server,
	n *fakeNode,
	led *ledger.Store,
	model string,
) (ledger.Entry, *ledger.Metered) {
	t.Helper()
	jobs := serveEvents(n, []string{"hello guild"}, protocol.UsageReport{})
	resp := postChat(t, srv, chatBody(model, strings.Repeat("word ", 800), false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dispatch: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain: %v", err)
	}
	job := <-jobs
	row := waitMetered(t, led, job.Job)
	return waitEntries(t, led, 1)[0], row
}

// assertBasePrice pins the pricing half of the serving claim: the
// spend must price the entry's base rate. The catalog carries a
// challenge override ({3,6} against base {1,2}), so the guard
// demands a payload the two rates cannot round onto one groat — at
// this test's original 8-prompt/3-output magnitude both rates
// billed 1 groat and the pin passed through the exact regression it
// exists to catch.

// TestLegacyDaemonServesOnNewHall pins the transition's serving half
// (#536, #542): an old daemon's advertisement — the retired
// hash-verified word and a digest, on the raw wire — lands on a new
// hall with no refusal and no delist. The hub degrades the word to
// declared in place (the registry's slot reads declared), the digest
// is dropped at decode, the hall's files-less catalog prices the
// model, the job routes, and the spend posts at the entry's base
// price — the challenge override sits in the book and must serve only
// the minted rung, never a rung the ad never earned.
func TestLegacyDaemonServesOnNewHall(t *testing.T) {
	h, srv, led := startLegacyHall(t)
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseLegacy(
		"mock-8b-q4", 2, "sha256:"+strings.Repeat("9f2c", 16),
	)
	waitSlots(t, h, "n_a", []protocol.ModelSlot{{
		ID: "mock-8b-q4",
		// The hub rewrote the legacy word in place: the registry
		// stores declared, and every consumer downstream reads it.
		Assurance: protocol.AssuranceDeclared,
		SlotsFree: 2,
	}})
	node, ok := h.Get("n_a")
	if !ok || !node.Connected {
		t.Fatal("the session died on a legacy ad")
	}

	e, row := routeAndBill(t, srv, n, led, "mock-8b-q4")
	if e.Kind != "spend" || e.Debit != "dev" || e.Credit != "op" {
		t.Fatalf("entry = %+v, want the dev→op spend", e)
	}
	wantBase, wantOverride := baseAndOverride(t, row)
	if e.Groats != wantBase {
		t.Fatalf(
			"legacy spend = %d groats, want %d at the base price (the "+
				"override's rate bills %d) — the override must not serve "+
				"a degraded rung",
			e.Groats, wantBase, wantOverride,
		)
	}
	if node, ok := h.Get("n_a"); !ok || !node.Connected {
		t.Fatal("the session died mid-job on a legacy ad")
	}
}

// TestAbsentAssuranceServesTheSame pins the wire's other legacy shape
// (#536, #542): an ad whose slot omits assurance entirely — the
// pre-#79 frame, which the N−1 rule read as the retired hash rung —
// routes and bills exactly like the degraded word: stored declared,
// dispatched, spend at the base price.
func TestAbsentAssuranceServesTheSame(t *testing.T) {
	h, srv, led := startLegacyHall(t)
	n := dialFakeNode(t, srv, "n_a")
	b, err := protocol.Marshal(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_legacy",
			TS:   time.Now().UTC(),
		},
		State: protocol.NodeStateActive,
		GPU:   protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Models: []protocol.ModelSlot{{
			ID: "mock-8b-q4", SlotsFree: 2,
		}},
		Queue: protocol.QueueReport{},
	})
	if err != nil {
		n.t.Fatalf("marshal absent-assurance capacity: %v", err)
	}
	if strings.Contains(string(b), `"assurance"`) {
		t.Fatalf("the absent slot leaked an assurance word: %s", b)
	}
	n.writeRaw(b)
	waitSlots(t, h, "n_a", []protocol.ModelSlot{{
		ID:        "mock-8b-q4",
		Assurance: protocol.AssuranceDeclared,
		SlotsFree: 2,
	}})

	e, row := routeAndBill(t, srv, n, led, "mock-8b-q4")
	wantBase, _ := baseAndOverride(t, row)
	if e.Groats != wantBase {
		t.Fatalf(
			"absent-assurance spend = %d groats, want %d at the base price",
			e.Groats, wantBase,
		)
	}
}

// baseAndOverride prices the job's metered row at the entry's two
// rates: the base {1,2} the founder's file carries, and the challenge
// override {3,6} beside it. The two must resolve to different groats
// for the pins above to mean anything — a payload too small to price
// apart fails the test rather than passing vacuously.
func baseAndOverride(t *testing.T, row *ledger.Metered) (base, override int64) {
	t.Helper()
	base = (row.Prompt*1 + row.Output*2 + 999) / 1000
	override = (row.Prompt*3 + row.Output*6 + 999) / 1000
	if base == override {
		t.Fatalf(
			"prompt %d, output %d: the base and override rates round to the "+
				"same groat — the payload cannot price the rungs apart",
			row.Prompt, row.Output,
		)
	}
	return base, override
}
