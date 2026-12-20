package main

// The proposal lane's config translation (#119): only the
// container-shaped models become lanes, and the engine family a
// draft names is the identity's own.

import (
	"testing"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
)

// TestProposalLanes pins the engine config → proposal lane map: a
// model needs container and path to be proposable (no
// declared-only, weights-less proposals), and the claimed serving
// facts ride along.
func TestProposalLanes(t *testing.T) {
	f := engineFile{
		Identity: "llama.cpp b1234",
		URL:      "http://127.0.0.1:8000",
		Models: []engine.ModelSpec{
			{
				ID: "hashed", Container: "gguf", Path: "/w/weights",
				Quant: "q4_k_m", Context: 32768,
			},
			{ID: "declared"},
		},
	}
	lanes := proposalLanes(f)
	if len(lanes) != 1 {
		t.Fatalf("lanes = %+v, want the one container-shaped model", lanes)
	}
	l := lanes[0]
	if l.ID != "hashed" || l.Container != "gguf" || l.Path != "/w/weights" ||
		l.Quant != "q4_k_m" || l.Context != 32768 {
		t.Fatalf("lane lost its facts: %+v", l)
	}
}

// TestProposalEngineFamily pins the family a draft names: the
// identity's first field, the same word hello and the
// advertisement carry.
func TestProposalEngineFamily(t *testing.T) {
	if got := proposalEngineFamily("llama.cpp b1234"); got != "llama.cpp" {
		t.Fatalf("family = %q, want llama.cpp", got)
	}
	if got := proposalEngineFamily("vllm"); got != "vllm" {
		t.Fatalf("family = %q, want vllm", got)
	}
}
