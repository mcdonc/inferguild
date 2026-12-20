package web

import (
	"embed"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

//go:embed testdata
var testPages embed.FS

// TestPageRendersThroughTheLayout pins the contract MustPage
// promises: the page's title and content blocks render inside the
// shared layout, and the layout's stylesheet href carries the
// mount base the data names.
func TestPageRendersThroughTheLayout(t *testing.T) {
	page := MustPage(testPages, "testdata/hello.html")
	rec := httptest.NewRecorder()
	page.Execute(rec, http.StatusOK, map[string]string{
		"Base": "/hall", "Name": "Long&Hall",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got !=
		"text/html; charset=utf-8" {
		t.Errorf("content type %q, want text/html; charset=utf-8", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<!doctype html>",
		"<title>hello — Long&amp;Hall</title>",
		`<link rel="stylesheet" href="/hall/style.css">`,
		"<h1>Long&amp;Hall</h1>",
		"</html>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
}

// TestPagesCannotSeeEachOther pins the clone: one page's defines
// never leak into another's — the second page renders without the
// first's title, and a missing field fails the page, not the
// layout's other users.
func TestPagesCannotSeeEachOther(t *testing.T) {
	other := MustPage(testPages, "testdata/other.html")
	rec := httptest.NewRecorder()
	other.Execute(rec, http.StatusOK, map[string]string{
		"Base": "", "Name": "hall",
	})
	body := rec.Body.String()
	if strings.Contains(body, "hello") {
		t.Errorf("the first page's title leaked: %s", body)
	}
	if !strings.Contains(body, "<title>other — hall</title>") {
		t.Errorf("the second page's title is missing: %s", body)
	}
}

// TestStylesheetHandler pins the stylesheet's answer: text/css and
// a day of caching, the bytes the binary was built with.
func TestStylesheetHandler(t *testing.T) {
	srv := httptest.NewServer(StylesheetHandler())
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Errorf("content type %q, want text/css; charset=utf-8", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "max-age=86400" {
		t.Errorf("cache control %q, want max-age=86400", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "font-family") {
		t.Error("stylesheet body is not the compiled-in css")
	}
}
