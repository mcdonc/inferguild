package challenge

import (
	"fmt"
	"strings"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// judgeProbe applies #92's behavioral rule to one probe's outcome:
// does the capture match the catalog's answer key within the quant
// class's band? A reference-bearing probe that drifts past the
// band fails the set; the returned reason names the rule that
// refused it (ids and counts for the log, never the capture).
//
// The comparison is positional over logprob values, never over
// token spellings: llama.cpp and vLLM detokenize differently ("·
// alpha" against "alpha"), so the words are engine noise while the
// logprob profile is the model's own voice. Generation divergence
// at temperature 0 is bounded by the band's token ratio, compared
// over the shorter of the two sequences.
func judgeProbe(ref *protocol.ChallengeReference, band catalog.Band, res *protocol.ProbeResult) (bool, string) {
	if ref.Canary != "" {
		return judgeCanary(ref.Canary, band, res)
	}
	return judgeLogprobs(ref.Logprobs, band, res)
}

// judgeCanary compares a canary's completion with its reference:
// byte-for-byte where the class demands exactness, normalized
// otherwise. An empty capture fails either way — an engine that
// answered nothing said nothing.
func judgeCanary(want string, band catalog.Band, res *protocol.ProbeResult) (bool, string) {
	if res.Text == "" {
		return false, "empty canary text"
	}
	got := res.Text
	if !band.CanaryExact {
		got, want = normalize(got), normalize(want)
	}
	if got != want {
		return false, "canary text"
	}
	return true, ""
}

// judgeLogprobs compares a capture's per-token logprobs with the
// reference profile: the token count within the band's ratio, each
// compared position within MaxTokenDelta, the mean |Δ| over the
// window within MaxMeanDelta. nats, positionally, in generation
// order.
func judgeLogprobs(want []float64, band catalog.Band, res *protocol.ProbeResult) (bool, string) {
	if len(want) == 0 {
		return false, "reference carries no profile"
	}
	got := make([]float64, 0, len(res.Logprobs))
	for i := range res.Logprobs {
		got = append(got, res.Logprobs[i].Logprob)
	}
	ratio := float64(len(got)) / float64(len(want))
	if ratio < band.MinTokenRatio || ratio > band.MaxTokenRatio {
		return false, fmt.Sprintf("token count ratio %.2f outside the band", ratio)
	}
	n := len(got)
	if len(want) < n {
		n = len(want)
	}
	if n == 0 {
		return false, "nothing to compare"
	}
	var sum float64
	for i := 0; i < n; i++ {
		d := got[i] - want[i]
		if d < 0 {
			d = -d
		}
		if d > band.MaxTokenDelta {
			return false, fmt.Sprintf("token %d drifted %.2f past the per-token band", i, d)
		}
		sum += d
	}
	if mean := sum / float64(n); mean > band.MaxMeanDelta {
		return false, fmt.Sprintf("mean drift %.2f past the band", mean)
	}
	return true, ""
}

// normalize flattens a canary's text to the words that carry the
// evidence: trimmed, lowercased, whitespace runs collapsed. The
// detokenizer's spacing is engine noise; the words are the claim.
func normalize(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}
