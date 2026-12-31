package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

func TestTokenIssueCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	var tok string
	code, out, errOut := execGuildhall(t, "token", "issue",
		"--member", "alice", "--ledger", path)
	if code != 0 {
		t.Fatalf("issue exit = %d, want 0", code)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, membertoken.Prefix) {
			tok = strings.TrimSpace(line)
		}
	}
	if tok == "" {
		t.Fatalf("issue printed no token: %q", out)
	}
	if !strings.Contains(errOut, path) {
		t.Fatalf(
			"issue stderr %q does not name the ledger %q — a wrong-directory "+
				"mint must be discoverable",
			errOut, path,
		)
	}

	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer led.Close()
	if m, ok := credstore.NewMemberTokens(led).Lookup(ctx, tok); !ok ||
		m != "alice" {
		t.Fatalf("lookup = %q, %v; want alice, true", m, ok)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if strings.Contains(string(b), tok) {
		t.Fatal("ledger holds the plaintext — hashes only, ever")
	}

	if exit, _, _ := execGuildhall(t, "token", "revoke", tok); exit != 2 {
		t.Fatalf("token revoke exit = %d, want 2 (the verb retired)", exit)
	}
}

func TestIdentifyOfWiring(t *testing.T) {
	ctx := context.Background()
	if identifyOf(nil, nil, nil, slog.Default()) != nil {
		t.Fatal("the dev loop (--auth=false) must keep the relay's default seam")
	}
	memberTokensPath := filepath.Join(t.TempDir(), "member-tokens.json")
	memberTokens, err := membertoken.CreateFile(memberTokensPath)
	if err != nil {
		t.Fatalf("create memberTokens: %v", err)
	}
	toksPath := filepath.Join(t.TempDir(), "api-tokens.json")
	apiKeys, err := apikey.CreateFile(toksPath)
	if err != nil {
		t.Fatalf("create tokens: %v", err)
	}
	if identifyOf(memberTokens, nil, nil, slog.Default()) != nil ||
		identifyOf(nil, apiKeys, nil, slog.Default()) != nil {
		t.Fatal("the seam runs only when both stores are open — half is not auth")
	}
	tok, err := apiKeys.Issue(ctx, "alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	key, err := memberTokens.Issue(ctx, "alice")
	if err != nil {
		t.Fatalf("issue key: %v", err)
	}
	ledPath := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, ledPath)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	identify := identifyOf(memberTokens, apiKeys, led, slog.Default())

	req, _ := http.NewRequest(
		http.MethodPost,
		"http://x/v1/chat/completions",
		nil,
	)
	req.Header.Set("Authorization", "Bearer "+tok)
	member, label, ok := identify(req)
	if !ok || member != "alice" || label != "laptop-openai" {
		t.Fatalf(
			"identify = %q, %q, %v; want alice, laptop-openai, true",
			member, label, ok,
		)
	}

	names, err := led.Members(ctx)
	if err != nil || len(names) != 2 ||
		names[0] != ledger.BoxMember || names[1] != "alice" {
		t.Fatalf("members = %v (err %v), want [common-box alice]", names, err)
	}
	req.Header.Del("Authorization")
	if _, _, ok := identify(req); ok {
		t.Fatal("a request with no token authenticated")
	}
	req.Header.Set("Authorization", "Bearer sk_unknown")
	if _, _, ok := identify(req); ok {
		t.Fatal("an unknown token authenticated")
	}

	req.Header.Set("Authorization", "Bearer "+key)
	if _, _, ok := identify(req); ok {
		t.Fatal("a member token authenticated the OpenAI surface")
	}
}

// TestIdentifyOfRefusesTheClubAccount pins the runtime backstop
// (#264): an API key that names the common box — one a legacy store
// or a seed file could carry — authenticates nowhere. The issuance
// doors refuse the name, so the row here is raw, but the seam that
// resolves a key to a member consults the flag and refuses it, the
// same fixed refusal and no oracle. An ordinary key resolves.
func TestIdentifyOfRefusesTheClubAccount(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })

	boxTok := "sk_" + strings.Repeat("ab", 32)
	if _, err := led.DB().Exec(
		"INSERT INTO api_keys (token_hash, member, label, issued)"+
			" VALUES (?, 'common-box', 'pi', '2026-01-01T00:00:00Z')",
		apikey.Fingerprint(boxTok),
	); err != nil {
		t.Fatalf("plant the box's key: %v", err)
	}
	identify := identifyOf(
		membertoken.NewMap(nil), credstore.NewAPIKeys(led), led,
		slog.Default(),
	)
	req, _ := http.NewRequest(
		http.MethodPost, "http://x/v1/chat/completions", nil,
	)
	req.Header.Set("Authorization", "Bearer "+boxTok)
	if member, _, ok := identify(req); ok {
		t.Fatalf("a key naming the club's account authenticated "+
			"as %q; want a refusal", member)
	}

	aliceTok, err := credstore.NewAPIKeys(led).Issue(ctx, "alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue alice's key: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+aliceTok)
	if member, _, ok := identify(req); !ok || member != "alice" {
		t.Fatalf("an ordinary key did not resolve: %q, %v", member, ok)
	}
}

func TestAuthedBootWithoutSeedsBoots(t *testing.T) {
	ctx := context.Background()
	ledgerPath := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, ledgerPath)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	cfg := serverCfg{addr: addr, ledgerPath: ledgerPath, auth: true}
	done := make(chan int, 1)
	go func() { done <- runServer(cfg) }()
	testutil.Poll(
		t,
		"the authed, unseeded hall to come up — the ledger is "+
			"the credential store, and no seed file is required",
		2*time.Second,
		func() bool {
			resp, err := http.Get("http://" + addr + "/v1/models")
			if err != nil {
				return false
			}
			_ = resp.Body.Close()
			return true
		},
	)

	resp, err := http.Get("http://" + addr + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unkeyed /v1/models = %d, want 401", resp.StatusCode)
	}
	// Stop the daemon like the shutdown tests do (#529): a
	// runServer left serving holds the process's signal handler,
	// and every later self-signal would start a second, concurrent
	// shutdown instead of reaching only its own daemon.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d, want 0", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon never exited on SIGTERM")
	}
}

func TestAuthedBootNeedsLedger(t *testing.T) {
	cfg := serverCfg{addr: "127.0.0.1:0", auth: true}
	if code := runServer(cfg); code != 1 {
		t.Fatalf(
			"exit = %d, want 1 — an authed guildhall without its ledger must "+
				"not boot",
			code,
		)
	}
}

func TestNodeDialUnchangedUnderAuth(t *testing.T) {
	tokensPath := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(
		tokensPath,
		[]byte(`{"n_a": "ntok_a_secret"}`),
		0o600,
	); err != nil {
		t.Fatalf("write tokens: %v", err)
	}
	idm, err := identity.OpenFile(tokensPath)
	if err != nil {
		t.Fatalf("open tokens: %v", err)
	}
	h := hub.New(hub.Config{Store: idm})
	memberTokensPath := filepath.Join(t.TempDir(), "member-tokens.json")
	memberTokens, err := membertoken.CreateFile(memberTokensPath)
	if err != nil {
		t.Fatalf("create memberTokens: %v", err)
	}
	toksPath := filepath.Join(t.TempDir(), "api-tokens.json")
	apiKeys, err := apikey.CreateFile(toksPath)
	if err != nil {
		t.Fatalf("create tokens: %v", err)
	}

	r := relay.New(
		relay.Config{
			Hub: h, Identify: identifyOf(memberTokens, apiKeys, nil, slog.Default()),
		},
	)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("/v1/chat/completions", r.Handler())
	mux.Handle("/v1/models", r.ModelsHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, srv.URL+"/node", nil)
	if err != nil {
		t.Fatalf("node dial: %v", err)
	}
	defer conn.CloseNow()
	hello, _ := protocol.Marshal(&protocol.Hello{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeHello,
			MID:  "n_1",
			TS:   time.Now().UTC(),
		},
		NodeID: "n_a", Token: "ntok_a_secret",
		Daemon: protocol.DaemonReport{
			Name:    "daemon",
			Version: "test",
			Engine:  "mock",
			OS:      "linux",
		},
	})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	typ, b, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageText {
		t.Fatalf("read welcome: %v", err)
	}
	msg, err := protocol.Decode(b)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := msg.(*protocol.Welcome); !ok {
		t.Fatalf("want welcome, got %T", msg)
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/chat/completions"},
		{http.MethodGet, "/v1/models"},
	} {
		req, _ := http.NewRequest(
			tc.method,
			srv.URL+tc.path,
			strings.NewReader("{}"),
		)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf(
				"%s %s: status %d, want 401",
				tc.method,
				tc.path,
				resp.StatusCode,
			)
		}
	}
}

func TestLinkBaseURLFollowsTLS(t *testing.T) {
	if got := linkBaseURL(":8093", "", false); got != "http://127.0.0.1:8093" {
		t.Fatalf("plain listener: %q", got)
	}
	if got := linkBaseURL(":8443", "", true); got != "https://127.0.0.1:8443" {
		t.Fatalf("tls listener: %q", got)
	}
	if got := linkBaseURL(
		":8443",
		"https://guild.example",
		true,
	); got != "https://guild.example" {
		t.Fatalf("the flag still wins: %q", got)
	}
}

func selfSignedCert(t *testing.T) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(
		rand.Reader,
		&tmpl,
		&tmpl,
		&key.PublicKey,
		key,
	)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	return certPEM, keyPEM
}

func TestTLSServesTheSameSurface(t *testing.T) {
	ctx := context.Background()
	certPEM, keyPEM := selfSignedCert(t)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	memberTokensPath := filepath.Join(dir, "member-tokens.json")
	memberTokens, err := membertoken.CreateFile(memberTokensPath)
	if err != nil {
		t.Fatalf("create memberTokens: %v", err)
	}
	toksPath := filepath.Join(dir, "api-tokens.json")
	apiKeys, err := apikey.CreateFile(toksPath)
	if err != nil {
		t.Fatalf("create tokens: %v", err)
	}
	tok, err := apiKeys.Issue(ctx, "alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	h := hub.New(hub.Config{})
	r := relay.New(
		relay.Config{
			Hub: h, Identify: identifyOf(memberTokens, apiKeys, nil, slog.Default()),
		},
	)
	mux := http.NewServeMux()
	mux.Handle("/v1/models", r.ModelsHandler())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.ServeTLS(ln, certPath, keyPath) }()
	t.Cleanup(func() { srv.Close() })

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}}
	url := "https://" + ln.Addr().String() + "/v1/models"
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET over tls: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unkeyed over tls: status %d, want 401", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET over tls with token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tokened over tls: status %d, want 200", resp.StatusCode)
	}
}
