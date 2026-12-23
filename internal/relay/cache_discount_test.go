package relay_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// TestCacheDiscountLowersTheBill pins #257 end to end: a job whose
// engine answered half the prompt from its prefix cache bills the
// discounted prompt, and the metered row keeps the engine's cached
// count beside the node's report. The gateway keeps its own prompt
// total (row.Prompt) and drops the node's measured cache share — half
// of the engine's prompt were cache reads, so half the gateway's
// prompt bills at zero.
func TestCacheDiscountLowersTheBill(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	// The flag seam's single rate lands in both halves; a high rate
	// makes the discount visible at the small prompt counts these
	// tests produce. The floor default is wide so the gate's
	// worst-case estimate — which prices the out half at that same
	// high rate — still fits under the floor's slack.
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  1000,
			FloorDefault: -100000,
			MaxTokens:    2048,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	// The engine reports 1000 prompt tokens, 500 of them served from
	// the prefix cache — a half cache hit.
	rep := protocol.UsageReport{PromptTokens: 1000, CachedPromptTokens: 500}
	jobs := serveEvents(n, []string{"hello guild"}, rep, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		if row.NodeCached == nil ||
			*row.NodeCached != int64(rep.CachedPromptTokens) {
			t.Fatalf(
				"metered row node_cached = %v, want %d",
				row.NodeCached, rep.CachedPromptTokens,
			)
		}
		es := waitEntries(t, led, 1)
		// The gateway drops the node's cache share from its own
		// prompt: 500 of the engine's 1000 were cache reads, so half
		// the gateway's prompt bills at zero.
		cached := int64(rep.CachedPromptTokens)
		nodePrompt := int64(rep.PromptTokens)
		wantFresh := row.Prompt - (row.Prompt*cached)/nodePrompt
		want := (wantFresh*1000 + row.Output*1000 + 999) / 1000
		if es[0].Groats != want {
			t.Fatalf(
				"spend = %d groats, want %d at the cache-discounted prompt",
				es[0].Groats, want,
			)
		}
		// And the discount actually moved the number: undiscounted,
		// the same counts would bill strictly more.
		undiscounted := (row.Prompt*1000 + row.Output*1000 + 999) / 1000
		if want >= undiscounted {
			t.Fatalf(
				"discounted spend %d did not drop below undiscounted %d",
				want, undiscounted,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}
