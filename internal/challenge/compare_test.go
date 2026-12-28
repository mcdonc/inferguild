package challenge

import (
	"math"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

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

func TestCanaryComparesNormalized(t *testing.T) {

	res := &protocol.ProbeResult{Probe: "p", Text: "  Gamma.\t"}
	if ok, _ := judgeCanary("gamma.", res); !ok {
		t.Error("case and spacing noise refused a matching canary")
	}
	if ok, _ := judgeCanary("delta", res); ok {
		t.Error("different words passed the canary")
	}
	if ok, reason := judgeCanary("gamma", &protocol.ProbeResult{Probe: "p"}); ok ||
		reason == "" {
		t.Error("an empty capture was not refused honestly")
	}
}

func TestLogprobJudgesNonFiniteDriftClosed(t *testing.T) {

	if ok, _ := judgeLogprobs([]float64{-0.1, -0.1}, gguf,
		resultWithLogprobs(logNaN(), -0.1)); ok {
		t.Error("a NaN logprob passed the band")
	}
	if ok, _ := judgeLogprobs([]float64{-0.1, -0.1}, gguf,
		resultWithLogprobs(logInf(), -0.1)); ok {
		t.Error("an Inf logprob passed the band")
	}
}

func logNaN() float64 { return math.NaN() }
func logInf() float64 { return math.Inf(1) }

func TestLogprobProfileWithinBand(t *testing.T) {
	ok, reason := judgeLogprobs([]float64{-0.31, -0.08, -1.02}, gguf,
		resultWithLogprobs(-0.40, -0.11, -0.95))
	if !ok {
		t.Errorf("a capture inside the gguf band failed: %s", reason)
	}
}

func TestLogprobProfilePastBand(t *testing.T) {

	if ok, _ := judgeLogprobs([]float64{-0.1, -0.1, -0.1}, gguf,
		resultWithLogprobs(-0.1, -0.1, -2.5)); ok {
		t.Error("a per-token breach passed")
	}

	if ok, _ := judgeLogprobs([]float64{-0.1, -0.1}, gguf,
		resultWithLogprobs(-0.6, -0.6)); ok {
		t.Error("a mean-drift breach passed")
	}
}

func TestLogprobProfileCountRatio(t *testing.T) {
	ref := []float64{-0.1, -0.1, -0.1, -0.1}

	if ok, _ := judgeLogprobs(ref, gguf, resultWithLogprobs(-0.1)); ok {
		t.Error("a quarter-length capture passed the ratio floor")
	}
	if ok, _ := judgeLogprobs(ref, gguf, resultWithLogprobs(
		-0.1, -0.1, -0.1, -0.1, -0.1, -0.1, -0.1, -0.1, -0.1)); ok {
		t.Error("a 2.25x capture passed the ratio ceiling")
	}

	if ok, _ := judgeLogprobs(
		ref,
		gguf,
		resultWithLogprobs(-0.1, -0.1, -0.1),
	); !ok {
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

func TestJudgeLogprobsRefusesEmptyInputs(t *testing.T) {
	res := &protocol.ProbeResult{Probe: "p1"}
	ok, why := judgeLogprobs(nil, catalog.Band{}, res)
	if ok || why != "reference carries no profile" {
		t.Fatalf("empty reference = %v, %q", ok, why)
	}
	ok, why = judgeLogprobs([]float64{1, 2}, catalog.Band{
		MinTokenRatio: 0, MaxTokenRatio: 10,
	}, res)
	if ok || why != "nothing to compare" {
		t.Fatalf("empty capture = %v, %q", ok, why)
	}
}

func TestJudgeLogprobsComparesOnlyTheOverlap(t *testing.T) {
	res := &protocol.ProbeResult{
		Probe: "p1",
		Logprobs: []protocol.TokenLogprob{
			{Logprob: 0.5}, {Logprob: 0.5}, {Logprob: 0.5},
		},
	}
	// want shorter than got: the compare judges the overlap.
	ok, why := judgeLogprobs([]float64{0.5}, catalog.Band{
		MinTokenRatio: 0, MaxTokenRatio: 10,
		MaxMeanDelta: 1,
	}, res)
	if !ok || why != "" {
		t.Fatalf("overlap compare = %v, %q; want true", ok, why)
	}
}
