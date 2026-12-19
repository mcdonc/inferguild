package challenge

import (
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// gguf is the loosest honest class — the tests judge against it so
// the numbers mean quantization noise, not round-trip identity.
var gguf, _ = catalog.BandOf("q4_0")

func lp(vals ...float64) []protocol.TokenLogprob {
	out := make([]protocol.TokenLogprob, 0, len(vals))
	for _, v := range vals {
		out = append(out, protocol.TokenLogprob{Token: "x", Logprob: v})
	}
	return out
}

func resultWithLogprobs(vals ...float64) *protocol.ProbeResult {
	return &protocol.ProbeResult{Probe: "p", Logprobs: lp(vals...)}
}

func refLogprobs(vals ...float64) *protocol.ChallengeReference {
	return &protocol.ChallengeReference{Probe: "p", Logprobs: vals}
}

func TestCanaryExactMatch(t *testing.T) {
	band := gguf
	band.CanaryExact = true
	res := &protocol.ProbeResult{Probe: "p", Text: "gamma"}
	if ok, _ := judgeCanary("gamma", band, res); !ok {
		t.Error("an exact match failed the exact band")
	}
	if ok, reason := judgeCanary(" gamma.", band, res); ok {
		t.Errorf("a spacing difference passed an exact band (%s)", reason)
	}
}

func TestCanaryNormalizedMatch(t *testing.T) {
	res := &protocol.ProbeResult{Probe: "p", Text: "  Gamma.\t"}
	if ok, _ := judgeCanary("gamma.", gguf, res); !ok {
		t.Error("case and spacing noise failed the normalized band")
	}
	if ok, _ := judgeCanary("delta", gguf, res); ok {
		t.Error("different words passed the normalized band")
	}
	if ok, reason := judgeCanary("gamma", gguf, &protocol.ProbeResult{Probe: "p"}); ok || reason == "" {
		t.Error("an empty capture was not refused honestly")
	}
}

func TestLogprobProfileWithinBand(t *testing.T) {
	ok, reason := judgeLogprobs([]float64{-0.31, -0.08, -1.02}, gguf,
		resultWithLogprobs(-0.40, -0.11, -0.95))
	if !ok {
		t.Errorf("a capture inside the gguf band failed: %s", reason)
	}
}

func TestLogprobProfilePastBand(t *testing.T) {
	// One position past the per-token delta refuses the capture,
	// whatever the rest looks like.
	if ok, _ := judgeLogprobs([]float64{-0.1, -0.1, -0.1}, gguf,
		resultWithLogprobs(-0.1, -0.1, -2.5)); ok {
		t.Error("a per-token breach passed")
	}
	// Small drift everywhere: each token inside, the mean past it.
	if ok, _ := judgeLogprobs([]float64{-0.1, -0.1}, gguf,
		resultWithLogprobs(-0.6, -0.6)); ok {
		t.Error("a mean-drift breach passed")
	}
}

func TestLogprobProfileCountRatio(t *testing.T) {
	ref := []float64{-0.1, -0.1, -0.1, -0.1}
	// Half the reference's tokens is below the gguf floor (0.5 is
	// inside; 0.25 is out).
	if ok, _ := judgeLogprobs(ref, gguf, resultWithLogprobs(-0.1)); ok {
		t.Error("a quarter-length capture passed the ratio floor")
	}
	if ok, _ := judgeLogprobs(ref, gguf, resultWithLogprobs(
		-0.1, -0.1, -0.1, -0.1, -0.1, -0.1, -0.1, -0.1, -0.1)); ok {
		t.Error("a 2.25x capture passed the ratio ceiling")
	}
	// Within the ratio, the window is the shorter sequence.
	if ok, _ := judgeLogprobs(ref, gguf, resultWithLogprobs(-0.1, -0.1, -0.1)); !ok {
		t.Error("a within-ratio capture failed")
	}
}

func TestNormalizeIsTheWords(t *testing.T) {
	for _, tc := range []struct{ a, b string }{
		{"Gamma.", "gamma."},
		{"  say   gamma ", "say gamma"},
		{"GAMMA", "gamma"},
	} {
		if normalize(tc.a) != normalize(tc.b) {
			t.Errorf("normalize(%q) != normalize(%q)", tc.a, tc.b)
		}
	}
}
