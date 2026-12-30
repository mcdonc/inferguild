package relay

import (
	"math"
	"testing"

	"github.com/mcdonc/inferguild/internal/hub"
)

// TestWeightOfDefensivePaths pins the weight read's contract
// (#269): a weight in [0,1] is the node's, and anything else —
// absent, negative, NaN, above one — reads neutral. A broken feed
// never earns extra trust: a weight above one would outrank every
// promise-keeping node, and a negative one would bench-block a node
// the tracker has not measured.
func TestWeightOfDefensivePaths(t *testing.T) {
	weights := map[string]float64{
		"good":   0.5,
		"zero":   0,
		"one":    1,
		"neg":    -0.5,
		"nan":    math.NaN(),
		"above":  2,
		"inf":    math.Inf(1),
		"neginf": math.Inf(-1),
	}
	cases := []struct {
		id   string
		want float64
	}{
		{"good", 0.5},
		{"zero", 0},
		{"one", 1},
		{"neg", 1}, // neutral, not a bench block
		{"nan", 1},
		{"above", 1},
		{"inf", 1},
		{"neginf", 1},
		{"absent", 1},
	}
	for _, c := range cases {
		if got := weightOf(weights, c.id); got != c.want {
			t.Errorf("weightOf(%q) = %v, want %v", c.id, got, c.want)
		}
	}

	if got := weightOf(nil, "anything"); got != 1 {
		t.Errorf("weightOf(nil, ...) = %v, want 1", got)
	}
}

// TestOrderCandidatesSinksRoutine pins #276's sink arm in both
// call directions: the routine rejecter ends up behind the steady
// node no matter which one arrives first. The routing tests reach
// only one of the comparator's two routine arms; this covers both.
func TestOrderCandidatesSinksRoutine(t *testing.T) {
	r := &Relay{}
	routine := map[string]bool{"n_routine": true}
	for _, in := range [][]hub.Node{
		{{ID: "n_steady"}, {ID: "n_routine"}},
		{{ID: "n_routine"}, {ID: "n_steady"}},
	} {
		r.orderCandidates(in, "m", routine)
		if in[0].ID != "n_steady" || in[1].ID != "n_routine" {
			t.Fatalf(
				"orderCandidates = [%s %s], want the routine rejecter "+
					"sunk behind the steady node",
				in[0].ID, in[1].ID,
			)
		}
	}
}
