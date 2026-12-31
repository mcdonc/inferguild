package catalog

import (
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

func proposal() *protocol.ModelPropose {
	return &protocol.ModelPropose{
		Model:     "qwen3-14b-q4",
		Container: protocol.ContainerGGUF,
		Quant:     "q4_k_m",
		Context:   32768,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{
			{Name: "qwen3-14b-q4.gguf", SHA256: strings.Repeat("a", 64), Bytes: 1000},
		},
	}
}

func TestValidateArtifactsOnlyEntry(t *testing.T) {
	p := proposal()
	doc := Document{
		Version: 1,
		Models: []protocol.ModelEntry{
			{
				ID: p.Model, Quant: p.Quant, Context: p.Context,
				Price:   protocol.Price{InPer1k: 2, OutPer1k: 4},
				TierMin: "t2",
				Artifacts: []protocol.ArtifactSet{
					{Format: p.Container, Files: p.Files},
				},
			},
		},
	}
	if err := Validate(doc); err != nil {
		t.Fatalf("artifacts-only entry refused: %v", err)
	}
}

// TestValidateDeclaredEntry pins the appliance lane (#481): a
// file-less entry — no top-level files, no artifact set — is a
// declared entry. It claims no bytes. The rung alone is its claim.
func TestValidateDeclaredEntry(t *testing.T) {
	doc := Document{
		Version: 1,
		Models: []protocol.ModelEntry{
			{
				ID: "appliance-model", Quant: "q4_k_m", Context: 32768,
				Price:   protocol.Price{InPer1k: 2, OutPer1k: 4},
				TierMin: "t2",
			},
		},
	}
	if err := Validate(doc); err != nil {
		t.Fatalf("a declared (file-less) entry refused: %v", err)
	}
}

func TestDraftEntry(t *testing.T) {
	price := protocol.Price{InPer1k: 2, OutPer1k: 4}
	e := DraftEntry("qwen3-14b-q4", "q4_k_m", 32768, "t2", price)
	if e.ID != "qwen3-14b-q4" || e.Quant != "q4_k_m" || e.Context != 32768 {
		t.Fatalf("draft lost the identity: %+v", e)
	}
	if e.TierMin != "t2" || e.Price != price {
		t.Fatalf("draft lost the policy: tier %q price %+v", e.TierMin, e.Price)
	}
	// The entry carries no bytes (#540): no artifact set, no files.
	if len(e.Artifacts) != 0 || len(e.Files) != 0 {
		t.Fatalf("the draft invented bytes: %+v", e)
	}
	if e.Rates != nil || e.Challenge != nil ||
		e.AssuranceMin != "" || e.MaxOutputTokens != 0 || e.Reasoning {
		t.Fatalf("draft invented founder-file material: %+v", e)
	}

	doc := Document{Version: 7, Models: []protocol.ModelEntry{e}}
	if err := Validate(doc); err != nil {
		t.Fatalf("drafted entry does not validate: %v", err)
	}
}

func TestValidateSharedShardRules(t *testing.T) {
	if err := ValidShardName("../escape.gguf"); err == nil {
		t.Fatal("a path separator passed the shard-name rule")
	}
	if err := protocol.ValidateShardName("../escape.gguf"); err == nil {
		t.Fatal("protocol's rule disagrees with catalog's")
	}
	if !IsSha256Hex(strings.Repeat("a", 64)) {
		t.Fatal("a 64-hex digest failed IsSha256Hex")
	}
	if !protocol.IsSha256(strings.Repeat("a", 64)) {
		t.Fatal("protocol's hash rule disagrees with catalog's")
	}
	if IsSha256Hex(strings.Repeat("a", 63) + "g") {
		t.Fatal("a non-hex digest passed IsSha256Hex")
	}
}
