package main

// The guildhall-side half of issue #53: the operator CLI's key mint
// (issue/revoke against the keys file), the Identify wiring's
// ledger ensure, the boot rule that an authed guildhall names its
// keys file, and the pinned fact that the /node dial — the #20
// node-token path — never learned about member keys.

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

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberkey"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/servingtoken"
	"github.com/mcdonc/inferguild/protocol"
)

// captureStdout runs fn with stdout (and stderr) through pipes and
// returns what the fn printed, the runLink/key CLI capture pattern.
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

// TestKeyIssueRevokeCLI pins the operator's mint: issue prints the
// plaintext once (the file holds only its hash), a fresh store
// resolves it, revoke deletes it, a second revoke of the same key
// fails loudly.
func TestKeyIssueRevokeCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	var key string
	out := captureOutput(t, func() {
		if exit := runKey(
			[]string{"issue", "--member", "alice", "--keys", path},
		); exit != 0 {
			t.Fatalf("issue exit = %d, want 0", exit)
		}
	})
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, memberkey.Prefix) {
			key = strings.TrimSpace(line)
		}
	}
	if key == "" {
		t.Fatalf("issue printed no key: %q", out)
	}
	if !strings.Contains(out, path) {
		t.Fatalf(
			"issue output %q does not name the store %q — a wrong-directory mint "+
				"must be discoverable",
			out,
			path,
		)
	}
	// The server's view of the file resolves the printed key.
	srv, err := memberkey.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if m, ok := srv.Lookup(key); !ok || m != "alice" {
		t.Fatalf("lookup = %q, %v; want alice, true", m, ok)
	}
	// And the file the CLI wrote is 0600, plaintext-free.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("keys file permissions = %v; want 0600", fi.Mode().Perm())
	}
	if b, err := os.ReadFile(path); err != nil ||
		strings.Contains(string(b), key) {
		t.Fatalf(
			"keys file holds the plaintext (err %v) — hashes only, ever",
			err,
		)
	}

	out = captureOutput(t, func() {
		if exit := runKey([]string{"revoke", key, "--keys", path}); exit != 0 {
			t.Fatalf("revoke exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "revoked") {
		t.Fatalf("revoke output %q does not say so", out)
	}
	if _, ok := srv.Lookup(key); ok {
		t.Fatal("the server's handle still resolves a revoked key")
	}
	if exit := runKey([]string{"revoke", key, "--keys", path}); exit != 1 {
		t.Fatalf(
			"second revoke exit = %d, want 1 (unknown key must not succeed silently)",
			exit,
		)
	}
}

// TestTokenIssueRevokeCLI pins the operator's serving-token mint
// (#133): issue requires member and label, prints the plaintext
// once (the file holds only its hash), a fresh store resolves it to
// the member and the label, revoke deletes it, a second revoke of
// the same token fails loudly.
func TestTokenIssueRevokeCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-tokens.json")
	// No label, no token: the label is the attribution.
	out := captureOutput(t, func() {
		if exit := runToken(
			[]string{"issue", "--member", "alice", "--api-tokens", path},
		); exit != 2 {
			t.Fatalf("labelless issue exit = %d, want 2", exit)
		}
	})
	var tok string
	out = captureOutput(t, func() {
		if exit := runToken(
			[]string{
				"issue", "--member", "alice", "--label", "laptop-openai",
				"--api-tokens", path,
			},
		); exit != 0 {
			t.Fatalf("issue exit = %d, want 0", exit)
		}
	})
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, servingtoken.Prefix) {
			tok = strings.TrimSpace(line)
		}
	}
	if tok == "" {
		t.Fatalf("issue printed no token: %q", out)
	}
	if !strings.Contains(out, "laptop-openai") || !strings.Contains(out, path) {
		t.Fatalf(
			"issue output %q does not name the label and the store %q — a "+
				"wrong-directory mint must be discoverable",
			out,
			path,
		)
	}
	// The server's view of the file resolves the printed token.
	srv, err := servingtoken.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if m, label, ok := srv.Lookup(tok); !ok || m != "alice" ||
		label != "laptop-openai" {
		t.Fatalf("lookup = %q, %q, %v; want alice, laptop-openai, true", m, label, ok)
	}
	// And the file the CLI wrote is 0600, plaintext-free.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("tokens file permissions = %v; want 0600", fi.Mode().Perm())
	}
	if b, err := os.ReadFile(path); err != nil ||
		strings.Contains(string(b), tok) {
		t.Fatalf(
			"tokens file holds the plaintext (err %v) — hashes only, ever",
			err,
		)
	}

	out = captureOutput(t, func() {
		exit := runToken([]string{"revoke", tok, "--api-tokens", path})
		if exit != 0 {
			t.Fatalf("revoke exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "revoked") {
		t.Fatalf("revoke output %q does not say so", out)
	}
	if _, _, ok := srv.Lookup(tok); ok {
		t.Fatal("the server's handle still resolves a revoked token")
	}
	if exit := runToken([]string{"revoke", tok, "--api-tokens", path}); exit != 1 {
		t.Fatalf(
			"second revoke exit = %d, want 1 (unknown token must not succeed "+
				"silently)",
			exit,
		)
	}
}

// TestIdentifyOfWiring pins the seam main builds (#133): nil stores
// (the dev loop) return nil — the relay's "dev" default stays, and
// it needs both files, the gate running only when both stores exist;
// a token's member is ensured in the ledger on first request, so
// the metering row and the debit leg never name a ghost; the token's
// label rides out beside the member; a member key — the account
// root — resolves to nothing on this surface; a missing or unknown
// token resolves to nothing.
func TestIdentifyOfWiring(t *testing.T) {
	if identifyOf(nil, nil, nil, slog.Default()) != nil {
		t.Fatal("the dev loop (-auth=false) must keep the relay's default seam")
	}
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	keys, err := memberkey.CreateFile(keysPath)
	if err != nil {
		t.Fatalf("create keys: %v", err)
	}
	toksPath := filepath.Join(t.TempDir(), "api-tokens.json")
	toks, err := servingtoken.CreateFile(toksPath)
	if err != nil {
		t.Fatalf("create tokens: %v", err)
	}
	if identifyOf(keys, nil, nil, slog.Default()) != nil ||
		identifyOf(nil, toks, nil, slog.Default()) != nil {
		t.Fatal("the seam runs only when both stores are open — half is not auth")
	}
	tok, err := toks.Issue("alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	key, err := keys.Issue("alice")
	if err != nil {
		t.Fatalf("issue key: %v", err)
	}
	ledPath := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ledPath)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	identify := identifyOf(keys, toks, led, slog.Default())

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
	// The ensure ran: the account the row will name exists.
	names, err := led.Members()
	if err != nil || len(names) != 1 || names[0] != "alice" {
		t.Fatalf("members = %v (err %v), want [alice]", names, err)
	}
	req.Header.Del("Authorization")
	if _, _, ok := identify(req); ok {
		t.Fatal("a request with no token authenticated")
	}
	req.Header.Set("Authorization", "Bearer st_unknown")
	if _, _, ok := identify(req); ok {
		t.Fatal("an unknown token authenticated")
	}
	// The member key is the account root: it opens /account and the
	// approval route, never the OpenAI surface (#133).
	req.Header.Set("Authorization", "Bearer "+key)
	if _, _, ok := identify(req); ok {
		t.Fatal("a member key authenticated the OpenAI surface")
	}
}

// TestAuthedBootNeedsKeysFile pins the boot rule: -auth with no
// member-keys file is a boot failure, not an open door.
func TestAuthedBootNeedsKeysFile(t *testing.T) {
	tokensPath := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(
		tokensPath,
		[]byte(`{"n_1": "tok_1"}`),
		0o600,
	); err != nil {
		t.Fatalf("write tokens: %v", err)
	}
	cfg := serverCfg{addr: "127.0.0.1:0", tokensPath: tokensPath, auth: true}
	if code := runServer(cfg); code != 1 {
		t.Fatalf(
			"exit = %d, want 1 — an authed guildhall without its keys file must not "+
				"boot",
			code,
		)
	}
}

// TestAuthedBootNeedsTokensFile pins the boot rule #133 added: -auth
// with no serving-tokens file is a boot failure too — /v1 is the
// guild's service, and a typo'd -api-tokens path must not boot into
// a guildhall that serves it to nobody. The keys file alone (the
// account page's credential) is not enough.
func TestAuthedBootNeedsTokensFile(t *testing.T) {
	dir := t.TempDir()
	tokensPath := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(
		tokensPath,
		[]byte(`{"n_1": "tok_1"}`),
		0o600,
	); err != nil {
		t.Fatalf("write tokens: %v", err)
	}
	keysPath := filepath.Join(dir, "keys.json")
	if _, err := memberkey.CreateFile(keysPath); err != nil {
		t.Fatalf("create keys: %v", err)
	}
	cfg := serverCfg{
		addr: "127.0.0.1:0", tokensPath: tokensPath,
		auth: true, memberKeysPath: keysPath,
	}
	if code := runServer(cfg); code != 1 {
		t.Fatalf(
			"exit = %d, want 1 — an authed guildhall without its tokens file must "+
				"not boot",
			code,
		)
	}
}

// TestNodeDialUnchangedUnderAuth pins the two-credentials rule at
// the mux: the node dial authenticates by its node token exactly as
// #20 built it — no member key anywhere in the exchange — while the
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
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	keys, err := memberkey.CreateFile(keysPath)
	if err != nil {
		t.Fatalf("create keys: %v", err)
	}
	toksPath := filepath.Join(t.TempDir(), "api-tokens.json")
	toks, err := servingtoken.CreateFile(toksPath)
	if err != nil {
		t.Fatalf("create tokens: %v", err)
	}
	// The client surface runs the real seam — an authed Identify
	// with nobody issued a token: every unkeyed request is refused.
	r := relay.New(
		relay.Config{Hub: h, Identify: identifyOf(keys, toks, nil, slog.Default())},
	)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("POST /link/{code}/approve", h.LinkApproveHandler())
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
			Name:    "beadle",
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
// advertises https link URLs — link.pending's code link must be
// one a browser can open against the running server.
func TestLinkBaseURLFollowsTLS(t *testing.T) {
	if got := linkBaseURL(":8080", "", false); got != "http://127.0.0.1:8080" {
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
// files the operator points -tls-cert/-tls-key at.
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
// the same mux answers over https — the member-key gate included.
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

	keysPath := filepath.Join(dir, "keys.json")
	keys, err := memberkey.CreateFile(keysPath)
	if err != nil {
		t.Fatalf("create keys: %v", err)
	}
	toksPath := filepath.Join(dir, "api-tokens.json")
	toks, err := servingtoken.CreateFile(toksPath)
	if err != nil {
		t.Fatalf("create tokens: %v", err)
	}
	tok, err := toks.Issue("alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	h := hub.New(hub.Config{})
	r := relay.New(
		relay.Config{Hub: h, Identify: identifyOf(keys, toks, nil, slog.Default())},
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
