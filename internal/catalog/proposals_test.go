package catalog

import (
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

// TestValidateRefusesBytes pins the strict half of the migration
// (#536): the wire fields stay on the struct so the signed body's
// canonical domain does not move, and Validate refuses an entry
// that still populates them. The load path strips with a warning
// instead (#563), and the founder's file heals on the next write.
func TestValidateRefusesBytes(t *testing.T) {
	files := []protocol.ModelFile{
		{
			Name: "qwen3-14b-q4.gguf", SHA256: strings.Repeat("a", 64),
			Bytes: 1000,
		},
	}
	entry := protocol.ModelEntry{
		ID: "qwen3-14b-q4", Quant: "q4_k_m", Context: 32768,
		Price:   protocol.Price{InPer1k: 2, OutPer1k: 4},
		TierMin: "t2",
	}
	withFiles := entry
	withFiles.Files = files
	if err := Validate(
		Document{Version: 1, Models: []protocol.ModelEntry{withFiles}},
	); err == nil {
		t.Fatal("an entry that still carries files was accepted")
	}
	withArtifacts := entry
	withArtifacts.Artifacts = []protocol.ArtifactSet{{
		Format: "gguf", Files: files,
	}}
	if err := Validate(
		Document{Version: 1, Models: []protocol.ModelEntry{withArtifacts}},
	); err == nil {
		t.Fatal("an entry that still carries artifact sets was accepted")
	}

	// The byte-free shape — the only one the new hall signs —
	// validates.
	if err := Validate(
		Document{Version: 1, Models: []protocol.ModelEntry{entry}},
	); err != nil {
		t.Fatalf("a byte-free entry refused: %v", err)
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
		e.MaxOutputTokens != 0 || e.Reasoning {
		t.Fatalf("draft invented founder-file material: %+v", e)
	}

	doc := Document{Version: 7, Models: []protocol.ModelEntry{e}}
	if err := Validate(doc); err != nil {
		t.Fatalf("drafted entry does not validate: %v", err)
	}
}
