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
// never leak into another's — each page renders from its own clone
// of the layout, so the second page carries neither the first's
// title nor its content.
func TestPagesCannotSeeEachOther(t *testing.T) {
	hello := MustPage(testPages, "testdata/hello.html")
	other := MustPage(testPages, "testdata/other.html")

	rec := httptest.NewRecorder()
	hello.Execute(rec, http.StatusOK, map[string]string{
		"Base": "", "Name": "hall",
	})
	if body := rec.Body.String(); !strings.Contains(body, "<h1>hall</h1>") {
		t.Errorf("the first page did not render its own content: %s", body)
	}

	rec = httptest.NewRecorder()
	other.Execute(rec, http.StatusOK, map[string]string{
		"Base": "", "Name": "hall",
	})
	body := rec.Body.String()
	if strings.Contains(body, "hello") || strings.Contains(body, "<h1>") {
		t.Errorf("the first page's defines leaked: %s", body)
	}
	if !strings.Contains(body, "<title>other — hall</title>") {
		t.Errorf("the second page's title is missing: %s", body)
	}
}

// TestStylesheetHandler pins the stylesheet's answer: text/css,
// revalidation (no-cache with a content ETag — a redeploy that
// changed the CSS is picked up on the next view), and a 304 for a
// matching If-None-Match.
func TestStylesheetHandler(t *testing.T) {
	srv := httptest.NewServer(StylesheetHandler())
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Errorf("content type %q, want text/css; charset=utf-8", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Errorf("cache control %q, want no-cache", got)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("no ETag on the stylesheet")
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "font-family") {
		t.Error("stylesheet body is not the compiled-in css")
	}

	req, err := http.NewRequest(http.MethodGet, srv.URL, nil) //nolint:noctx
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-None-Match", etag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("conditional GET: %d, want 304", resp.StatusCode)
	}
}
