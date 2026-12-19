package relay_test

// The member-key gate (issue #53): the client-facing surface —
// POST /v1/chat/completions and GET /v1/models — authenticates
// through Config.Identify, and ok false answers 401 before the
// router, before the body, before anything else happens. These
// tests pin the gate's contract: one fixed 401 for every bad key
// (no oracle), attribution through to the ledger rows and the
// debit leg for a valid one, and a revocation that stops service
// at the next request.

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberkey"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// deny is the Identify that answers for every request: no member.
// Its exact opposite shape — the real store's lookup — is wired in
// the valid-key tests below.
func deny(*http.Request) (string, bool) { return "", false }

// lookupFrom builds the Identify main wires (#53): the Bearer key
// the request presents, through the member-key store, to its
// member — and the member it names ensured in the ledger before
// the request proceeds, because the metering row and the debit leg
// both carry a foreign key on the members table. led may be nil
// (the guildhall without -ledger). The path is per-request with no
// cache — the same wiring the server runs.
func lookupFrom(
	keys *memberkey.Map,
	led *ledger.Store,
) func(*http.Request) (string, bool) {
	return func(req *http.Request) (string, bool) {
		tok, ok := memberkey.Bearer(req)
		if !ok {
			return "", false
		}
		member, ok := keys.Lookup(tok)
		if !ok {
			return "", false
		}
		if led != nil {
			// The error is ignored the way a hot path must be: the
			// insert surfaces a broken store at its own seam (the
			// server's wiring logs it; this helper is the shape,
			// not the logging).
			_ = led.EnsureMember(member)
		}
		return member, true
	}
}

// postChatAuth sends one client request with an explicit
// Authorization header ("" sends none).
func postChatAuth(
	t *testing.T,
	srv *httptest.Server,
	body, auth string,
) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST chat: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// bodyOf drains one response into its bytes.
func bodyOf(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return b
}

// TestAuthRequiredBeforeRouter pins the gate's placement: a request
// without a valid member key gets 401 — not the router's 404 for an
// unserved model, not the parse errors of a bad body. The body's
// size and shape are no business of a caller without a key.
func TestAuthRequiredBeforeRouter(t *testing.T) {
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Identify = deny
	})
	// The model is served by nobody, so an unauthenticated-but-let-
	// through request would 404 at the router; a rejected one must
	// never reach that far.
	for _, auth := range []string{"", "Basic dXNlcjpwYXNz", "Bearer mk_garbage"} {
		resp := postChatAuth(t, srv, chatBody("m-q4", "hi", false), auth)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth %q: status %d, want 401", auth, resp.StatusCode)
		}
	}
}

// TestAuth401HasNoOracle pins the fixed answer: a missing header, a
// wrong scheme, and an unknown key produce byte-identical bodies —
// nothing in the reply distinguishes one failure from another. The
// unknown-key case runs through a real store's lookup, so a revoked
// key and a never-issued one are the same test subject, not a
// constant stub.
func TestAuth401HasNoOracle(t *testing.T) {
	keys := memberkey.NewMap(nil)
	if _, err := keys.Issue("ghost"); err != nil {
		t.Fatalf("issue: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Identify = lookupFrom(keys, nil)
	})
	// mk_gone is never minted; mk_real existed and was revoked —
	// both must render the identical body.
	real, err := keys.Issue("alice")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if err := keys.Revoke(real); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	var first []byte
	for i, auth := range []string{
		"",
		"Basic dXNlcjpwYXNz",
		"Bearer mk_gone",
		"Bearer " + real,
	} {
		resp := postChatAuth(t, srv, chatBody("m-q4", "hi", false), auth)
		b := bodyOf(t, resp)
		if i == 0 {
			first = b
			if !strings.Contains(string(b), "invalid or missing member key") {
				t.Fatalf("body %q does not carry the fixed message", b)
			}
			continue
		}
		if !bytes.Equal(first, b) {
			t.Fatalf(
				"401 body for %q differs from the missing-header body — an "+
					"oracle:\n%s\nvs\n%s",
				auth,
				first,
				b,
			)
		}
	}
	if got := respWwwAuth(t, srv); got != `Bearer realm="guildhall"` {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
}

// respWwwAuth reads the WWW-Authenticate header off a fresh 401.
func respWwwAuth(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	resp := postChatAuth(t, srv, chatBody("m-q4", "hi", false), "")
	return resp.Header.Get("WWW-Authenticate")
}

// TestValidKeyMeteredAndDebited pins attribution end to end: a
// valid key's request is metered under the member the key names —
// the metering row carries it, the spend entry debits it, the
// serving node's member earns the credit leg — and revoking the
// key stops the service at the next request, through the same
// wiring, with no cached allow.
func TestValidKeyMeteredAndDebited(t *testing.T) {
	led := openTestLedger(t)
	keys := memberkey.NewMap(nil)
	key, err := keys.Issue("alice")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Identify = lookupFrom(keys, led)
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    2048,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)
	resp := postChatAuth(t, srv, chatBody("m-q4", "hi", true), "Bearer "+key)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 for the valid key", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		if row.Member != "alice" {
			t.Fatalf(
				"metering row names %q, want alice — the key's member",
				row.Member,
			)
		}
		es := waitEntries(t, led, 1)
		want := groatsFor(row.Prompt+row.Output, 1)
		wantSpendEntry(t, es[0], "alice", "op", job.Job, "n_a", "m-q4", want)
		if bal, err := led.Balance("alice"); err != nil || bal != -want {
			t.Fatalf(
				"alice balance %d (err %v), want −%d — the debit landed on the key's "+
					"member",
				bal,
				err,
				want,
			)
		}
		if bal, err := led.Balance("op"); err != nil || bal != want {
			t.Fatalf("op balance %d (err %v), want %d", bal, err, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}

	// The revocation: same store the Identify reads, per request.
	if err := keys.Revoke(key); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	resp = postChatAuth(t, srv, chatBody("m-q4", "hi", false), "Bearer "+key)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf(
			"post-revoke status %d, want 401 — the allow must not survive in a cache",
			resp.StatusCode,
		)
	}
}

// TestModelsHandlerAuth pins the second client-facing route: the
// Book of Rates is no more public than the chat surface — 401
// without a valid key, the list with one.
func TestModelsHandlerAuth(t *testing.T) {
	keys := memberkey.NewMap(nil)
	key, err := keys.Issue("alice")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Identify = lookupFrom(keys, nil)
	})
	get := func(auth string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET models: %v", err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	if resp := get(""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no key: status %d, want 401", resp.StatusCode)
	}
	if resp := get("Bearer mk_bogus"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bogus key: status %d, want 401", resp.StatusCode)
	}
	resp := get("Bearer " + key)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid key: status %d, want 200", resp.StatusCode)
	}
	if b := bodyOf(t, resp); !strings.Contains(string(b), `"object":"list"`) {
		t.Fatalf("body %q is not the OpenAI list shape", b)
	}
}
