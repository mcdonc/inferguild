package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalogview"
	"github.com/mcdonc/inferguild/protocol"
)

func seedSnapshot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pc := persistedCatalog{
		CatalogVersion: 7,
		Signature:      "ed25519:feedface",
		Catalog: protocol.Catalog{Models: []protocol.ModelEntry{
			{
				ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
				Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
				TierMin: "t1",
				Artifacts: []protocol.ArtifactSet{
					{Format: "gguf"},
				},
			},
			{
				ID: "glm-4.7-flash", Quant: "q3_k_xl", Context: 131072,
				Price:        protocol.Price{InPer1k: 3, OutPer1k: 6},
				TierMin:      "t2",
				AssuranceMin: protocol.AssuranceHashVerified,
			},
		}},
	}
	b, err := json.MarshalIndent(pc, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, catalogFileName), b, 0o644,
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	return dir
}

func TestGuildCatalogTable(t *testing.T) {
	dir := seedSnapshot(t)
	var buf bytes.Buffer
	old := catalogOut
	catalogOut = &buf
	defer func() { catalogOut = old }()

	if code, _, _ := execGuild(t, "catalog", "--state", dir); code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, buf.String())
	}
	out := buf.String()
	for _, col := range []string{
		"mock-8b-q4", "1:2", "t1",
		"glm-4.7-flash", "3:6", "t2", "hash-verified",
	} {
		if !strings.Contains(out, col) {
			t.Fatalf("table lacks %q:\n%s", col, out)
		}
	}
	if strings.Contains(out, "gguf") {
		t.Fatalf("table still renders containers:\n%s", out)
	}
}

func TestGuildCatalogJSON(t *testing.T) {
	dir := seedSnapshot(t)
	var buf bytes.Buffer
	old := catalogOut
	catalogOut = &buf
	defer func() { catalogOut = old }()

	if code, _, _ := execGuild(t, "catalog",
		"--state", dir, "--json",
	); code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	var v catalogview.View
	if err := json.Unmarshal(buf.Bytes(), &v); err != nil {
		t.Fatalf("decode: %v\n%s", err, buf.String())
	}
	if v.CatalogVersion != 7 || v.Signature != "ed25519:feedface" ||
		len(v.Catalog.Models) != 2 {
		t.Fatalf("envelope lost: %+v", v)
	}
}

func TestGuildCatalogNotLinked(t *testing.T) {
	var buf, errBuf bytes.Buffer
	oldOut, oldErr := catalogOut, catalogErr
	catalogOut, catalogErr = &buf, &errBuf
	defer func() { catalogOut, catalogErr = oldOut, oldErr }()

	if code, _, _ := execGuild(t, "catalog", "--state", ""); code != 1 {
		t.Fatalf("empty state dir: exit %d, want 1", code)
	}
	if !strings.Contains(errBuf.String(), "manual dev mode") {
		t.Fatalf("empty state dir message %q, want the dev-mode words",
			errBuf.String())
	}
	errBuf.Reset()
	missing := t.TempDir()
	if code, _, _ := execGuild(t, "catalog", "--state", missing); code != 1 {
		t.Fatalf("missing file: exit %d, want 1", code)
	}
	if !strings.Contains(errBuf.String(), "not linked yet") ||
		!strings.Contains(errBuf.String(), missing) {
		t.Fatalf("missing-file message %q, want the not-linked words "+
			"and the dir", errBuf.String())
	}
}

func TestGuildCatalogCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, catalogFileName), []byte("{not json"), 0o644,
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	if code, _, _ := execGuild(t, "catalog", "--state", dir); code != 1 {
		t.Fatalf("exit %d, want 1 for a corrupt snapshot", code)
	}
}

func TestGuildCatalogRefusesArguments(t *testing.T) {
	if code, _, _ := execGuild(t, "catalog", "some/path.json"); code != 2 {
		t.Fatalf("exit %d, want 2 for a positional", code)
	}
}
