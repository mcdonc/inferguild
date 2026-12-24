package main

// The guildhall side of #115: the public pages mount on the real
// mux shapes — exact root for the front door, the proxy-prefix
// twin when the link base carries a path — and nothing else moves:
// wrong API paths keep their own answers. The pages' content is
// pinned in internal/foyer; the member pages are retracted (#158)
// and their routes are pinned absent here.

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

// linkMountPrefixCases pins the prefix derivation: the link base's
// own path is the public pages' second mount point, its trailing
// slash is trimmed, and a base without a path mounts nothing.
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
	// Dot segments resolve, they never survive as dots.
	"https://host/a/../b": "/b",
}

// TestLinkMountPrefix pins the derivation table above: the operator
// names the prefix once (in --link-base), and the public mounts
// agree on it.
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

// startFrontMux builds the public surface the way runServer wires
// it: node, the foyer routes at root and prefix, the account and
// member routes, and an authed models route, so the wrong-API-path
// criterion — and the retraction's 404s — are pinned against real
// handlers. No ledger mounts: the routes that need one refuse with
// their own 503, which is beside this test's point.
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
	mountAccountSurface(mux, idm, nil, h, -100)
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

// frontGet fetches one path without following redirects.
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

// TestFrontDoorMountsExactRootAndPrefix pins the mount shape: the
// front door renders at / and under the link base's path prefix
// (the reverse-proxy shape — the pages render under the prefix
// with no rewrite rule); any other path keeps its old answer; the API
// surface stays authed.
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

	// The API surface does not move: unauthed models still 401s its
	// JSON, and paths nobody serves still 404.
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

	// The pages' stylesheet (#142) mounts at the root and under
	// the prefix, the same two ways the pages do. (The ETag/304
	// behavior itself is pinned in internal/web's own tests.)
	for _, path := range []string{"/style.css", "/guildhall/style.css"} {
		resp, _ = frontGet(t, srv, path)
		if resp.StatusCode != http.StatusOK ||
			resp.Header.Get("Content-Type") != "text/css; charset=utf-8" {
			t.Errorf("GET %s: %d %q, want the stylesheet",
				path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}

	// The front door is exact-root only: POSTing to it is a 405,
	// the mux pattern's own answer.
	resp, err := http.Post(srv.URL+"/", "text/plain",
		strings.NewReader("")) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /: %d, want 405", resp.StatusCode)
	}
}

// TestRetiredMemberRoutesAnswerNothing pins the retraction (#158):
// the confirm page, the capability approve route, and the account
// page are unmounted — the mux's plain 404 is the whole answer, no
// HTML and no member name in it.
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
