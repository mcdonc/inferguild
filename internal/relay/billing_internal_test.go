package relay

import (
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

// rateCatalog is the Book of Rates stand-in for the pricing unit
// tests: one model, a base price, optional per-rung overrides (#92).
type rateCatalog struct {
	price protocol.Price
	rates map[string]protocol.Price // rung word → override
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
func (c *rateCatalog) AssuranceMin(model string) (string, bool) {
	return "", false
}
func (c *rateCatalog) Entries() []protocol.ModelEntry { return nil }
func (c *rateCatalog) ReasoningMin(model string) (int, bool) {
	return 0, false
}

// TestPriceForServesTheRungsRate pins the per-rung pricing (#92):
// an override bills the rung that earned it; a rung without an
// override, an unknown rung word, and a model off the Book of Rates
// all fall back — to the base price, and to the flag seam.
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
		{"m-q4", protocol.AssuranceHashVerified,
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

// TestWorstIsPerHalf pins the pre-flight's worst case (#92): the
// estimate prices at the maximum of the base and every override,
// taken independently per half — an in-heavy challenge rate and an
// out-heavy hash rate both surface.
func TestWorstIsPerHalf(t *testing.T) {
	b := &Billing{RateDefault: 1, Catalog: &rateCatalog{
		price: protocol.Price{InPer1k: 1, OutPer1k: 2},
		rates: map[string]protocol.Price{
			protocol.AssuranceChallengeVerified: {InPer1k: 5, OutPer1k: 3},
			protocol.AssuranceHashVerified:      {InPer1k: 2, OutPer1k: 9},
		},
	}}
	if got := b.worst("m-q4"); got != (protocol.Price{InPer1k: 5, OutPer1k: 9}) {
		t.Fatalf("worst = %+v, want {5 9}", got)
	}
	// The estimate prices the worst case's out half.
	req := protocol.ChatRequest{MaxTokens: intp(3000)}
	if got := b.estimate("m-q4", req); got != 27 {
		t.Fatalf(
			"estimate = %d, want 27 (3,000 tokens at the worst out-per-K)",
			got,
		)
	}
}

// TestCostAtTheRung pins the post's pricing input: the served
// rung's price, not whatever the base answers — costP at the
// challenge override prices the same counts differently than the
// base does.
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
	if base != 3 { // (1000×1 + 1000×2) / 1000, rounded up once
		t.Fatalf("base cost = %d, want 3", base)
	}
	if rung != 30 { // (1000×10 + 1000×20) / 1000
		t.Fatalf("challenge-rung cost = %d, want 30", rung)
	}
}

func intp(v int) *int { return &v }
