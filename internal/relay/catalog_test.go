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
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

type fakeEntry struct {
	price   protocol.Price
	ceiling float64

	floor float64

	hasFloor bool

	digest string

	rates *protocol.EntryRates

	assurMin string

	reasoning bool
	maxOutput int
}

type fakeRates struct {
	mu      sync.Mutex
	entries map[string]fakeEntry
}

func (f *fakeRates) Pricing(model string) (protocol.Price, float64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok {
		return protocol.Price{}, 0, false
	}
	return e.price, e.ceiling, true
}

func (f *fakeRates) Rate(model, rung string) (protocol.Price, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok {
		return protocol.Price{}, false
	}
	return e.rates.Override(rung)
}

func (f *fakeRates) Advertised(model, digest string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok || e.digest == "" {
		return false
	}
	return e.digest == digest
}

func (f *fakeRates) Floor(model string) (float64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok || !e.hasFloor {
		return 0, false
	}
	return e.floor, true
}

func (f *fakeRates) AssuranceMin(model string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[model]
	if !ok || e.assurMin == "" {
		return "", false
	}
	return e.assurMin, true
}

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
			Reasoning:       e.reasoning,
			MaxOutputTokens: e.maxOutput,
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

func (f *fakeRates) set(model string, e fakeEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries[model] = e
}

func groatsInOut(prompt, output, in, out int64) int64 {
	if prompt <= 0 && output <= 0 {
		return 0
	}
	return (prompt*in + output*out + 999) / 1000
}

func TestManifestPriceBillsInOut(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	cat := &fakeRates{entries: map[string]fakeEntry{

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
		if es[0].Voided {
			t.Fatal("the entry voided the credit — #336 posts it as earned")
		}
		if bal, err := led.Balance("op"); err != nil || bal != want {
			t.Fatalf(
				"op earned %d (err %v), want %d — the credit posts as earned",
				bal,
				err,
				want,
			)
		}
		ev := waitMemberEvent(t, led, "op", ledger.EventPlausibility)
		if !strings.Contains(ev.Detail, "m-man") {
			t.Fatalf("plausibility event detail %q does not name the model", ev.Detail)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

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

	resp := postChat(t, srv, body)
	if resp.StatusCode != 200 {
		t.Fatalf("first job: status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	first := recvJob(t, jobs)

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
