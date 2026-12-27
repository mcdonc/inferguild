package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/relay"
)

var linkMountPrefixCases = map[string]string{
	"":                                "",
	"http://127.0.0.1:8080":           "",
	"https://hall.example":            "",
	"https://hall.example/":           "",
	"https://hall.example/guildhall":  "/guildhall",
	"https://hall.example/guildhall/": "/guildhall",
	"https://hall.example/h/g":        "/h/g",
	"https://h/p?x=1":                 "/p",
	// Not plain paths: ServeMux parses the patterns it gets, so a
	// brace would panic the boot and a space is not a route — both
	// mount nothing.
	"https://host/link/{code}": "",
	"https://host/a b":         "",

	"https://host/a/../b": "/b",
}

func TestLinkMountPrefix(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for base, want := range linkMountPrefixCases {
		if got := linkMountPrefix(base, log); got != want {
			t.Errorf(
				"linkMountPrefix(%q) = %q, want %q",
				base, got, want,
			)
		}
	}
}

func startFrontMux(t *testing.T) (*hub.Hub, *httptest.Server) {
	t.Helper()
	idm := identity.NewMap(map[string]string{"n_t": "tok"})
	h := hub.New(hub.Config{Store: idm})
	memberTokensPath := t.TempDir() + "/member-tokens.json"
	memberTokens, err := membertoken.CreateFile(memberTokensPath)
	if err != nil {
		t.Fatalf("create memberTokens: %v", err)
	}
	apiKeysPath := t.TempDir() + "/api-keys.json"
	apiKeys, err := apikey.CreateFile(apiKeysPath)
	if err != nil {
		t.Fatalf("create api-keys: %v", err)
	}
	r := relay.New(relay.Config{
		Hub:      h,
		Identify: identifyOf(memberTokens, apiKeys, nil, slog.Default()),
	})
	base := "https://hall.example/guildhall"
	f := &foyer.Surface{
		Hub: h, Origin: base, Name: "Longhall",
	}
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mountFoyerSurface(mux, f, linkMountPrefix(base,
		slog.New(slog.NewTextHandler(io.Discard, nil))))
	mountAccountSurface(mux, idm, nil, h, -100, nil)
	mountMemberRoutes(mux, memberWiringOf(
		memberTokens, apiKeys, nil, "", -100, nil, 0,
		slog.New(slog.NewTextHandler(io.Discard, nil))))
	mux.Handle("/v1/models", r.ModelsHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		h.Close()
		srv.Close()
	})
	return h, srv
}

func frontGet(
	t *testing.T,
	srv *httptest.Server,
	path string,
) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, string(b)
}

func TestFrontDoorMountsExactRootAndPrefix(t *testing.T) {
	_, srv := startFrontMux(t)

	resp, body := frontGet(t, srv, "/")
	if resp.StatusCode != http.StatusOK ||
		!strings.Contains(body, "Longhall") {
		t.Fatalf("GET /: %d, want the front door", resp.StatusCode)
	}
	resp, body = frontGet(t, srv, "/guildhall/")
	if resp.StatusCode != http.StatusOK ||
		!strings.Contains(body, "Longhall") {
		t.Fatalf(
			"GET /guildhall/: %d, want the front door through the prefix",
			resp.StatusCode,
		)
	}
	resp, _ = frontGet(t, srv, "/guildhall")
	if loc := resp.Header.Get("Location"); resp.StatusCode != 301 &&
		resp.StatusCode != 307 || loc != "/guildhall/" {
		t.Fatalf(
			"GET /guildhall: %d %q, want a redirect to /guildhall/",
			resp.StatusCode, loc,
		)
	}

	resp, body = frontGet(t, srv, "/v1/models")
	if resp.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(body, `"error"`) {
		t.Errorf("GET /v1/models: %d %q, want the JSON 401",
			resp.StatusCode, body)
	}
	resp, _ = frontGet(t, srv, "/v1/nope")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /v1/nope: %d, want 404", resp.StatusCode)
	}
	resp, _ = frontGet(t, srv, "/random")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /random: %d, want 404", resp.StatusCode)
	}

	for _, path := range []string{"/style.css", "/guildhall/style.css"} {
		resp, _ = frontGet(t, srv, path)
		if resp.StatusCode != http.StatusOK ||
			resp.Header.Get("Content-Type") != "text/css; charset=utf-8" {
			t.Errorf("GET %s: %d %q, want the stylesheet",
				path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}

	resp, err := http.Post(srv.URL+"/", "text/plain",
		strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /: %d, want 405", resp.StatusCode)
	}
}

func TestRetiredMemberRoutesAnswerNothing(t *testing.T) {
	_, srv := startFrontMux(t)

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/link/ABCD-1234"},
		{http.MethodGet, "/guildhall/link/ABCD-1234"},
		{http.MethodPost, "/link/ABCD-1234/approve"},
		{http.MethodPost, "/guildhall/link/ABCD-1234/approve"},
		{http.MethodGet, "/account"},
		{http.MethodGet, "/guildhall/account"},
	} {
		req, err := http.NewRequest(tc.method, srv.URL+tc.path,
			strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer mt_deadbeef")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: %d, want the retired route's 404",
				tc.method, tc.path, resp.StatusCode)
		}
		if strings.Contains(string(b), "<html") ||
			strings.Contains(string(b), "mt_deadbeef") {
			t.Errorf("%s %s: the answer is a page or echoes the key: %q",
				tc.method, tc.path, b)
		}
	}
}
