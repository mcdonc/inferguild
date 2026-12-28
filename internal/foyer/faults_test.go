package foyer_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
)

// TestPageHandlersRefusePost: every page handler answers a POST with
// the method refusal and returns before rendering.
func TestPageHandlersRefusePost(t *testing.T) {
	cat, _ := fixtureCatalog(t)
	f := &foyer.Surface{
		Hub: hub.New(hub.Config{}), Name: "hall", Catalog: cat,
	}
	cases := []struct {
		name string
		h    http.Handler
	}{
		{"front", f.FrontHandler()},
		{"invite", f.InvitePageHandler()},
		{"signup-page", f.SignupPageHandler()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c.h.ServeHTTP(rec, httptest.NewRequest("POST", "/", nil))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s: %d", c.name, rec.Code)
			}
		})
	}

	// The signup seam itself wants POST; GET gets the hint.
	rec := httptest.NewRecorder()
	f.SignupHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("signup: %d", rec.Code)
	}
	if rec.Header().Get("Allow") != http.MethodPost {
		t.Errorf("Allow = %q", rec.Header().Get("Allow"))
	}
}

// TestSignupRefusals: the form's own refusals — an invalid code is
// unknown, a live code with no ledger behind it is unknown, and a
// live code with no display name is the plain-text refusal.
func TestSignupRefusals(t *testing.T) {
	f := &foyer.Surface{Hub: hub.New(hub.Config{}), Name: "hall"}

	// An invalid code: unknown, in plain text.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(
		"POST", "/signup/bad", strings.NewReader(""),
	)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	f.SignupHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("invalid code: %d", rec.Code)
	}

	// A live code with no Signup seam behind the form: unknown.
	fmux := http.NewServeMux()
	fmux.Handle("/signup/{code}", f.SignupHandler())
	fsrv := httptest.NewServer(fmux)
	t.Cleanup(fsrv.Close)
	freq, err := http.NewRequest(
		"POST", fsrv.URL+"/signup/inv_TESTCREW23",
		strings.NewReader("name=cy&agree=on"),
	)
	if err != nil {
		t.Fatal(err)
	}
	freq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fresp, err := fsrv.Client().Do(freq)
	if err != nil {
		t.Fatal(err)
	}
	defer fresp.Body.Close()
	if fresp.StatusCode != http.StatusNotFound {
		t.Errorf("no signup seam: %d", fresp.StatusCode)
	}

	// A live code with no ledger behind the page: unknown.
	mux := http.NewServeMux()
	mux.Handle("/signup/{code}", f.SignupPageHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	resp, err := srv.Client().Get(srv.URL + "/signup/inv_TESTCREW23")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("no lookup: %d", resp.StatusCode)
	}

	// A live code with no display name: the form's refusal, and the
	// plain-text seam answers it. The mint seam is never reached.
	g := &foyer.Surface{
		Hub:  hub.New(hub.Config{}),
		Name: "hall",
		Signup: func(context.Context, string, string) (foyer.SignupGrant, error) {
			panic("the refusal must not reach the mint")
		},
	}
	gmux := http.NewServeMux()
	gmux.Handle("/signup/{code}", g.SignupHandler())
	gsrv := httptest.NewServer(gmux)
	t.Cleanup(gsrv.Close)
	greq, err := http.NewRequest(
		"POST", gsrv.URL+"/signup/inv_TESTCREW23",
		strings.NewReader("agree=on"),
	)
	if err != nil {
		t.Fatal(err)
	}
	greq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	gresp, err := gsrv.Client().Do(greq)
	if err != nil {
		t.Fatal(err)
	}
	defer gresp.Body.Close()
	gbuf := make([]byte, 1<<16)
	n, _ := gresp.Body.Read(gbuf)
	if gresp.StatusCode != http.StatusBadRequest {
		t.Errorf("no name: %d", gresp.StatusCode)
	}
	if !strings.Contains(string(gbuf[:n]), "display name") {
		t.Errorf("body = %q", gbuf[:n])
	}
}
