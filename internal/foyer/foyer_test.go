package foyer_test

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

func startFoyer(
	t *testing.T,
	mutate func(*hub.Config),
	build func(h *hub.Hub) *foyer.Surface,
) (*hub.Hub, *httptest.Server) {
	t.Helper()
	cfg := hub.Config{}
	if mutate != nil {
		mutate(&cfg)
	}
	h := hub.New(cfg)
	mux := http.NewServeMux()
	f := build(h)
	mux.Handle("/node", h.Handler())
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		h.Close()
		srv.Close()
	})
	return h, srv
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}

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

type linkDial struct {
	t    *testing.T
	conn *websocket.Conn
	ctx  context.Context
}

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
			Name: "daemon", Version: "test",
			Engine: "mock b0", OS: "linux",
		},
	})
	if _, ok := c.recv().(*protocol.Welcome); !ok {
		t.Fatal("the node dial got no welcome")
	}
	return c
}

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

func TestFrontDoorRendersTheGuild(t *testing.T) {
	cat, _ := fixtureCatalog(t)
	f := &foyer.Surface{
		Hub:      hub.New(hub.Config{}),
		Catalog:  cat,
		Origin:   "https://hall.example",
		Name:     "Long<hall>&Co",
		Releases: true,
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
		"not yours to listen to",
		"Membership is by invite",
		"https://hall.example/v1",
		"curl -fsSL https://hall.example/release/guild-$(uname -s",
		`<a href="https://hall.example/release/">https://hall.example/release/</a>`,

		"Share it, if you like",
		"mock-8b-q4",
		"<td>mock-8b-q4</td><td>0</td><td>0</td>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	v1 := strings.Index(body, "Point any OpenAI-compatible app")
	gpu := strings.Index(body, "Have a machine with a graphics card")
	if v1 < 0 || gpu < 0 || v1 > gpu {
		t.Errorf("the /v1 item (index %d) must come before "+
			"the GPU item (index %d)", v1, gpu)
	}
	if strings.Contains(body, "Your engine stays yours") {
		t.Error("the page still carries the retired engine line")
	}
}

func TestFrontDoorContentType(t *testing.T) {
	f := &foyer.Surface{Hub: hub.New(hub.Config{}), Name: "hall"}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Type"); got !=
		"text/html; charset=utf-8" {
		t.Errorf("content type %q, want text/html; charset=utf-8", got)
	}
}

func TestFrontDoorDegradesHonestly(t *testing.T) {
	f := &foyer.Surface{Hub: hub.New(hub.Config{}), Name: "hall",
		Origin: "not a url"}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, body := get(t, srv.URL+"/")
	for _, want := range []string{
		"Membership is by invite",
		"answer for who you bring",
		"Share it, if you like",
		"Ask the founder for the install command",
		"serves nothing right now",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Contains(body, "guild.sh") {
		t.Error("no installer, yet the page pointed at /guild.sh")
	}
}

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

func TestFrontDoorNoReleaseChannel(t *testing.T) {
	f := &foyer.Surface{
		Hub:      hub.New(hub.Config{}),
		Origin:   "https://hall.example",
		Name:     "hall",
		Releases: false,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, body := get(t, srv.URL+"/")
	if strings.Contains(body, "curl -fsSL") {
		t.Error("no release channel, yet the page printed a fetch line")
	}
	if strings.Contains(body, `<a href="https://hall.example/release/">`) {
		t.Error("no release channel, yet the page printed a release index link")
	}
	if !strings.Contains(body, "Ask the founder for the install command") {
		t.Error("the no-channel page lost the ask-the-founder line")
	}

	if !strings.Contains(body, "https://hall.example/v1") {
		t.Error("no release channel, yet the /v1 pointer lost the concrete URL")
	}
}

func TestFrontDoorUnstampableOrigin(t *testing.T) {
	f := &foyer.Surface{
		Hub:    hub.New(hub.Config{}),
		Origin: "https://hall.example/$(reboot)",
		Name:   "hall",
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", f.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, body := get(t, srv.URL+"/")
	if strings.Contains(body, "$(reboot)") {
		t.Error("the unstampable base reached the page")
	}
	if strings.Contains(body, "curl -fsSL") {
		t.Error("an unstampable origin still rendered an install line")
	}
}

func TestFrontDoorPulseCountsHotNodes(t *testing.T) {
	cat, digest := fixtureCatalog(t)
	h, srv := startFoyer(t,
		func(cfg *hub.Config) {
			cfg.Tokens = map[string]string{"n_t": "tok"}
		},
		func(h *hub.Hub) *foyer.Surface {
			return &foyer.Surface{
				Hub: h, Catalog: cat, Name: "hall",
				Origin: "https://hall.example",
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
