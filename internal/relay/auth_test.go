package relay_test

// The api-key gate (#133, the gate #53 built): the
// client-facing surface — POST /v1/chat/completions and GET
// /v1/models — authenticates through Config.Identify, and ok false
// answers 401 before the router, before the body, before anything
// else happens. These tests pin the gate's contract: one fixed 401
// for every bad credential — a member token included, the account
// root refused on this surface since #133 (no oracle), attribution
// through to the ledger rows and the debit leg for a valid token,
// and a revocation that stops service at the next request.

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

func deny(*http.Request) (string, string, bool) { return "", "", false }

func lookupFrom(
	toks *apikey.Map,
	led *ledger.Store,
) func(*http.Request) (string, string, bool) {
	ctx := context.Background()
	return func(req *http.Request) (string, string, bool) {
		tok, ok := membertoken.Bearer(req)
		if !ok {
			return "", "", false
		}
		if !strings.HasPrefix(tok, apikey.Prefix) {
			return "", "", false
		}
		member, label, ok, _ := toks.Lookup(ctx, tok)
		if !ok {
			return "", "", false
		}
		if led != nil {

			_ = led.EnsureMember(ctx, member)
		}
		return member, label, true
	}
}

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

func bodyOf(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return b
}

func TestAuthRequiredBeforeRouter(t *testing.T) {
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Identify = deny
	})

	for _, auth := range []string{"", "Basic dXNlcjpwYXNz", "Bearer mt_garbage"} {
		resp := postChatAuth(t, srv, chatBody("m-q4", "hi", false), auth)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth %q: status %d, want 401", auth, resp.StatusCode)
		}
	}
}

func TestAuth401HasNoOracle(t *testing.T) {
	ctx := context.Background()
	toks := apikey.NewMap(nil)
	if _, err := toks.Issue(ctx, "ghost", "ghost-app"); err != nil {
		t.Fatalf("issue: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Identify = lookupFrom(toks, nil)
	})
	// sk_gone is never minted; sk_real existed and was revoked —
	// both must render the identical body. mt_real is a live member
	// key: the account root, refused on this surface since #133, and
	// its refusal is the same fixed body too (no oracle in the kind
	// of credential either).
	real, err := toks.Issue(ctx, "alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if err := toks.Revoke(ctx, real); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	var first []byte
	for i, auth := range []string{
		"",
		"Basic dXNlcjpwYXNz",
		"Bearer sk_gone",
		"Bearer " + real,
		"Bearer mt_live_member_token",
	} {
		resp := postChatAuth(t, srv, chatBody("m-q4", "hi", false), auth)
		b := bodyOf(t, resp)
		if i == 0 {
			first = b
			if !strings.Contains(string(b), "invalid or missing API key") {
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

func respWwwAuth(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	resp := postChatAuth(t, srv, chatBody("m-q4", "hi", false), "")
	return resp.Header.Get("WWW-Authenticate")
}

func TestValidTokenMeteredAndDebited(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	toks := apikey.NewMap(nil)
	tok, err := toks.Issue(ctx, "alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	// The request log's attribution word (#133): the dispatched line
	// carries the label beside the member, so the guildhall's own log
	// answers "which app leaked" without the ledger.
	logBuf := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, nil))
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Identify = lookupFrom(toks, led)
		cfg.Log = logger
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
	)
	resp := postChatAuth(t, srv, chatBody("m-q4", "hi", true), "Bearer "+tok)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 for the valid token", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		if row.Member != "alice" {
			t.Fatalf(
				"metering row names %q, want alice — the token's member",
				row.Member,
			)
		}
		if row.Token != "laptop-openai" {
			t.Fatalf(
				"metering row names token %q, want laptop-openai — the label is "+
					"the leak's attribution (#133)",
				row.Token,
			)
		}
		es := waitEntries(t, led, 1)
		want := groatsFor(row.Prompt+row.Output, 1)
		wantSpendEntry(t, es[0], "alice", "op", job.Job, "m-q4", want)
		if bal, err := led.Balance(ctx, "alice"); err != nil || bal != -want {
			t.Fatalf(
				"alice balance %d (err %v), want −%d — the debit landed on the "+
					"token's member",
				bal,
				err,
				want,
			)
		}
		if bal, err := led.Balance(ctx, "op"); err != nil || bal != want {
			t.Fatalf("op balance %d (err %v), want %d", bal, err, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
	if !strings.Contains(logBuf.String(), "token=laptop-openai") {
		t.Fatalf(
			"dispatched log line lacks the label: %q — the log names the app "+
				"that held the credential (#133)",
			logBuf.String(),
		)
	}

	if err := toks.Revoke(ctx, tok); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	resp = postChatAuth(t, srv, chatBody("m-q4", "hi", false), "Bearer "+tok)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf(
			"post-revoke status %d, want 401 — the allow must not survive in a cache",
			resp.StatusCode,
		)
	}
}

func TestModelsHandlerAuth(t *testing.T) {
	ctx := context.Background()
	toks := apikey.NewMap(nil)
	tok, err := toks.Issue(ctx, "alice", "laptop-openai")
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Identify = lookupFrom(toks, nil)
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
	if resp := get("Bearer mt_bogus"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bogus token: status %d, want 401", resp.StatusCode)
	}

	resp := get("Bearer mt_real_member_token")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf(
			"member token: status %d, want 401 — the account root has no /v1 job",
			resp.StatusCode,
		)
	}
	resp = get("Bearer " + tok)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid token: status %d, want 200", resp.StatusCode)
	}
	if b := bodyOf(t, resp); !strings.Contains(string(b), `"object":"list"`) {
		t.Fatalf("body %q is not the OpenAI list shape", b)
	}
}
