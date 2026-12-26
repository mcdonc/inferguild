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

func TestProposalEngineFamily(t *testing.T) {
	if got := proposalEngineFamily("llama.cpp b1234"); got != "llama.cpp" {
		t.Fatalf("family = %q, want llama.cpp", got)
	}
	if got := proposalEngineFamily("vllm"); got != "vllm" {
		t.Fatalf("family = %q, want vllm", got)
	}
}
