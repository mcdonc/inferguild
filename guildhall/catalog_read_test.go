package main

// The operator-side catalog read (#180): the GET /catalog route and
// the `guildhall catalog list` verb against a real signed catalog —
// the founder's price list, rendered by the same fields the
// member-side verb prints, the envelope intact for --json.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// captureListOutput runs run with os.Stdout swapped for a pipe and
// returns everything the verb printed. The reader drains a
// goroutine from the start, so output wider than the pipe's 64 KiB
// buffer cannot wedge the verb mid-write; the writer closes before
// the read is waited on, and the swap restores even when run
// fails the test.
func captureListOutput(t *testing.T, run func() int) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	stdout := os.Stdout
	os.Stdout = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	code := run()
	os.Stdout = stdout
	w.Close()
	<-done
	r.Close()
	if code != 0 {
		t.Fatalf("exit %d, want 0\noutput so far:\n%s", code, buf.String())
	}
	return buf.String()
}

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

// listArgs rewrites the httptest URL into the CLI's --addr/--scheme
// flags.
func listArgs(srv *httptest.Server, extra ...string) []string {
	addr := strings.TrimPrefix(srv.URL, "http://")
	return append([]string{"--addr", addr, "--scheme", "http"}, extra...)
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

// TestCatalogListCLI pins the verb end to end: the table's fields
// match the member-side rendering, and --json carries the whole
// signed envelope.
func TestCatalogListCLI(t *testing.T) {
	_, srv := catalogReadSurface(t)

	table := captureListOutput(t, func() int {
		return runCatalogList(listArgs(srv))
	})
	for _, col := range []string{
		"mock-8b-q4", "1:2", "t1", "gguf",
		"glm-4.7-flash", "3:6", "t2", "hash-verified",
	} {
		if !strings.Contains(table, col) {
			t.Fatalf("table lacks %q:\n%s", col, table)
		}
	}
}

// TestCatalogListJSON pins --json through the CLI: the envelope
// decodes, the models ride with it.
func TestCatalogListJSON(t *testing.T) {
	_, srv := catalogReadSurface(t)

	out := captureListOutput(t, func() int {
		return runCatalogList(listArgs(srv, "--json"))
	})
	var v struct {
		CatalogVersion int              `json:"catalog_version"`
		Signature      string           `json:"signature"`
		Catalog        protocol.Catalog `json:"catalog"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	if v.CatalogVersion != 2 || v.Signature == "" ||
		len(v.Catalog.Models) != 2 {
		t.Fatalf("envelope lost: %+v", v)
	}
}

// TestCatalogListNoCatalog pins the 503 path through the CLI: the
// verb fails (exit 1) with the hall's own words on stderr.
func TestCatalogListNoCatalog(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("GET /catalog", catalogHandler(nil))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	if code := runCatalogList(listArgs(srv)); code != 1 {
		t.Fatalf("exit %d, want 1 against a catalogless hall", code)
	}
}
