package main

// The member-side catalog reader's tests (#180): the table and the
// --json against a real persisted snapshot, the not-linked refusals
// (no state dir, missing file), and the corrupt-file refusal the
// read side already pins for the setup verbs — the verb's own exit
// codes are what an agent consumes.
//
// The mode contract behind the reads (#184) is pinned producer-side
// (TestResolveIdentityStateDirTraversable, TestResolveIdentityStateDirRemode):
// these tests run as one user, so the consumer property — a non-owner
// reads catalog.json and is refused on node.json — stays unpinned
// until a setpriv script or NixOS VM test names it.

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

// seedSnapshot writes a persisted snapshot into a temp state dir,
// the shape persistCatalog writes: version, signature, catalog.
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

// TestGuildCatalogTable pins the default view: one row per model in
// document order, the same fields catalogview renders for the
// operator side — the two surfaces read alike because they answer
// the same question about two copies of the snapshot.
func TestGuildCatalogTable(t *testing.T) {
	dir := seedSnapshot(t)
	var buf bytes.Buffer
	old := catalogOut
	catalogOut = &buf
	defer func() { catalogOut = old }()

	if code := runCatalogView([]string{"--state", dir}); code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, buf.String())
	}
	out := buf.String()
	for _, col := range []string{
		"mock-8b-q4", "1:2", "t1", "gguf",
		"glm-4.7-flash", "3:6", "t2", "hash-verified",
	} {
		if !strings.Contains(out, col) {
			t.Fatalf("table lacks %q:\n%s", col, out)
		}
	}
}

// TestGuildCatalogJSON pins --json: the whole signed shape decodes
// into the view — version and signature included, so an agent can
// read the manifest the hall signed.
func TestGuildCatalogJSON(t *testing.T) {
	dir := seedSnapshot(t)
	var buf bytes.Buffer
	old := catalogOut
	catalogOut = &buf
	defer func() { catalogOut = old }()

	if code := runCatalogView(
		[]string{"--state", dir, "--json"},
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

// TestGuildCatalogNotLinked pins the honest refusals: no state dir
// (manual dev mode) and a state dir with no snapshot both exit 1
// and say why — a missing price list is a message, not an empty
// table that reads like a guild with no models.
func TestGuildCatalogNotLinked(t *testing.T) {
	var buf, errBuf bytes.Buffer
	oldOut, oldErr := catalogOut, catalogErr
	catalogOut, catalogErr = &buf, &errBuf
	defer func() { catalogOut, catalogErr = oldOut, oldErr }()

	if code := runCatalogView([]string{"--state", ""}); code != 1 {
		t.Fatalf("empty state dir: exit %d, want 1", code)
	}
	if !strings.Contains(errBuf.String(), "manual dev mode") {
		t.Fatalf("empty state dir message %q, want the dev-mode words",
			errBuf.String())
	}
	errBuf.Reset()
	missing := t.TempDir()
	if code := runCatalogView([]string{"--state", missing}); code != 1 {
		t.Fatalf("missing file: exit %d, want 1", code)
	}
	if !strings.Contains(errBuf.String(), "not linked yet") ||
		!strings.Contains(errBuf.String(), missing) {
		t.Fatalf("missing-file message %q, want the not-linked words "+
			"and the dir", errBuf.String())
	}
}

// TestGuildCatalogCorruptFile pins the parse refusal: a file that
// exists but does not parse is a real error (exit 1) — a hand edit
// must not pass as an absent catalog (readPersistedCatalog's rule,
// the verb inherits it).
func TestGuildCatalogCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, catalogFileName), []byte("{not json"), 0o644,
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	if code := runCatalogView([]string{"--state", dir}); code != 1 {
		t.Fatalf("exit %d, want 1 for a corrupt snapshot", code)
	}
}

// TestGuildCatalogRefusesArguments pins the usage shape: the verb
// reads its snapshot from --state, never from a path argument — a
// stray positional is a command-line mistake (exit 2).
func TestGuildCatalogRefusesArguments(t *testing.T) {
	if code := runCatalogView([]string{"some/path.json"}); code != 2 {
		t.Fatalf("exit %d, want 2 for a positional", code)
	}
}
