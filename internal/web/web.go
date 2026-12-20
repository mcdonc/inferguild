// Package web is the guildhall pages' shared chrome (issue #142):
// one layout every page renders through and one embedded stylesheet
// every page links. A page is a template file defining "title" and
// "content" over its own data; html/template's contextual
// auto-escaping makes the escaping structural, so no page calls
// html.EscapeString by hand. Everything travels inside the binary:
// the layout and stylesheet here, the pages' fragments in their own
// packages — still a single file to deploy, no on-disk assets.
package web

import (
	"embed"
	"html/template"
	"net/http"
	"strings"
)

//go:embed layout.html style.css
var files embed.FS

// funcs is the pages' shared template vocabulary: join renders a
// string slice the way the ledger pages always have.
var funcs = template.FuncMap{"join": strings.Join}

// base is the parsed layout: doctype, head with the stylesheet
// link, body, and the two blocks a page overrides — title and
// content. Every MustPage clones it, so one page's defines never
// leak into another's.
var base = template.Must(template.New("layout.html").Funcs(funcs).
	ParseFS(files, "layout.html"))

// Page is one page ready to render through the layout.
type Page struct {
	t *template.Template
}

// MustPage parses the named page template from fs over a clone of
// the layout. It panics at boot on a template that cannot parse —
// a broken template is a build error, not a runtime one. The page
// defines "title" and "content"; both see the data Execute is
// given, which must carry the fields the layout itself reads
// (Base, for the stylesheet href).
func MustPage(fs embed.FS, name string) Page {
	t := template.Must(base.Clone())
	return Page{t: template.Must(t.ParseFS(fs, name))}
}

// Execute renders the page through the layout at the given status,
// always text/html; charset=utf-8. An execution error after the
// header is written cannot be unwritten, so it is ignored — the
// same truth the hand-built pages lived under, minus the
// hand-built escaping.
func (p Page) Execute(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = p.t.ExecuteTemplate(w, "layout", data)
}

// StylesheetHandler serves the embedded stylesheet: text/css with
// a day of caching. The bytes are compiled in, so only a new
// binary can change them — the URL stays, and a redeploy ages any
// cached copy out within a day.
func StylesheetHandler() http.Handler {
	b, err := files.ReadFile("style.css")
	if err != nil {
		panic("web: embedded style.css is missing: " + err.Error())
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "max-age=86400")
		_, _ = w.Write(b)
	})
}
