package web

// Fuzz target for the pages' template path (issue #371). The pages
// are parsed over the shared layout at boot (MustPage), and a broken
// template is meant to be a build error, never a runtime crash. The
// fuzzer mutates page source over that same layout clone; the
// contract it pins is the one MustPage's comment promises — hostile
// source either fails to parse (an error, the build-time refusal) or
// parses and renders, and never panics at execute time.

import (
	"net/http/httptest"
	"testing"
)

// FuzzPageTemplate parses hostile page source over the shared layout
// and renders it the way Execute does. A parse refusal is the
// contract; a parse that then panics on execute is the bug this
// target hunts.
func FuzzPageTemplate(f *testing.F) {
	f.Add([]byte(`{{define "title"}}t{{end}}{{define "content"}}c{{end}}`))
	f.Add([]byte(`{{define "title"}}{{.Name}}{{end}}`))
	f.Add([]byte(`{{define "content"}}<h1>{{.Base}}</h1>{{end}}`))
	f.Add([]byte(`{{`))
	f.Add([]byte(`{{define "layout"}}{{end}}`))
	f.Add([]byte(``))
	f.Fuzz(func(t *testing.T, src []byte) {
		// The same shape MustPage takes: clone the layout, parse the
		// page over it. A parse error is the build-time refusal —
		// the contract — so the target stops there. The clone error
		// is the layout itself failing to copy; MustPage treats that
		// as a boot panic, so the target does too.
		clone, err := base.Clone()
		if err != nil {
			t.Fatalf("layout clone failed: %v", err)
		}
		clone, err = clone.Parse(string(src))
		if err != nil {
			return
		}
		// What parses must render without panicking. The data carries
		// the fields the layout reads (Base) plus one the pages read
		// (Name); ExecuteTemplate's error is ignored exactly as
		// Page.Execute ignores it — an execution error after the
		// header is written cannot be unwritten.
		rec := httptest.NewRecorder()
		_ = clone.ExecuteTemplate(rec, "layout", map[string]string{
			"Base": "/hall", "Name": "x",
		})
	})
}
