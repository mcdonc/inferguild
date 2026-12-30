package main

import (
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/engine"
)

func TestProposalLanes(t *testing.T) {
	f := engineFile{
		Identity: "llama.cpp b1234",
		URL:      "http://127.0.0.1:8000",
		Models: []engine.ModelSpec{
			{
				ID: "hashed", Container: "gguf", Path: "/w/weights",
				Quant: "q4_k_m", Context: 32768,
			},
			{
				ID: "declared", Quant: "q4_0", Context: 8192,
			},
			{
				// The half lane: a container with no path never
				// reaches the proposal wire.
				ID: "half", Container: "gguf", Quant: "q4_0",
				Context: 8192,
			},
		},
	}
	lanes := proposalLanes(f)
	if len(lanes) != 2 {
		t.Fatalf("lanes = %+v, want the hash and declared models "+
			"and the half lane skipped", lanes)
	}
	h := lanes[0]
	if h.ID != "hashed" || h.Container != "gguf" || h.Path != "/w/weights" ||
		h.Quant != "q4_k_m" || h.Context != 32768 {
		t.Fatalf("hash lane lost its facts: %+v", h)
	}
	d := lanes[1]
	if d.ID != "declared" || d.Container != "" || d.Path != "" ||
		d.Quant != "q4_0" || d.Context != 8192 {
		t.Fatalf("declared lane lost its facts: %+v", d)
	}
}

func TestProposalEngineFamily(t *testing.T) {
	if got := proposalEngineFamily("llama.cpp b1234"); got != "llama.cpp" {
		t.Fatalf("family = %q, want llama.cpp", got)
	}
	if got := proposalEngineFamily("vllm"); got != "vllm" {
		t.Fatalf("family = %q, want vllm", got)
	}
}
