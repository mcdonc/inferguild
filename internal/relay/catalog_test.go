package relay_test

import (
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #42: the manifest half of the billing seam — a model's
// --- price and band flow from its catalog entry; the flags serve
// --- the models the catalog does not list.

// fakeEntry is one model's fake manifest.
type fakeEntry struct {
	price   protocol.Price
	ceiling float64
	// the tier floor the admission gate reads (#62); meaningful only with hasFloor
	floor float64
	// false: the entry names no tier floor — the gate judges nothing
	hasFloor bool
	// the manifest digest the entry attests (#44); empty: no entry shape
	digest string
	// the per-rung overrides (#92); nil: base price everywhere
	rates *protocol.EntryRates
	// the entry's minimum routing rung (#118); empty: none
	assurMin string
	// the entry's reasoning budget hint (#114); 0: none
	reasoningMin int
}

// fakeRates implements relay.Catalog: per-model manifest prices,
// ceilings, and digests — the shape the real catalog service
// answers with. Set replaces an entry under the same lock Pricing
// reads — the repricing and liveness tests drive it mid-suite, the
// way the real service's watch reloads behind the founder's edit.
type fakeRates struct {
	mu      sync.Mutex
	entries map[string]fakeEntry
}

// Pricing implements relay.Catalog.
func (f *fakeRates) Pricing(model string) (protocol.Price, float64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok {
		return protocol.Price{}, 0, false
	}
	return e.price, e.ceiling, true
}

// Rate implements relay.Catalog's per-rung pricing half (#92).
func (f *fakeRates) Rate(model, rung string) (protocol.Price, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok {
		return protocol.Price{}, false
	}
	return e.rates.Override(rung)
}

// Advertised implements relay.Catalog's attestation half (#44): the
// advertised digest must be the entry's.
func (f *fakeRates) Advertised(model, digest string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok || e.digest == "" {
		return false
	}
	return e.digest == digest
}

// Floor implements relay.Catalog's tier-floor half (#62).
func (f *fakeRates) Floor(model string) (float64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok || !e.hasFloor {
		return 0, false
	}
	return e.floor, true
}

// AssuranceMin implements relay.Catalog's entry-minimum half
// (#118): the entry's rung word, absent when the entry requires
// nothing.
func (f *fakeRates) AssuranceMin(model string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok || e.assurMin == "" {
		return "", false
	}
	return e.assurMin, true
}

// ReasoningMin implements relay.Catalog's reasoning-budget half
// (#114): the entry's hint, absent when it names none.
func (f *fakeRates) ReasoningMin(model string) (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok || e.reasoningMin <= 0 {
		return 0, false
	}
	return e.reasoningMin, true
}

// Entries implements relay.Catalog's list half (#45): the fake's
// models in a fixed order — map iteration would randomize it, and
// the rank tests pin order.
func (f *fakeRates) Entries() []protocol.ModelEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, 0, len(f.entries))
	for id := range f.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]protocol.ModelEntry, 0, len(ids))
	for _, id := range ids {
		e := f.entries[id]
		out = append(out, protocol.ModelEntry{
			ID: id, Quant: "q4", Context: 32768,
			Price: e.price, TierMin: "t3",
			ReasoningMinTokens: e.reasoningMin,
			Files: []protocol.ModelFile{
				{
					Name:   "model.gguf",
					SHA256: strings.Repeat("ab", 32),
					Bytes:  1,
					URL:    "https://weights",
				},
			},
		})
	}
	return out
}

// set replaces one model's entry.
func (f *fakeRates) set(model string, e fakeEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries[model] = e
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
		"m-man": {
			price:   protocol.Price{InPer1k: 600, OutPer1k: 300},
			ceiling: 1e9,
			digest:  "sha256:man",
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
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-man", 1, "sha256:man")
	waitActive(t, h, "n_a")

	body := chatBody("m-man", "hi", true)
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)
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
			t.Fatalf(
				"op balance %d (err %v), want %d — the manifest's halves bill both legs",
				bal,
				err,
				want,
			)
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
		"m-man": {
			price:   protocol.Price{InPer1k: 250, OutPer1k: 250},
			ceiling: 1e-6,
			digest:  "sha256:band",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		// BandDefault is the loose flag; the entry's tight tier
		// band must win for a listed model.
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			BandDefault:  1e9,
			Catalog:      cat,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-man", 1, "sha256:band")
	waitActive(t, h, "n_a")

	body := chatBody("m-man", "hi", true)
	jobs := serveEvents(
		n,
		[]string{"hello", " guild"},
		protocol.UsageReport{},
		"stop",
	)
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
			t.Fatal(
				"the row does not carry the sharpened verdict — the entry's tier band " +
					"is the ceiling",
			)
		}
		es := waitEntries(t, led, 1)
		want := groatsInOut(row.Prompt, row.Output, 250, 250)
		wantSpendEntry(t, es[0], "dev", "op", row.Job, "n_a", "m-man", want)
		if !es[0].Voided {
			t.Fatal("the entry does not carry the voided credit")
		}
		if bal, err := led.Balance("op"); err != nil || bal != 0 {
			t.Fatalf(
				"op earned %d (err %v), want 0 — faster than the tier band earns nothing",
				bal,
				err,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestUncatalogedModelIsUnroutableAndListedRoutes pins #44's gate
// against the flag seam it retires: with a catalog set, a model the
// catalog does not list is not routed at all — there is no digest
// to attest — while a listed model on the same node keeps routing.
// (The flags still serve the no-catalog configuration entirely;
// that seam is #34/#36's own tests.)
func TestUncatalogedModelIsUnroutableAndListedRoutes(t *testing.T) {
	led := openTestLedger(t)
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-man": {
			price:   protocol.Price{InPer1k: 999, OutPer1k: 999},
			ceiling: 999,
			digest:  "sha256:man",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = identity.NewMap(testTokens)
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    100,
			BandDefault:  1e9,
			Catalog:      cat,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	// One node, two slots: the cataloged model and one the catalog
	// has never heard of.
	n.advertiseSlots(protocol.NodeStateActive, []protocol.ModelSlot{
		{ID: "m-q4", SlotsFree: 1, Assurance: protocol.AssuranceDeclared},
		{
			ID:        "m-man",
			SlotsFree: 1,
			Digest:    "sha256:man",
			Assurance: protocol.AssuranceHashVerified,
		},
	})
	waitActive(t, h, "n_a")

	// The uncataloged model: unroutable — no digest to attest, the
	// guild does not have what the client asked for. One job-loop
	// reader serves both phases: the 404 must not have produced a
	// job.start, the listed dispatch's must.
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)
	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"uncataloged model: status %d, want 404 model_not_found",
			resp.StatusCode,
		)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	select {
	case j := <-jobs:
		t.Fatalf("the uncataloged model was dispatched anyway: job %s", j.Job)
	case <-time.After(150 * time.Millisecond):
	}

	// The listed model on the same node: routes, and bills at its
	// manifest price — the gate skips the slot, never the node.
	resp = postChat(t, srv, chatBody("m-man", "hi", true))
	if resp.StatusCode != 200 {
		t.Fatalf("listed model: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		es := waitEntries(t, led, 1)
		want := groatsInOut(row.Prompt, row.Output, 999, 999)
		wantSpendEntry(t, es[0], "dev", "dev", row.Job, "n_a", "m-man", want)
	case <-time.After(2 * time.Second):
		t.Fatal("the listed model never saw the job.start")
	}
}

// TestReloadRepricesWithoutRestart pins the headline seam claim: a
// catalog entry's price is read live at request time — change the
// entry and the next job bills the new number, no relay rebuild.
// (The real path is the service's watch reload; the fake's set
// stands in for it at the same seam.)
func TestReloadRepricesWithoutRestart(t *testing.T) {
	led := openTestLedger(t)
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-man": {
			price:   protocol.Price{InPer1k: 100, OutPer1k: 100},
			ceiling: 1e9,
			digest:  "sha256:reload",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -1000000,
			MaxTokens:    100,
			BandDefault:  1e9,
			Catalog:      cat,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-man", 1, "sha256:reload")
	waitActive(t, h, "n_a")

	body := chatBody("m-man", "hi", true)
	jobs := make(chan *protocol.JobStart, 4)
	go func() {
		want := 2
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			job, ok := m.(*protocol.JobStart)
			if !ok {
				continue
			}
			jobs <- job
			n.send(&protocol.StreamDelta{Job: job.Job, Text: "hello guild"})
			n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
			want--
			if want == 0 {
				return
			}
		}
	}()

	// First job at 100/100.
	resp := postChat(t, srv, body)
	if resp.StatusCode != 200 {
		t.Fatalf("first job: status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	first := recvJob(t, jobs)

	// The founder's change — same relay, same node, new price.
	cat.set(
		"m-man",
		fakeEntry{
			price:   protocol.Price{InPer1k: 300, OutPer1k: 300},
			ceiling: 1e9,
			digest:  "sha256:reload",
		},
	)

	resp = postChat(t, srv, body)
	if resp.StatusCode != 200 {
		t.Fatalf("second job: status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	second := recvJob(t, jobs)

	// The first row billed the old price, the second the new — and
	// the numbers differ, which is the point.
	es := waitEntries(t, led, 2)
	row1 := waitMetered(t, led, first.Job)
	want1 := groatsInOut(row1.Prompt, row1.Output, 100, 100)
	row2 := waitMetered(t, led, second.Job)
	want2 := groatsInOut(row2.Prompt, row2.Output, 300, 300)
	if want1 == want2 {
		t.Fatalf("the two prices coincide (%d) — pick rates that differ", want1)
	}
	if es[0].Groats != want1 || es[1].Groats != want2 {
		t.Fatalf(
			"groats = %d then %d, want %d then %d — the reload repriced the seam",
			es[0].Groats,
			es[1].Groats,
			want1,
			want2,
		)
	}
}

// recvJob reads one dispatched job with the package's standard
// timeout — a regression that prevents job.start fails here with a
// message instead of hanging the suite.
func recvJob(t *testing.T, jobs <-chan *protocol.JobStart) *protocol.JobStart {
	t.Helper()
	select {
	case j := <-jobs:
		return j
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
		return nil
	}
}
