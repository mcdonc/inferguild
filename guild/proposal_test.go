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
				ID: "mock-8b-q4", Quant: "q4_k_m",
				Context: 32768, Params: 8,
			},
			{
				ID: "sparse", Quant: "q4_0", Context: 8192,
			},
		},
	}
	lanes := proposalLanes(f)
	if len(lanes) != 2 {
		t.Fatalf("lanes = %+v, want one lane per model", lanes)
	}
	first := lanes[0]
	if first.ID != "mock-8b-q4" || first.Quant != "q4_k_m" ||
		first.Context != 32768 || first.Params != 8 {
		t.Fatalf("the first lane lost its facts: %+v", first)
	}
	second := lanes[1]
	if second.ID != "sparse" || second.Params != 0 {
		t.Fatalf("the second lane lost its facts: %+v", second)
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

func TestProposalVRAMFromTheDeclaredGPU(t *testing.T) {
	f := engineFile{
		Identity: "llama.cpp b1234",
		GPU: &gpuOverride{
			Name:        "Radeon 780M",
			Backend:     "vulkan",
			MemoryModel: "unified",
			VRAMTotalMB: 24576,
		},
	}
	vram := proposalVRAM(f)
	if got := vram(); got != 24576 {
		t.Fatalf("vram = %d, want the declared gpu's 24576", got)
	}
}

// TestProposalVRAMFromTheProbe pins the no-declaration branch: the
// source answers whatever the OS probe measures — an int either way,
// zero on a machine whose probe finds nothing (#536's honest
// unstated value).
func TestProposalVRAMFromTheProbe(t *testing.T) {
	vram := proposalVRAM(engineFile{Identity: "llama.cpp b1234"})
	if got := vram(); got < 0 {
		t.Fatalf("vram = %d, want a measurement or zero", got)
	}
}
