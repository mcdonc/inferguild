package catalog

import "strings"

// Band is one quant class's tolerance (#92): how far a compliant
// engine's capture may drift from the catalog's reference. The
// numbers are the assembly's initial physics, generous by the
// tier table's rule — the void is for the impossible, not the
// impressive, and a band that refuses honest hardware is worse
// than none. Logprobs are nats (the OpenAI surface's unit).
//
//   - MaxTokenDelta: one compared position's |capture − reference|.
//   - MaxMeanDelta: the mean |Δ| over the compared window.
//   - MinTokenRatio / MaxTokenRatio: the capture's token count over
//     the reference's — generation diverges at temperature 0 across
//     quants and engines, so a fixed count is not the contract; a
//     band around it is.
type Band struct {
	MaxTokenDelta float64
	MaxMeanDelta  float64
	MinTokenRatio float64
	MaxTokenRatio float64
}

// bands is the per-quant-class table (#92). Keys are quant classes,
// not vendor spellings: BandOf maps an entry's quant word to its
// class. The tighter the weights' fidelity, the tighter the band —
// BF16 of the same weights answers nearly identically across
// serving engines, while a q4 GGUF shifts every logprob by its
// quantization noise.
var bands = map[string]Band{
	"bf16": {
		MaxTokenDelta: 0.35,
		MaxMeanDelta:  0.12,
		MinTokenRatio: 0.9,
		MaxTokenRatio: 1.15,
	},
	"iq8r": {
		MaxTokenDelta: 0.60,
		MaxMeanDelta:  0.20,
		MinTokenRatio: 0.7,
		MaxTokenRatio: 1.5,
	},
	// GGUF quants: q2 through q8 and their k-quant siblings — the
	// loosest honest class, quantization noise included by design.
	"gguf": {
		MaxTokenDelta: 1.20,
		MaxMeanDelta:  0.40,
		MinTokenRatio: 0.5,
		MaxTokenRatio: 2.0,
	},
	"iqr-v4": {
		MaxTokenDelta: 0.80,
		MaxMeanDelta:  0.30,
		MinTokenRatio: 0.6,
		MaxTokenRatio: 1.7,
	},
	"exl3-v3": {
		MaxTokenDelta: 0.90,
		MaxMeanDelta:  0.35,
		MinTokenRatio: 0.6,
		MaxTokenRatio: 1.8,
	},
}

// bandOfClass returns the table's row for a quant class name.
func bandOfClass(class string) (Band, bool) {
	b, ok := bands[class]
	return b, ok
}

// quantClass maps a manifest's quant word to its band class: the
// GGUF family by prefix (q4_0, q4_k_m, q8_0, iq2_xxs — the store's
// k-quant spellings), the Radiance and EXL3 classes by their
// versioned names, BF16 by its own. The match is case-insensitive
// on the class word. ok is false for a quant the table does not
// cover: an unmapped quant has no band, and a model without a band
// earns no challenge verdict — the founder fixes the quant word or
// the table grows a row, never a guessed tolerance.
func quantClass(quant string) (string, bool) {
	q := strings.ToLower(strings.TrimSpace(quant))
	switch {
	case q == "bf16" || q == "f16" || q == "fp16":
		return "bf16", true
	case q == "iq8r":
		return "iq8r", true
	case q == "iqr-v4" || q == "iqr_v4":
		return "iqr-v4", true
	case q == "exl3-v3" || q == "exl3_v3":
		return "exl3-v3", true
	// The GGUF family: the q-prefixed quants and the iq1–iq6
	// spelling family (iq1_s, iq4_xs, iq6_k), plus the real iq8
	// gguf spellings by name. Any other iq8 word — "iq8",
	// "iq8_r" — is a typo, not a quant: it fails closed rather
	// than landing in the loosest class.
	case q == "iq8_0" || q == "iq8_1" || q == "iq8_s" || q == "iq8_i":
		return "gguf", true
	case strings.HasPrefix(q, "q"),
		strings.HasPrefix(q, "iq") && !strings.HasPrefix(q, "iq8"):
		return "gguf", true
	}
	return "", false
}

// BandOf returns the tolerance band for a manifest's quant word —
// the table row its quant class pins (#92). ok is false when the
// quant is unmapped: no band, no behavioral verdict.
func BandOf(quant string) (Band, bool) {
	class, ok := quantClass(quant)
	if !ok {
		return Band{}, false
	}
	return bandOfClass(class)
}
