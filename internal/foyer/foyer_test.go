package foyer_test

// The foyer's own tests (issue #115): the front door renders what
// the process holds and escapes what the operator typed; the link
// page confirms a live code and refuses a dead one at the approve
// route's statuses; the wrapped approve POST gives browsers the
// HTML outcome and every other client the hub's plain-text answer.
// The route shapes (exact root, the proxy-prefix twins) are pinned
// in guildhall's front tests, where main's mounts live.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// fixtureCatalog opens a real Book of Rates over a temp file — one
// model (mock-8b-q4), the same shape the catalog tests fixture —
// and returns it beside the digest an ad for that model must name.
func fixtureCatalog(t *testing.T) (*catalog.Service, string) {
	t.Helper()
	doc := catalog.Document{
		Version: 1,
		Models: []protocol.ModelEntry{{
			ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
			Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			TierMin: "t1",
			Files: []protocol.ModelFile{{
				Name:   "mock-8b-q4.gguf",
				SHA256: strings.Repeat("9f2c", 16),
				Bytes:  1048576,
				URL:    "https://hall.example/w/mock-8b-q4.gguf",
			}},
		}},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	keyPath := filepath.Join(dir, "key.pem")
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	s, err := catalog.Open(catalog.Config{
		Path: path, KeyPath: keyPath,
	})
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	digest, ok := catalog.ManifestDigest(&doc.Models[0])
	if !ok {
		t.Fatal("the fixture entry names no digest")
	}
	return s, digest
}

// startFoyer mounts /node and the three public routes the way main
// does, and returns the hub and the server. mutate adjusts the hub
// config before New; build returns the surface over it.
func startFoyer(
	t *testing.T,
	mutate func(*hub.Config),
	build func(h *hub.Hub) *foyer.Surface,
) (*hub.Hub, *httptest.Server) {
	t.Helper()
	cfg := hub.Config{LinkBaseURL: "https://hall.example"}
	if mutate != nil {
		mutate(&cfg)
	}
	h := hub.New(cfg)
	mux := http.NewServeMux()
	f := build(h)
	mux.Handle("/node", h.Handler())
	mux.Handle("GET /{$}", f.FrontHandler())
	mux.Handle("GET /link/{code}", f.LinkPageHandler())
	mux.Handle("POST /link/{code}/approve", f.ApproveHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		h.Close()
		srv.Close()
	})
	return h, srv
}

// get fetches one URL and returns status and body.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil) //nolint:noctx // test
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	// The pages are the browser shape: an Accept that prefers HTML.
	// A plain http.Get would now read as the machine client and get
	// JSON back from the routes that serve both (the invite page,
	// issue #157).
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(b)
}

// postForm posts one form with an explicit Accept header — the
// header is the seam the HTML/plain split reads.
func postForm(
	t *testing.T,
	url string,
	accept string,
	form map[string][]string,
) (int, string) {
	t.Helper()
	body := ""
	for k, vs := range form {
		for _, v := range vs {
			if body != "" {
				body += "&"
			}
			body += k + "=" + v
		}
	}
	req, err := http.NewRequest(
		http.MethodPost, url, strings.NewReader(body),
	)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(b)
}

// linkDial is one beadle stand-in on the linking or node dial.
type linkDial struct {
	t    *testing.T
	conn *websocket.Conn
	ctx  context.Context
}

// dialWS opens the raw websocket and wraps it.
func dialWS(t *testing.T, srvURL string) *linkDial {
	t.Helper()
	ctx, cancel := context.WithTimeout(
		context.Background(), 5*time.Second,
	)
	conn, _, err := websocket.Dial(ctx, srvURL+"/node", nil)
	if err != nil {
		cancel()
		t.Fatalf("dial /node: %v", err)
	}
	t.Cleanup(func() {
		conn.Close(websocket.StatusNormalClosure, "done")
		cancel()
	})
	return &linkDial{t: t, conn: conn, ctx: ctx}
}

// send marshals and writes one frame.
func (c *linkDial) send(msg protocol.Message) {
	c.t.Helper()
	b, err := protocol.Marshal(msg)
	if err != nil {
		c.t.Fatalf("marshal %T: %v", msg, err)
	}
	if err := c.conn.Write(
		c.ctx, websocket.MessageText, b,
	); err != nil {
		c.t.Fatalf("write %T: %v", msg, err)
	}
}

// recv reads one frame and decodes it.
func (c *linkDial) recv() protocol.Message {
	c.t.Helper()
	_, b, err := c.conn.Read(c.ctx)
	if err != nil {
		c.t.Fatalf("read frame: %v", err)
	}
	m, err := protocol.Decode(b)
	if err != nil {
		c.t.Fatalf("decode frame: %v", err)
	}
	return m
}

// openLink runs §2's opener and returns the pending code.
func openLink(t *testing.T, srvURL string) string {
	t.Helper()
	code, _ := openLinkSession(t, srvURL)
	return code
}

// openLinkSession runs §2's opener and returns the pending code
// beside its dial, for tests that poll the same session.
func openLinkSession(
	t *testing.T,
	srvURL string,
) (string, *linkDial) {
	t.Helper()
	c := dialWS(t, srvURL)
	c.send(&protocol.LinkRequest{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkRequest,
			MID: "m_t", TS: time.Now().UTC(),
		},
	})
	p, ok := c.recv().(*protocol.LinkPending)
	if !ok {
		t.Fatalf("want link.pending, got %T", p)
	}
	return p.Code, c
}

// dialNode authenticates the node dial and waits out the welcome.
func dialNode(t *testing.T, srvURL, nodeID, token string) *linkDial {
	t.Helper()
	c := dialWS(t, srvURL)
	c.send(&protocol.Hello{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeHello,
			MID: "m_h", TS: time.Now().UTC(),
		},
		NodeID: nodeID,
		Token:  token,
		Daemon: protocol.DaemonReport{
			Name: "beadle", Version: "test",
			Engine: "mock b0", OS: "linux",
		},
	})
	if _, ok := c.recv().(*protocol.Welcome); !ok {
		t.Fatal("the node dial got no welcome")
	}
	return c
}

// testAd builds a capacity advertisement the hub accepts.
func testAd(state string) *protocol.Capacity {
	return &protocol.Capacity{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeCapacity,
			MID: "m_c", TS: time.Now().UTC(),
		},
		State: state,
		GPU: protocol.GPUReport{
			Name:        "Test GPU",
			Backend:     "cpu",
			MemoryModel: protocol.MemoryModelDiscrete,
			VRAMTotalMB: 100,
			VRAMFreeMB:  50,
		},
		Bench: map[string]float64{"mock-8b-q4_tok_s": 31},
		Models: []protocol.ModelSlot{{
			ID:        "mock-8b-q4",
			Assurance: protocol.AssuranceDeclared,
			SlotsFree: 2,
		}},
		Queue: protocol.QueueReport{Depth: 2},
		Tiers: []string{"open"},
	}
}

// waitFor spins until cond holds or the deadline passes.
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the condition never held")
}

// TestFrontDoorRendersTheGuild pins the page's content and its
// escaping: the name, the one sentence, the house rules, the
// pointers with the stamped origin, and the pulse's honest zeros.
func TestFrontDoorRendersTheGuild(t *testing.T) {
	cat, _ := fixtureCatalog(t)
	f := &foyer.Surface{
		Hub:       hub.New(hub.Config{}),
		Catalog:   cat,
		Origin:    "https://hall.example",
		Name:      "Long<hall>&Co",
		Installer: true,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	status, body := get(t, srv.URL+"/")
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}
	for _, want := range []string{
		"Long&lt;hall&gt;&amp;Co",
		"friends' guild sharing GPU time",
		"be fair",
		"don't be a creep",
		"nobody here gets paid",
		"contribute hardware, not accounts",
		"Membership is by invite",
		"curl -fsSL https://hall.example/beadle.sh",
		"mock-8b-q4",
		"<td>mock-8b-q4</td><td>0</td><td>0</td>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
}

// TestFrontDoorContentType pins the page's media type: a browser
// must render it as HTML, never sniff it into something else.
func TestFrontDoorContentType(t *testing.T) {
	f := &foyer.Surface{Hub: hub.New(hub.Config{}), Name: "hall"}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Type"); got !=
		"text/html; charset=utf-8" {
		t.Errorf("content type %q, want text/html; charset=utf-8", got)
	}
}

// TestFrontDoorDegradesHonestly pins the pointer fallbacks: no key
// store, no installer, no catalog — the page says so instead of
// pointing at routes this guildhall does not serve.
func TestFrontDoorDegradesHonestly(t *testing.T) {
	f := &foyer.Surface{Hub: hub.New(hub.Config{}), Name: "hall"}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, body := get(t, srv.URL+"/")
	for _, want := range []string{
		"Membership is by invite",
		"answer for who you bring",
		"Ask the founder for the install command",
		"serves nothing right now",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Contains(body, "beadle.sh") {
		t.Error("no installer, yet the page pointed at /beadle.sh")
	}
}

// TestEmptyCatalogRendersTheSentence pins the honest nothing when
// the Book of Rates is open but lists no models: a sentence, not a
// header over an empty table.
func TestEmptyCatalogRendersTheSentence(t *testing.T) {
	f := &foyer.Surface{
		Hub:     hub.New(hub.Config{}),
		Catalog: emptyCatalog(t),
		Name:    "hall",
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, body := get(t, srv.URL+"/")
	if !strings.Contains(body, "serves nothing right now") {
		t.Errorf("empty catalog: no honest sentence: %s", body)
	}
	if strings.Contains(body, "<table") {
		t.Errorf("empty catalog still rendered a table: %s", body)
	}
}

// emptyCatalog opens a Book of Rates that holds zero models — the
// version gate accepts it, the served list is empty.
func emptyCatalog(t *testing.T) *catalog.Service {
	t.Helper()
	doc := catalog.Document{Version: 1}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	keyPath := filepath.Join(dir, "key.pem")
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	s, err := catalog.Open(catalog.Config{Path: path, KeyPath: keyPath})
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	return s
}

// TestFrontDoorUnstampableOrigin pins the one-liner's stamp guard:
// a shell-unsafe base never reaches the page — the same rule
// InstallerHandler applies to the script itself.
func TestFrontDoorUnstampableOrigin(t *testing.T) {
	f := &foyer.Surface{
		Hub:       hub.New(hub.Config{}),
		Origin:    "https://hall.example/$(reboot)",
		Name:      "hall",
		Installer: true,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, body := get(t, srv.URL+"/")
	if strings.Contains(body, "$(reboot)") {
		t.Error("the unstampable base reached the page")
	}
	if !strings.Contains(body, "&lt;your-guildhall-url&gt;/beadle.sh") {
		t.Error("the one-liner kept no placeholder")
	}
}

// TestFrontDoorPulseCountsHotNodes pins the live table: a connected
// node advertising the cataloged model under its manifest digest —
// active, with its queue depth — makes the row read one hot node
// and the queue it reports.
func TestFrontDoorPulseCountsHotNodes(t *testing.T) {
	cat, digest := fixtureCatalog(t)
	h, srv := startFoyer(t,
		func(cfg *hub.Config) {
			cfg.Tokens = map[string]string{"n_t": "tok"}
		},
		func(h *hub.Hub) *foyer.Surface {
			return &foyer.Surface{
				Hub: h, Catalog: cat, Name: "hall",
				Origin:    "https://hall.example",
				Installer: true,
			}
		},
	)

	c := dialNode(t, srv.URL, "n_t", "tok")
	ad := testAd(protocol.NodeStateActive)
	ad.Models[0].Digest = digest
	ad.Queue.Depth = 2
	c.send(ad)
	waitFor(t, 2*time.Second, func() bool {
		n, ok := h.Get("n_t")
		return ok && n.State == protocol.NodeStateActive
	})

	status, body := get(t, srv.URL+"/")
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}
	for _, want := range []string{
		"<td>mock-8b-q4</td>",
		"<td>1</td>",
		"<td>2</td>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("pulse row lacks %q", want)
		}
	}
}

// TestLinkPageConfirmAndRefusal pins the confirm page's three
// answers: a live code renders the form with the code shown and the
// approve action; an expired code is a 410 refusal; an unknown one
// is a 404 refusal — the statuses the approve route answers.
func TestLinkPageConfirmAndRefusal(t *testing.T) {
	_, srv := startFoyer(t,
		func(cfg *hub.Config) { cfg.LinkCodeTTL = 30 * time.Millisecond },
		func(h *hub.Hub) *foyer.Surface {
			return &foyer.Surface{Hub: h, Name: "hall"}
		},
	)

	status, body := get(t, srv.URL+"/link/NOPE-0000")
	if status != http.StatusNotFound {
		t.Fatalf("unknown code: status %d, want 404", status)
	}
	if !strings.Contains(body, "unknown or was already used") {
		t.Errorf("unknown-code refusal says the wrong thing: %s", body)
	}

	// A code outside the minted shape was never minted: the page
	// refuses it without rendering a form around the forged bytes.
	status, body = get(t, srv.URL+"/link/a%2Fb")
	if status != http.StatusNotFound ||
		strings.Contains(body, "<form") {
		t.Errorf("forged code: %d, want the bare refusal", status)
	}
	status, body = postForm(
		t, srv.URL+"/link/a%2Fb/approve", "text/html",
		map[string][]string{"member": {"mallory"}},
	)
	if status != http.StatusNotFound ||
		strings.Contains(body, "<form") {
		t.Errorf("forged approve: %d, want the bare refusal", status)
	}

	code := openLink(t, srv.URL)

	status, body = get(t, srv.URL+"/link/"+code)
	if status != http.StatusOK {
		t.Fatalf("live code: status %d, want 200", status)
	}
	for _, want := range []string{
		"yes, that's my machine",
		`<code>` + code + `</code>`,
		`action="/link/` + code + `/approve"`,
		`<input name="member" required>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("confirm form lacks %q", want)
		}
	}

	time.Sleep(60 * time.Millisecond)
	status, body = get(t, srv.URL+"/link/"+code)
	if status != http.StatusGone {
		t.Fatalf("expired code: status %d, want 410", status)
	}
	if !strings.Contains(body, "expired") {
		t.Errorf("expired-code refusal says the wrong thing: %s", body)
	}
}

// TestLinkActionCarriesTheProxyPrefix pins the form action's shape:
// the surface stamped with a mount prefix (mountFoyerSurface's
// stamp, the guildhall's own derivation) builds the action from
// that prefix — even when the prefix itself contains "/link/",
// the case request-path sniffing gets wrong.
func TestLinkActionCarriesTheProxyPrefix(t *testing.T) {
	h := hub.New(hub.Config{})
	t.Cleanup(h.Close)
	f := &foyer.Surface{Hub: h, Name: "hall", Prefix: "/my/link/hall"}
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("GET /my/link/hall/link/{code}", f.LinkPageHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	code := openLink(t, srv.URL)
	status, body := get(t, srv.URL+"/my/link/hall/link/"+code)
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}
	want := `action="/my/link/hall/link/` + code + `/approve"`
	if !strings.Contains(body, want) {
		t.Errorf("prefixed action wrong: want %q in %s", want, body)
	}
	if !strings.Contains(body, `href="/my/link/hall/style.css"`) {
		t.Errorf("prefixed href wrong: %s", body)
	}
}

// TestApproveHTMLForBrowsersPlainTextForTheCLI pins the wrapped
// approve route's split: an Accept header that prefers text/html
// gets the outcome page (granted, expired, unknown, empty member),
// and a headerless POST — the CLI's shape — gets the hub's
// plain-text answer untouched.
func TestApproveHTMLForBrowsersPlainTextForTheCLI(t *testing.T) {
	_, srv := startFoyer(t,
		func(cfg *hub.Config) { cfg.LinkCodeTTL = 30 * time.Millisecond },
		func(h *hub.Hub) *foyer.Surface {
			return &foyer.Surface{Hub: h, Name: "hall"}
		},
	)
	approve := func(code, accept string, form map[string][]string) (
		int, string,
	) {
		return postForm(
			t, srv.URL+"/link/"+code+"/approve", accept, form,
		)
	}

	// Unknown code, both skins, at the route's statuses.
	status, body := approve("NOPE-0000", "", map[string][]string{
		"member": {"alice"},
	})
	if status != http.StatusNotFound ||
		!strings.Contains(body, "unknown or spent link code") {
		t.Errorf("plain unknown: %d %q", status, body)
	}
	status, body = approve("NOPE-0000", "text/html", map[string][]string{
		"member": {"alice"},
	})
	if status != http.StatusNotFound ||
		!strings.Contains(body, "unknown or was already used") {
		t.Errorf("html unknown: %d %q", status, body)
	}

	// Live code, empty member, browser skin: the form again, with
	// the complaint, at the input's own 400.
	code := openLink(t, srv.URL)
	status, body = approve(code, "text/html", nil)
	if status != http.StatusBadRequest ||
		!strings.Contains(body, "type your member name") ||
		!strings.Contains(body, `action="/link/`+code+`/approve"`) {
		t.Errorf("html empty member: %d %q", status, body)
	}

	// The browser's yes: the granted page — and it records like the
	// CLI's POST does, which the poll's grant below proves.
	status, body = approve(code, "text/html", map[string][]string{
		"member": {"alice"},
	})
	if status != http.StatusOK ||
		!strings.Contains(body, "this machine is on the guild") ||
		!strings.Contains(body, "alice") {
		t.Errorf("html granted: %d %q", status, body)
	}

	// Expired, browser skin: 410 and the honest refusal.
	code2 := openLink(t, srv.URL)
	time.Sleep(60 * time.Millisecond)
	status, body = approve(code2, "text/html", map[string][]string{
		"member": {"alice"},
	})
	if status != http.StatusGone ||
		!strings.Contains(body, "expired") {
		t.Errorf("html expired: %d %q", status, body)
	}

	// The CLI's shape, on a fresh link: plain text, byte-identical
	// to the hub route's own answer — and the session's poll grants,
	// proving the wrapper's delegation recorded the approval.
	code3, c3 := openLinkSession(t, srv.URL)
	status, body = approve(code3, "", map[string][]string{
		"member": {"bob"},
	})
	if status != http.StatusOK ||
		body != "approved: bob may now poll\n" {
		t.Errorf("plain granted: %d %q", status, body)
	}
	c3.send(&protocol.LinkPoll{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkPoll,
			MID: "m_p", TS: time.Now().UTC(),
		},
	})
	if _, ok := c3.recv().(*protocol.LinkGranted); !ok {
		t.Error("the plain approval did not grant the session")
	}
}

// TestStylesheetHrefCarriesThePrefix pins the layout's asset rule:
// the pages carry the surface's mount prefix on the stylesheet
// href, so a prefix-keeping proxy needs no rewrite rule for it.
func TestStylesheetHrefCarriesThePrefix(t *testing.T) {
	h := hub.New(hub.Config{})
	t.Cleanup(h.Close)
	f := &foyer.Surface{Hub: h, Name: "hall", Prefix: "/guildhall"}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	mux.Handle("GET /guildhall/{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, body := get(t, srv.URL+"/")
	if !strings.Contains(body, `href="/guildhall/style.css"`) {
		t.Errorf("root render lacks the prefixed href: %s", body)
	}
	_, body = get(t, srv.URL+"/guildhall/")
	if !strings.Contains(body, `href="/guildhall/style.css"`) {
		t.Errorf("prefixed render lacks the prefixed href: %s", body)
	}
}
