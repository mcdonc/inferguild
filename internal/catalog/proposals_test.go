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
	broken := doc
	broken.Models[0].Artifacts = nil
	if err := Validate(broken); err == nil {
		t.Fatal("an entry with no files and no artifacts validated")
	}
}

func TestDraftEntry(t *testing.T) {
	p := proposal()
	price := protocol.Price{InPer1k: 2, OutPer1k: 4}
	e := DraftEntry(p, "t2", price)
	if e.ID != p.Model || e.Quant != p.Quant || e.Context != p.Context {
		t.Fatalf("draft lost the identity: %+v", e)
	}
	if e.TierMin != "t2" || e.Price != price {
		t.Fatalf("draft lost the policy: tier %q price %+v", e.TierMin, e.Price)
	}
	if len(e.Artifacts) != 1 || e.Artifacts[0].Format != p.Container {
		t.Fatalf("draft lost the container set: %+v", e.Artifacts)
	}
	if len(e.Artifacts[0].Files) != 1 ||
		e.Artifacts[0].Files[0].SHA256 != p.Files[0].SHA256 {
		t.Fatalf("draft lost the measured set: %+v", e.Artifacts[0].Files)
	}
	if e.Files != nil || e.Rates != nil || e.Challenge != nil ||
		e.AssuranceMin != "" || e.MaxOutputTokens != 0 || e.Reasoning {
		t.Fatalf("draft invented founder-file material: %+v", e)
	}

	doc := Document{Version: 7, Models: []protocol.ModelEntry{e}}
	if err := Validate(doc); err != nil {
		t.Fatalf("drafted entry does not validate: %v", err)
	}
	d1, _ := FilesDigest(p.Files)
	d2, _ := FilesDigest(e.Artifacts[0].Files)
	if d1 != d2 {
		t.Fatalf("drafted digest %q != proposal digest %q", d2, d1)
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
