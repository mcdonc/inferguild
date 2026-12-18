package relay_test

import (
	"io"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #42: the manifest half of the billing seam — a model's
// --- price and band flow from its catalog entry; the flags serve
// --- the models the catalog does not list.

// fakeRates implements relay.Catalog: per-model manifest prices and
// ceilings, the shape the real catalog service answers with.
type fakeRates struct {
	entries map[string]fakeEntry
}

// fakeEntry is one model's fake manifest pricing.
type fakeEntry struct {
	price   protocol.Price
	ceiling float64
}

// Pricing implements relay.Catalog.
func (f *fakeRates) Pricing(model string) (protocol.Price, float64, bool) {
	e, ok := f.entries[model]
	if !ok {
		return protocol.Price{}, 0, false
	}
	return e.price, e.ceiling, true
}

// groatsInOut restates the in/out posting rule where it is pinned:
// prompt × in-per-K + output × out-per-K, rounded up once.
func groatsInOut(prompt, output, in, out int64) int64 {
	if prompt <= 0 && output <= 0 {
		return 0
	}
	return (prompt*in + output*out + 999) / 1000
}

// TestManifestPriceBillsInOut pins the manifest's price halves: a
// model with a catalog entry bills the prompt at in-per-K and the
// output at out-per-K — the entry's numbers, not the flags'.
func TestManifestPriceBillsInOut(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	cat := &fakeRates{entries: map[string]fakeEntry{
		// Rates that would bill very differently if the halves
		// were crossed or the flags answered instead.
		"m-man": {price: protocol.Price{InPer1k: 600, OutPer1k: 300}, ceiling: 1e9},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{RateDefault: 1, FloorDefault: -100, MaxTokens: 100,
			BandDefault: 1e9, Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-man", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-man", "hi", true)
	jobs := serveEvents(n, []string{"hello guild"}, protocol.UsageReport{}, "stop")
	resp := postChat(t, srv, body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		wantPrompt, wantOutput := wantCounts(t, body, "hello guild")
		want := groatsInOut(wantPrompt, wantOutput, 600, 300)
		es := waitEntries(t, led, 1)
		wantSpendEntry(t, es[0], "dev", "op", row.Job, "n_a", "m-man", want)
		if bal, err := led.Balance("dev"); err != nil || bal != -want {
			t.Fatalf("dev balance %d (err %v), want −%d", bal, err, want)
		}
		if bal, err := led.Balance("op"); err != nil || bal != want {
			t.Fatalf("op balance %d (err %v), want %d — the manifest's halves bill both legs", bal, err, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestManifestBandIsTheCeiling pins the tier half: a model with a
// catalog entry is judged at its entry's ceiling, and an answer
// faster than the band voids its credit — the flag default the same
// entry overrides.
func TestManifestBandIsTheCeiling(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-man": {price: protocol.Price{InPer1k: 250, OutPer1k: 250}, ceiling: 1e-6},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		// BandDefault is the loose flag; the entry's tight tier
		// band must win for a listed model.
		cfg.Billing = &relay.Billing{RateDefault: 250, FloorDefault: -100, MaxTokens: 12,
			BandDefault: 1e9, Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-man", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-man", "hi", true)
	jobs := serveEvents(n, []string{"hello", " guild"}, protocol.UsageReport{}, "stop")
	resp := postChat(t, srv, body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		if !row.Sharpened {
			t.Fatal("the row does not carry the sharpened verdict — the entry's tier band is the ceiling")
		}
		es := waitEntries(t, led, 1)
		want := groatsInOut(row.Prompt, row.Output, 250, 250)
		wantSpendEntry(t, es[0], "dev", "op", row.Job, "n_a", "m-man", want)
		if !es[0].Voided {
			t.Fatal("the entry does not carry the voided credit")
		}
		if bal, err := led.Balance("op"); err != nil || bal != 0 {
			t.Fatalf("op earned %d (err %v), want 0 — faster than the tier band earns nothing", bal, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestUnlistedModelFallsBackToFlags pins the seam's retirement
// boundary: with a catalog set, a model the catalog does not list
// is priced and banded by the flags — the catalog and the flags
// coexist per model.
func TestUnlistedModelFallsBackToFlags(t *testing.T) {
	led := openTestLedger(t)
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-man": {price: protocol.Price{InPer1k: 999, OutPer1k: 999}, ceiling: 999},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{RateDefault: 250, FloorDefault: -100, MaxTokens: 100,
			BandDefault: 1e9, Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1) // not in the catalog
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	jobs := serveEvents(n, []string{"hello guild"}, protocol.UsageReport{}, "stop")
	resp := postChat(t, srv, body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		if row.Sharpened {
			t.Fatal("an unlisted model was judged at a catalog band it has no entry for")
		}
		es := waitEntries(t, led, 1)
		want := groatsFor(row.Prompt+row.Output, 250)
		wantSpendEntry(t, es[0], "dev", "dev", row.Job, "n_a", "m-q4", want)
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}
