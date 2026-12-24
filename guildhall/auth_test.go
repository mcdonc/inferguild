package main

// The guildhall-side half of issue #53: the operator CLI's token mint
// (issue/revoke against the member-tokens file), the Identify wiring's
// ledger ensure, the boot rule that an authed guildhall names its
// member-tokens file, and the pinned fact that the /node dial — the #20
// node-token path — never learned about member tokens.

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
	"github.com/mcdonc/inferguild/protocol"
)

// captureStdout runs fn with stdout (and stderr) through pipes and
// returns what the fn printed, the runLink/token CLI capture pattern.
func captureOutput(t *testing.T, fn func()) string {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	re, we, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = w, we
	fn()
	os.Stdout, os.Stderr = oldOut, oldErr
	w.Close()
	we.Close()
	var buf strings.Builder
	bufA := make([]byte, 4096)
	for {
		n, err := r.Read(bufA)
		buf.Write(bufA[:n])
		if err != nil {
			break
		}
	}
	for {
		n, err := re.Read(bufA)
		buf.Write(bufA[:n])
		if err != nil {
			break
		}
	}
	return buf.String()
}

// TestTokenIssueCLI pins the operator's mint: issue prints the
// plaintext once (the file holds only its hash), a fresh store
// resolves it, revoke deletes it, a second revoke of the same key
// fails loudly.
func TestTokenIssueCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	var tok string
	out := captureOutput(t, func() {
		if exit := runToken(captureLog(),
			[]string{"issue", "--member", "alice", "--ledger", path},
		); exit != 0 {
			t.Fatalf("issue exit = %d, want 0", exit)
		}
	})
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, membertoken.Prefix) {
			tok = strings.TrimSpace(line)
		}
	}
	if tok == "" {
		t.Fatalf("issue printed no token: %q", out)
	}
	if !strings.Contains(out, path) {
		t.Fatalf(
			"issue output %q does not name the ledger %q — a wrong-directory "+
				"mint must be discoverable",
			out, path,
		)
	}
	// The ledger's view resolves the printed token.
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer led.Close()
	if m, ok := credstore.NewMemberTokens(led).Lookup(tok); !ok ||
		m != "alice" {
		t.Fatalf("lookup = %q, %v; want alice, true", m, ok)
	}
	// The ledger file holds the hash, never the plaintext.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if strings.Contains(string(b), tok) {
		t.Fatal("ledger holds the plaintext — hashes only, ever")
	}
	// The plaintext revoke is gone (#186): the founder never holds
	// the token, so the verb must not pretend to.
	if exit := runToken(discardLog(), []string{"revoke", tok}); exit != 2 {
		t.Fatalf("token revoke exit = %d, want 2 (the verb retired)", exit)
	}
}

// TestIdentifyOfWiring pins the seam main builds (#133): nil stores
// (the dev loop) return nil — the relay's "dev" default stays, and
// it needs both files, the gate running only when both stores exist;
// a token's member is ensured in the ledger on first request, so
// the metering row and the debit leg never name a ghost; the token's
// label rides out beside the member; a member token — the account
// root — resolves to nothing on this surface; a missing or unknown
// token resolves to nothing.
func TestIdentifyOfWiring(t *testing.T) {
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
	tok, err := apiKeys.Issue("alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	key, err := memberTokens.Issue("alice")
	if err != nil {
		t.Fatalf("issue key: %v", err)
	}
	ledPath := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ledPath)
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
	// The ensure ran: the account the row will name exists — and the
	// club's account is in the list from the first open (#264).
	names, err := led.Members()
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
	// The member token is the account root: it opens /account and the
	// approval route, never the OpenAI surface (#133).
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
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	// Plant the box's key the way a pre-gate store would carry it.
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
	// An ordinary member's key resolves, flag or no flag.
	aliceTok, err := credstore.NewAPIKeys(led).Issue("alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue alice's key: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+aliceTok)
	if member, _, ok := identify(req); !ok || member != "alice" {
		t.Fatalf("an ordinary key did not resolve: %q, %v", member, ok)
	}
}

// TestAuthedBootWithoutSeedsBoots pins the post-#232 boot rule:
// auth on, no seed files — the ledger alone carries every
// credential, so the hall boots and serves. The pre-#232 shape
// refused the boot without two JSON files; the stores live in the
// ledger now.
func TestAuthedBootWithoutSeedsBoots(t *testing.T) {
	ledgerPath := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ledgerPath)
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
	var up bool
	for i := 0; i < 100; i++ {
		if _, err := http.Get("http://" + addr + "/v1/models"); err == nil {
			up = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !up {
		t.Fatal("the authed, unseeded hall never came up — the ledger is " +
			"the credential store, and no seed file is required")
	}
	// An unkeyed request is refused: auth on means the ledger's
	// (empty) key table answers, not an open door.
	resp, err := http.Get("http://" + addr + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unkeyed /v1/models = %d, want 401", resp.StatusCode)
	}
}

// TestAuthedBootNeedsLedger pins the one hard boot rule left: auth
// on with no ledger is a boot failure — with no store there is
// nobody to authenticate.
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

// TestNodeDialUnchangedUnderAuth pins the two-credentials rule at
// the mux: the node dial authenticates by its node token exactly as
// #20 built it — no member token anywhere in the exchange — while the
// client surface beside it refuses unkeyed requests.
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
	// The client surface runs the real seam — an authed Identify
	// with nobody issued a token: every unkeyed request is refused.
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

	// The node dial: no Authorization header at all, and the §1
	// handshake completes on the node token alone.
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

	// Beside it, the client surface refuses the unkeyed.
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

// TestLinkBaseURLFollowsTLS pins the scheme: a TLS listener
// derives https bases — the stamped installer one-liner and the
// deprecated link.pending url must name a scheme a visitor can
// reach.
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

// selfSignedCert mints one in-memory cert pair, PEM-encoded — the
// files the operator points --tls-cert/--tls-key at.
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

// TestTLSServesTheSameSurface pins the listener: the flag pair is
// two files, served in the runServer order (cert, then key), and
// the same mux answers over https — the member-token gate included.
// TLS changes the transport, never the auth posture.
func TestTLSServesTheSameSurface(t *testing.T) {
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
	tok, err := apiKeys.Issue("alice", "laptop-openai")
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
	go srv.ServeTLS(
		ln,
		certPath,
		keyPath,
	) //nolint:errcheck — the test reads through the client
	t.Cleanup(func() { srv.Close() })

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		}, // a self-signed test cert, verified nowhere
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
