package main

// The guildhall side of #115: the public pages mount on the real
// mux shapes — exact root for the front door, the proxy-prefix
// twins when the link base carries a path — and nothing else moves:
// wrong API paths keep their own answers. The pages' content and
// the approve route's HTML/plain split are pinned in internal/foyer.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/memberkey"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/servingtoken"
	"github.com/mcdonc/inferguild/protocol"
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
// names the prefix once (in -link-base), and both link.pending's
// URLs and the public mounts agree on it.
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
// it: node, the foyer routes at root and prefix, and an authed
// models route, so the wrong-API-path criterion is pinned against
// real handlers.
func startFrontMux(t *testing.T) (*hub.Hub, *httptest.Server) {
	t.Helper()
	h := hub.New(hub.Config{
		Tokens:      map[string]string{"n_t": "tok"},
		LinkBaseURL: "https://hall.example/guildhall",
	})
	keysPath := t.TempDir() + "/keys.json"
	keys, err := memberkey.CreateFile(keysPath)
	if err != nil {
		t.Fatalf("create keys: %v", err)
	}
	toksPath := t.TempDir() + "/api-tokens.json"
	toks, err := servingtoken.CreateFile(toksPath)
	if err != nil {
		t.Fatalf("create tokens: %v", err)
	}
	r := relay.New(relay.Config{
		Hub:      h,
		Identify: identifyOf(keys, toks, nil, slog.Default()),
	})
	base := "https://hall.example/guildhall"
	f := &foyer.Surface{
		Hub: h, Origin: base, Name: "Longhall",
	}
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mountFoyerSurface(mux, f, linkMountPrefix(base,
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
// (the reverse-proxy shape — the URL link.pending prints is the
// URL that renders); any other path keeps its old answer; the API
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

// TestLinkPageAndApproveThroughThePrefix walks the member journey
// the issue's e2e measured dead: the daemon prints a prefixed URL,
// the member opens it (the confirm form renders), presses yes, and
// the same session's next poll grants.
func TestLinkPageAndApproveThroughThePrefix(t *testing.T) {
	_, srv := startFrontMux(t)

	// The §2 opener on the real /node endpoint; link.pending's URL
	// carries the prefix the hub was configured with.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, srv.URL+"/node", nil)
	if err != nil {
		t.Fatalf("dial /node: %v", err)
	}
	send := func(msg protocol.Message) {
		b, merr := protocol.Marshal(msg)
		if merr != nil {
			t.Fatalf("marshal %T: %v", msg, merr)
		}
		if werr := conn.Write(ctx, websocket.MessageText, b); werr != nil {
			t.Fatalf("write %T: %v", msg, werr)
		}
	}
	recv := func() protocol.Message {
		_, b, rerr := conn.Read(ctx)
		if rerr != nil {
			t.Fatalf("read frame: %v", rerr)
		}
		m, derr := protocol.Decode(b)
		if derr != nil {
			t.Fatalf("decode frame: %v", derr)
		}
		return m
	}
	send(&protocol.LinkRequest{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkRequest,
			MID: "m_t", TS: time.Now().UTC(),
		},
	})
	p, ok := recv().(*protocol.LinkPending)
	if !ok {
		t.Fatalf("want link.pending, got %T", p)
	}
	if !strings.HasPrefix(
		p.URL,
		"https://hall.example/guildhall/link/",
	) {
		t.Fatalf("link.pending url = %q, want the prefixed base", p.URL)
	}

	// The printed URL's path renders the confirm page through the
	// prefix mount.
	resp, body := frontGet(t, srv, "/guildhall/link/"+p.Code)
	if resp.StatusCode != http.StatusOK ||
		!strings.Contains(
			body,
			`action="/guildhall/link/`+p.Code+`/approve"`,
		) {
		t.Fatalf(
			"confirm page: %d, want the form with the prefixed action",
			resp.StatusCode,
		)
	}

	// Press yes: the browser POST lands on the prefixed approve
	// route and renders the granted page.
	req, err := http.NewRequest(
		http.MethodPost,
		srv.URL+"/guildhall/link/"+p.Code+"/approve",
		strings.NewReader("member=alice"),
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "text/html")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != http.StatusOK ||
		!strings.Contains(string(b2), "this machine is on the guild") {
		t.Fatalf(
			"approve: %d %q, want the granted page",
			resp2.StatusCode, b2,
		)
	}

	// The approval landed in the hub: the session's poll grants.
	send(&protocol.LinkPoll{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkPoll,
			MID: "m_p", TS: time.Now().UTC(),
		},
	})
	if _, ok := recv().(*protocol.LinkGranted); !ok {
		t.Fatal("the click-flow approval did not grant")
	}
	conn.Close(websocket.StatusNormalClosure, "done")
}
