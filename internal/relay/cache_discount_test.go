package relay_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

func TestCacheDiscountLowersTheBill(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}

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

	rep := protocol.UsageReport{PromptTokens: 1000, CachedPromptTokens: 500}
	jobs := serveEvents(n, []string{"hello guild"}, rep)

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
