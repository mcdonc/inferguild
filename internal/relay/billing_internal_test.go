package relay

import (
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

type rateCatalog struct {
	price protocol.Price
	rates map[string]protocol.Price
}

func (c *rateCatalog) Pricing(model string) (protocol.Price, float64, bool) {
	if model != "m-q4" {
		return protocol.Price{}, 0, false
	}
	return c.price, 1e9, true
}

func (c *rateCatalog) Rate(model, rung string) (protocol.Price, bool) {
	if model != "m-q4" {
		return protocol.Price{}, false
	}
	p, ok := c.rates[rung]
	return p, ok
}

func (c *rateCatalog) Advertised(model, digest string) bool { return false }
func (c *rateCatalog) Floor(model string) (float64, bool)   { return 0, false }
func (c *rateCatalog) Entries() []protocol.ModelEntry       { return nil }

func TestPriceForServesTheRungsRate(t *testing.T) {
	b := &Billing{RateDefault: 7, Catalog: &rateCatalog{
		price: protocol.Price{InPer1k: 1, OutPer1k: 2},
		rates: map[string]protocol.Price{
			protocol.AssuranceChallengeVerified: {InPer1k: 3, OutPer1k: 6},
		},
	}}
	for _, tc := range []struct {
		model, rung string
		want        protocol.Price
	}{
		{"m-q4", protocol.AssuranceDeclared, protocol.Price{InPer1k: 1, OutPer1k: 2}},
		{"m-q4", protocol.AssuranceChallengeVerified,
			protocol.Price{InPer1k: 3, OutPer1k: 6}},
		{"m-q4", protocol.AssuranceLegacyHashVerified,
			protocol.Price{InPer1k: 1, OutPer1k: 2}},
		{"m-q4", "", protocol.Price{InPer1k: 1, OutPer1k: 2}},
		{"m-q4", "whatever", protocol.Price{InPer1k: 1, OutPer1k: 2}},
		{"off-book", protocol.AssuranceChallengeVerified,
			protocol.Price{InPer1k: 7, OutPer1k: 7}},
	} {
		if got := b.priceFor(tc.model, tc.rung); got != tc.want {
			t.Errorf(
				"priceFor(%q, %q) = %+v, want %+v",
				tc.model,
				tc.rung,
				got,
				tc.want,
			)
		}
	}
}

func TestWorstIsPerHalf(t *testing.T) {
	// The challenge rung's override is the only one the worst case
	// reads (#536): the hash rung's per-rung pricing went with the
	// rung, and a map entry under the retired word is simply another
	// key no lookup names.
	b := &Billing{RateDefault: 1, Catalog: &rateCatalog{
		price: protocol.Price{InPer1k: 1, OutPer1k: 2},
		rates: map[string]protocol.Price{
			protocol.AssuranceChallengeVerified: {InPer1k: 5, OutPer1k: 3},
		},
	}}
	if got := b.worst("m-q4"); got != (protocol.Price{InPer1k: 5, OutPer1k: 3}) {
		t.Fatalf("worst = %+v, want {5 3}", got)
	}

	req := protocol.ChatRequest{MaxTokens: intp(3000)}
	if got := b.estimate("m-q4", req); got != 9 {
		t.Fatalf(
			"estimate = %d, want 9 (3,000 tokens at the challenge override's "+
				"out-per-K)",
			got,
		)
	}
}

func TestCostAtTheRung(t *testing.T) {
	b := &Billing{Catalog: &rateCatalog{
		price: protocol.Price{InPer1k: 1, OutPer1k: 2},
		rates: map[string]protocol.Price{
			protocol.AssuranceChallengeVerified: {InPer1k: 10, OutPer1k: 20},
		},
	}}
	base := costP(b.priceFor("m-q4", protocol.AssuranceDeclared), 1000, 1000)
	rung := costP(
		b.priceFor("m-q4", protocol.AssuranceChallengeVerified),
		1000,
		1000,
	)
	if base != 3 {
		t.Fatalf("base cost = %d, want 3", base)
	}
	if rung != 30 {
		t.Fatalf("challenge-rung cost = %d, want 30", rung)
	}
}

func TestDiscountedPrompt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt int64
		rep    *protocol.UsageReport
		want   int64
	}{
		{"nil report leaves the prompt whole", 1000, nil, 1000},
		{"zero cached bills the whole prompt", 1000,
			&protocol.UsageReport{PromptTokens: 1000}, 1000},
		{"node reports no prompt, no split", 1000,
			&protocol.UsageReport{CachedPromptTokens: 500}, 1000},
		{"zero gateway prompt stays zero", 0,
			&protocol.UsageReport{PromptTokens: 1000, CachedPromptTokens: 500}, 0},
		{"half cache halves the prompt", 1000,
			&protocol.UsageReport{PromptTokens: 1000, CachedPromptTokens: 500}, 500},
		{"full cache bills no prompt", 1000,
			&protocol.UsageReport{PromptTokens: 1000, CachedPromptTokens: 1000}, 0},
		{"cache beyond the node prompt reads as all of it", 1000,
			&protocol.UsageReport{PromptTokens: 1000, CachedPromptTokens: 4000}, 0},
		{"the ratio, not the counts, is the split", 1000,
			&protocol.UsageReport{PromptTokens: 2000, CachedPromptTokens: 500}, 750},
		{"truncation errs toward billing more", 1000,
			&protocol.UsageReport{PromptTokens: 3, CachedPromptTokens: 1}, 667},
		{"negative cached is no discount", 1000,
			&protocol.UsageReport{PromptTokens: 1000, CachedPromptTokens: -5}, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := discountedPrompt(tc.prompt, tc.rep); got != tc.want {
				t.Fatalf("discountedPrompt(%d, %+v) = %d, want %d",
					tc.prompt, tc.rep, got, tc.want)
			}
		})
	}
}

func intp(v int) *int { return &v }
