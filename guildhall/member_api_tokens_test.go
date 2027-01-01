package main

// The API-key revoke route's fault discipline: the ownership check
// passing says nothing about the store's health. A revoke that
// faults must answer 500 with the fixed sentence and leave the key
// live, while the one race the check cannot hold — another hand
// revoking the same key between the lookup and the delete — stays
// the idempotent success it always was. The two answers kept apart
// by apikey.ErrNoneToRevoke, the sentinel every store
// implementation returns for a key that is already gone.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

// scriptedKeys is an apikey.Store whose revoke does what the test
// scripts and whose lookup answers a fixed table: the shape a store
// keeps when its write leg has faulted — the key stays live — or
// when the delete has already landed elsewhere. The lookupErr
// scripts the read leg's fault: the ownership check's side of the
// same discipline (#412).
type scriptedKeys struct {
	mu        sync.Mutex
	live      map[string]string // token → member
	revokeErr error
	lookupErr error
}

func (s *scriptedKeys) Issue(
	_ context.Context, member, label string,
) (string, error) {
	return "", nil
}

func (s *scriptedKeys) Lookup(
	_ context.Context, presented string,
) (string, string, bool, error) {
	if s.lookupErr != nil {
		return "", "", false, s.lookupErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.live[presented]
	if !ok {
		return "", "", false, nil
	}
	return m, "laptop", true, nil
}

func (s *scriptedKeys) Revoke(_ context.Context, presented string) error {
	if s.revokeErr != nil {
		return s.revokeErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, presented)
	return nil
}

func (s *scriptedKeys) RevokeLabeled(
	_ context.Context, member, label string,
) (int, error) {
	return 0, nil
}

func (s *scriptedKeys) RevokeMember(
	_ context.Context, member string,
) (int, error) {
	return 0, nil
}

func tokenHall(
	t *testing.T,
	keys apikey.Store,
) (*httptest.Server, membertoken.Store) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens := credstore.NewMemberTokens(led)
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	msurf := memberWiringOf(memberTokens, keys, led, "", -100, nil, 0, nil,
		discardLogger())
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, memberTokens
}

// TestTokenRevokeFaultAnswersFailure keeps the store fault and the
// raced revoke apart: a revoke whose write leg faulted answers 500
// with the fixed sentence, and the key the member meant to kill
// stays live — the old answer, a flat "revoked" for every error,
// told the member their key was dead while it still authenticated.
func TestTokenRevokeFaultAnswersFailure(t *testing.T) {
	ctx := context.Background()
	keys := &scriptedKeys{
		live:      map[string]string{"ak_ada": "ada"},
		revokeErr: errors.New("store: disk on fire"),
	}
	srv, memberTokens := tokenHall(t, keys)
	bearer, err := memberTokens.Issue(ctx, "ada")
	if err != nil {
		t.Fatalf("Issue(ada): %v", err)
	}

	sc, body := memberDo(t, srv, bearer, "POST", "/tokens/revoke",
		`{"token":"ak_ada"}`)
	if sc != http.StatusInternalServerError ||
		!strings.Contains(body, "the revoke failed") {
		t.Fatalf("faulted revoke: %d %s, want 500 with the fixed sentence",
			sc, body)
	}
	if strings.Contains(body, "disk on fire") {
		t.Errorf("the store's own error text reached the client: %s", body)
	}
	if _, _, ok, _ := keys.Lookup(ctx, "ak_ada"); !ok {
		t.Fatal("the faulted revoke killed the key anyway")
	}
}

// TestTokenRevokeRacedStaysASuccess pins the idempotent half: the
// ownership check passes, the delete answers the none-to-revoke
// sentinel (another hand got there first), and the answer is the
// same success — gone is gone, whoever said it first.
func TestTokenRevokeRacedStaysASuccess(t *testing.T) {
	ctx := context.Background()
	keys := &scriptedKeys{
		live:      map[string]string{"ak_ada": "ada"},
		revokeErr: apikey.ErrNoneToRevoke,
	}
	srv, memberTokens := tokenHall(t, keys)
	bearer, err := memberTokens.Issue(ctx, "ada")
	if err != nil {
		t.Fatalf("Issue(ada): %v", err)
	}

	sc, body := memberDo(t, srv, bearer, "POST", "/tokens/revoke",
		`{"token":"ak_ada"}`)
	if sc != http.StatusOK || !strings.Contains(body, `"status": "revoked"`) {
		t.Fatalf("raced revoke: %d %s, want the idempotent success",
			sc, body)
	}
}

// TestTokenRevokeLookupFaultAnswersFailure pins the read leg of
// the revoke's split (#412): the ownership check's lookup faulting
// answers 500 with the fixed sentence — not the 404 that claims
// the account holds no such key while the key may still be live.
// The write leg's discipline is pinned above; this is the same
// posture one call earlier in the same handler.
func TestTokenRevokeLookupFaultAnswersFailure(t *testing.T) {
	ctx := context.Background()
	keys := &scriptedKeys{
		live:      map[string]string{"ak_ada": "ada"},
		lookupErr: errors.New("store: disk on fire"),
	}
	srv, memberTokens := tokenHall(t, keys)
	bearer, err := memberTokens.Issue(ctx, "ada")
	if err != nil {
		t.Fatalf("Issue(ada): %v", err)
	}

	sc, body := memberDo(t, srv, bearer, "POST", "/tokens/revoke",
		`{"token":"ak_ada"}`)
	if sc != http.StatusInternalServerError ||
		!strings.Contains(body, "the revoke failed") {
		t.Fatalf("faulted lookup: %d %s, want 500 with the fixed sentence",
			sc, body)
	}
	if strings.Contains(body, "disk on fire") {
		t.Errorf("the store's own error text reached the client: %s", body)
	}
	if _, _, ok, _ := keys.Lookup(ctx, ""); ok {
		t.Fatal("the fixture lost its mind")
	}
	if keys.revokeErr != nil {
		t.Fatal("the lookup-fault test must not script a write fault")
	}
	// The key must still be live: a lookup fault kills nothing.
	if _, ok := keys.live["ak_ada"]; !ok {
		t.Fatal("the faulted lookup killed the key anyway")
	}
}

// TestTokenRevokeFaultAndLookupFaultShareOneSentence pins the two
// fault rows' agreement: the read leg and the write leg of one
// route answer the same fixed sentence — the member cannot tell
// which leg faulted, and needs not.
func TestTokenRevokeFaultAndLookupFaultShareOneSentence(t *testing.T) {
	ctx := context.Background()
	live := map[string]string{"ak_ada": "ada"}
	srvWrite, writeTokens := tokenHall(t, &scriptedKeys{
		live: live, revokeErr: errors.New("store: write leg fault"),
	})
	srvRead, readTokens := tokenHall(t, &scriptedKeys{
		live: live, lookupErr: errors.New("store: read leg fault"),
	})
	writeBearer, err := writeTokens.Issue(ctx, "ada")
	if err != nil {
		t.Fatalf("Issue(ada): %v", err)
	}
	readBearer, err := readTokens.Issue(ctx, "ada")
	if err != nil {
		t.Fatalf("Issue(ada): %v", err)
	}

	_, writeBody := memberDo(t, srvWrite, writeBearer, "POST",
		"/tokens/revoke", `{"token":"ak_ada"}`)
	_, readBody := memberDo(t, srvRead, readBearer, "POST",
		"/tokens/revoke", `{"token":"ak_ada"}`)
	if writeBody != readBody {
		t.Fatalf("the legs' sentences drifted: %q vs %q",
			writeBody, readBody)
	}
}

// TestMemberRoutesShareOneGuard pins the audit's finding: every
// member surface answers the same 401 — the same sentence, the
// same WWW-Authenticate header — because every route mounts behind
// one auth. The redeem route is public by design (the invite code
// is the capability) and the invitations routes' guard is pinned
// in invites_test.go; this table walks the rest.
func TestMemberRoutesShareOneGuard(t *testing.T) {
	srv, _ := tokenHall(t, &scriptedKeys{})
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/nodes"},
		{http.MethodPost, "/nodes"},
		{http.MethodPost, "/nodes/n_ada1/revoke"},
		{http.MethodPost, "/account/address"},
		{http.MethodPost, "/tokens"},
		{http.MethodPost, "/tokens/revoke"},
		{http.MethodPost, "/members/ada/tokens"},
		{http.MethodPost, "/members/ada/tokens/revoke"},
		{http.MethodGet, "/account/tab"},
	} {
		req, err := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(b)
		if resp.StatusCode != http.StatusUnauthorized ||
			!strings.Contains(body, "invalid or missing member token") {
			t.Errorf("%s %s keyless: %d %s, want the shared 401",
				tc.method, tc.path, resp.StatusCode, body)
		}
		if got := resp.Header.Get("WWW-Authenticate"); got !=
			`Bearer realm="guildhall"` {
			t.Errorf("%s %s guard header = %q, want the shared realm",
				tc.method, tc.path, got)
		}
	}
}

// TestCredstoreRevokeNamesTheSentinel pins the plumbing under the
// hall's real store: a revoke that deletes nothing answers the
// typed sentinel, so the route's raced-or-fault split works over
// the ledger-backed store, not only over the scripted one.
func TestCredstoreRevokeNamesTheSentinel(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	keys := credstore.NewAPIKeys(led)
	err = keys.Revoke(ctx, "ak_never-issued")
	if !errors.Is(err, apikey.ErrNoneToRevoke) {
		t.Fatalf("unknown revoke = %v, want apikey.ErrNoneToRevoke", err)
	}
}

// TestIdentifyRefusesAFaultedLookup pins the /v1 auth gate's half
// of the fault split (#412): the gate claims nothing about a
// credential, so a faulting lookup answers the same fixed refusal
// an unknown key does — with the fault logged as the operator's
// signal, and the offered token in neither the answer nor the log.
func TestIdentifyRefusesAFaultedLookup(t *testing.T) {
	var logs lockedBuffer
	identify := identifyOf(
		membertoken.NewMap(nil),
		&scriptedKeys{lookupErr: errors.New("store: disk on fire")},
		nil,
		bufferLogger(&logs),
	)

	req, err := http.NewRequest("POST", "/v1/chat/completions", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sk_secretfixture")
	member, label, ok := identify(req)
	if ok || member != "" || label != "" {
		t.Fatalf("faulted identify = %q %q %v, want the fixed refusal",
			member, label, ok)
	}

	out := logs.String()
	if !strings.Contains(out, "api key lookup failed") {
		t.Errorf("the fault is not the operator's signal:\n%s", out)
	}
	if strings.Contains(out, "sk_secretfixture") {
		t.Errorf("the offered key leaked into the log:\n%s", out)
	}
}
