package catalogview_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalogview"
	"github.com/mcdonc/inferguild/protocol"
)

// sampleView is the render tests' document: one full entry (price,
// tier, entry rung, artifact containers) and one minimal entry
// (no artifacts, no rung) — the table's "-" halves.
func sampleView() catalogview.View {
	return catalogview.New(3, protocol.Catalog{Models: []protocol.ModelEntry{
		{
			ID: "qwen3-4b-q4", Quant: "q4_k_m", Context: 16384,
			Price:        protocol.Price{InPer1k: 1, OutPer1k: 2},
			TierMin:      "t1",
			AssuranceMin: protocol.AssuranceHashVerified,
			Artifacts: []protocol.ArtifactSet{
				{Format: "gguf"},
				{Format: "safetensors"},
			},
		},
		{
			ID: "llama3.1-8b-q4", Quant: "q4_k_m", Context: 16384,
			Price:   protocol.Price{InPer1k: 2, OutPer1k: 4},
			TierMin: "t2",
		},
	}}, "ed25519:deadbeef")
}

// TestRenderTable pins the row shape: one line per model in
// document order, the price as in:out at groat face value, the
// entry rung named, the containers joined — and "-" where an
// entry names no rung and carries no artifacts.
func TestRenderTable(t *testing.T) {
	var buf bytes.Buffer
	if err := catalogview.Render(&buf, sampleView(), false); err != nil {
		t.Fatalf("render: %v", err)
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d lines, want header + 2 models:\n%s",
			len(lines), buf.String())
	}
	if !strings.HasPrefix(lines[0], "MODEL") ||
		!strings.Contains(lines[0], "CONTAINERS") {
		t.Fatalf("header %q, want the column names", lines[0])
	}
	want := []string{
		"qwen3-4b-q4", "q4_k_m", "16384", "1:2", "t1",
		"gguf,safetensors",
	}
	for _, col := range want {
		if !strings.Contains(lines[1], col) {
			t.Fatalf("row %q lacks %q:\n%s", lines[1], col, buf.String())
		}
	}
	if !strings.Contains(lines[1], "hash-verified") {
		t.Fatalf("row %q lacks the entry rung:\n%s", lines[1], buf.String())
	}
	for _, col := range []string{"llama3.1-8b-q4", "2:4", "t2", "-"} {
		if !strings.Contains(lines[2], col) {
			t.Fatalf("row %q lacks %q:\n%s", lines[2], col, buf.String())
		}
	}
}

// TestRenderJSONRoundTrips pins the --json half: the whole signed
// shape decodes back into the View — version, signature, models —
// with nothing dropped, so an agent parsing the output reads the
// manifest the hall signed, files and artifacts included.
func TestRenderJSONRoundTrips(t *testing.T) {
	v := sampleView()
	v.Catalog.Models[0].Files = []protocol.ModelFile{{
		Name: "w.gguf", SHA256: "sha256:aa", Bytes: 1, URL: "https://w",
	}}
	var buf bytes.Buffer
	if err := catalogview.Render(&buf, v, true); err != nil {
		t.Fatalf("render: %v", err)
	}
	var back catalogview.View
	if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if back.CatalogVersion != 3 || back.Signature != "ed25519:deadbeef" {
		t.Fatalf("envelope lost: version %d signature %q",
			back.CatalogVersion, back.Signature)
	}
	if len(back.Catalog.Models) != 2 ||
		len(back.Catalog.Models[0].Files) != 1 ||
		len(back.Catalog.Models[0].Artifacts) != 2 {
		t.Fatalf("models lost in the round trip: %+v", back.Catalog.Models)
	}
}

// TestRenderEmptyCatalog pins the empty Book of Rates: a table with
// the header and no rows, and a JSON object with an empty models
// array — not nil, not an error.
func TestRenderEmptyCatalog(t *testing.T) {
	v := catalogview.New(1, protocol.Catalog{}, "sig")
	var buf bytes.Buffer
	if err := catalogview.Render(&buf, v, false); err != nil {
		t.Fatalf("render: %v", err)
	}
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("%d lines, want the bare header", len(lines))
	}
	buf.Reset()
	if err := catalogview.Render(&buf, v, true); err != nil {
		t.Fatalf("render: %v", err)
	}
	var back catalogview.View
	if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if back.Catalog.Models == nil || len(back.Catalog.Models) != 0 {
		t.Fatalf("models %v, want an empty array", back.Catalog.Models)
	}
}
