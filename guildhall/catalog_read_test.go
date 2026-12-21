package main

// The hall-side catalog read (#180): the GET /catalog route
// against a real signed catalog — the hall's price list for
// `guild catalog list` (#191's move), the envelope intact for
// --json. The client verb's tests live beside it in the guild
// package.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// catalogReadSurface boots a signing catalog and mounts the read
// route behind httptest — the shape main() assembles at boot.
func catalogReadSurface(t *testing.T) (*catalog.Service, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	doc := catalog.Document{
		Version: 2,
		Models: []protocol.ModelEntry{
			{
				ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
				Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
				TierMin: "t1",
				Artifacts: []protocol.ArtifactSet{{
					Format: "gguf",
					Files: []protocol.ModelFile{{
						Name: "mock-8b-q4.gguf", SHA256: strings.Repeat("ab", 32),
						Bytes: 1,
					}},
				}},
			},
			{
				ID: "glm-4.7-flash", Quant: "q3_k_xl", Context: 131072,
				Price:        protocol.Price{InPer1k: 3, OutPer1k: 6},
				TierMin:      "t2",
				AssuranceMin: protocol.AssuranceHashVerified,
				Files: []protocol.ModelFile{{
					Name: "glm-4.7-flash.gguf", SHA256: strings.Repeat("cd", 32),
					Bytes: 2, URL: "https://weights/glm.gguf",
				}},
			},
		},
	}
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	if werr := os.WriteFile(catPath, b, 0o644); werr != nil {
		t.Fatalf("write catalog: %v", werr)
	}
	if _, kerr := catalog.GenerateKey(keyPath); kerr != nil {
		t.Fatalf("keygen: %v", kerr)
	}
	cat, err := catalog.Open(catalog.Config{
		Path: catPath, KeyPath: keyPath,
	})
	if err != nil {
		t.Fatalf("catalog service: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /catalog", catalogHandler(cat))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return cat, srv
}

// TestCatalogRouteServesSnapshot pins the route: the accepted
// snapshot's version, signature, and catalog from one atomic read.
func TestCatalogRouteServesSnapshot(t *testing.T) {
	cat, srv := catalogReadSurface(t)
	resp, err := http.Get(srv.URL + "/catalog")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	var wire struct {
		CatalogVersion int              `json:"catalog_version"`
		Signature      string           `json:"signature"`
		Catalog        protocol.Catalog `json:"catalog"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		t.Fatalf("decode: %v", err)
	}
	version, body, signature := cat.Snapshot()
	if wire.CatalogVersion != version || wire.Signature != signature ||
		len(wire.Catalog.Models) != len(body.Models) {
		t.Fatalf("route answer ≠ the service's snapshot: %+v", wire)
	}
}

// TestCatalogRouteNoCatalog pins the catalogless hall: the route is
// up and answers 503 by name — the founder's CLI reports a missing
// Book of Rates, not a mystery 404.
func TestCatalogRouteNoCatalog(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("GET /catalog", catalogHandler(nil))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/catalog")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
}
