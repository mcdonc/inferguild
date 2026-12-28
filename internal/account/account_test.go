package account_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mcdonc/inferguild/internal/account"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
)

type accountStack struct {
	srv   *httptest.Server
	led   *ledger.Store
	nodes identity.Store
	hub   *hub.Hub
}

func newSurface(
	nodes identity.Store,
	led *ledger.Store,
	h *hub.Hub,
) *account.Surface {
	return &account.Surface{
		Nodes:        nodes,
		Ledger:       led,
		Hub:          h,
		FloorDefault: -100,
	}
}

func startAccountStack(t *testing.T) *accountStack {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	for _, m := range []string{"alice", "bob", "carol"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}

	for _, e := range []ledger.Entry{
		{Debit: "alice", Credit: "carol", Groats: 7, Kind: "spend"},
		{Debit: "alice", Credit: "bob", Groats: 12, Kind: "spend"},
		{Debit: "bob", Credit: "carol", Groats: 2, Kind: "spend"},
	} {
		if _, err := led.Append(ctx, e); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := led.SetFloor(ctx, "alice", -50); err != nil {
		t.Fatalf("set floor: %v", err)
	}

	idm := identity.NewMap(
		map[string]string{"n_a": "ntok_a", "n_b": "ntok_b", "n_u": "ntok_u"},
	)
	if err := idm.Bind(ctx, "n_a", "alice"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := idm.Bind(ctx, "n_b", "bob"); err != nil {
		t.Fatalf("bind: %v", err)
	}

	h := hub.New(hub.Config{Store: idm})
	t.Cleanup(h.Close)
	acct := newSurface(idm, led, h)
	mux := http.NewServeMux()
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &accountStack{srv: srv, led: led, nodes: idm, hub: h}
}

func TestAccountStatusRoute(t *testing.T) {
	s := startAccountStack(t)

	req, err := http.NewRequest(
		http.MethodGet,
		s.srv.URL+"/account/status",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Guild-Node", "n_a")
	req.Header.Set("Authorization", "GuildNode ntok_a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"status route for n_a: %d, want 200:\n%s",
			resp.StatusCode,
			body,
		)
	}
	var v account.View
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	if v.Member != "alice" || v.Balance != -19 || v.Floor != -50 ||
		v.Earnings != 0 {
		t.Errorf("view = %+v, want alice's numbers", v)
	}
	// The node inventory stays out of this route's body — the CLI's
	// serving block is the daemon's own, and the body must not scale
	// with the guild under the client's read cap.
	if len(v.Nodes) != 0 {
		t.Errorf(
			"status body carries nodes = %+v, want the ledger numbers alone",
			v.Nodes,
		)
	}

	// Wrong token, unknown node, missing id, wrong scheme: the same
	// 401, no oracle.
	for _, tc := range []struct {
		name   string
		nodeID string
		auth   string
	}{
		{"bad token", "n_a", "GuildNode ntok_wrong"},
		{"unknown node", "n_404", "GuildNode ntok_a"},
		{"no node id", "", "GuildNode ntok_a"},
		{"member token on the node route", "n_a", "Bearer mt_x"},
		{"no scheme", "n_a", "ntok_a"},
	} {
		req, err := http.NewRequest(
			http.MethodGet,
			s.srv.URL+"/account/status",
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		if tc.nodeID != "" {
			req.Header.Set("X-Guild-Node", tc.nodeID)
		}
		req.Header.Set("Authorization", tc.auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf(
				"%s: status %d, want 401 (body %q)",
				tc.name,
				resp.StatusCode,
				body,
			)
		}
	}

	req, _ = http.NewRequest(http.MethodGet, s.srv.URL+"/account/status", nil)
	req.Header.Set("X-Guild-Node", "n_u")
	req.Header.Set("Authorization", "GuildNode ntok_u")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf(
			"unbound node: status %d, want 403 (body %q)",
			resp.StatusCode,
			body,
		)
	}
}

func TestAccountStatusRouteAgainstFingerprintStore(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	for _, m := range []string{"alice", "bob"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 5, Kind: "spend",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.MintBound(ctx, "n_a", "ntok_a", "alice", ""); err != nil {
		t.Fatalf("mint: %v", err)
	}
	h := hub.New(hub.Config{Store: nodes})
	t.Cleanup(h.Close)
	acct := newSurface(nodes, led, h)
	mux := http.NewServeMux()
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	status := func(nodeID, token string) int {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/account/status", nil)
		if err != nil {
			t.Fatal(err)
		}
		if nodeID != "" {
			req.Header.Set("X-Guild-Node", nodeID)
		}
		req.Header.Set("Authorization", "GuildNode "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if code := status("n_a", "ntok_a"); code != http.StatusOK {
		t.Fatalf("node token: status %d, want 200", code)
	}

	fp := identity.Fingerprint("ntok_a")
	if code := status("n_a", fp); code != http.StatusUnauthorized {
		t.Fatalf("fingerprint as token: status %d, want 401", code)
	}
	if code := status("n_a", "ntok_wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status %d, want 401", code)
	}
}

func TestViewOfJoinsOwnNodesOnly(t *testing.T) {
	ctx := context.Background()
	s := startAccountStack(t)
	idm := identity.NewMap(
		map[string]string{"n_a": "ntok_a", "n_b": "ntok_b"},
	)
	if err := idm.Bind(ctx, "n_a", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := idm.Bind(ctx, "n_b", "bob"); err != nil {
		t.Fatal(err)
	}
	h := hub.New(hub.Config{Store: idm})
	t.Cleanup(h.Close)
	acct := newSurface(idm, s.led, h)

	v, err := acct.ViewOf(ctx, "alice")
	if err != nil {
		t.Fatalf("ViewOf(alice): %v", err)
	}
	if len(v.Nodes) != 1 || v.Nodes[0].ID != "n_a" ||
		v.Nodes[0].State != hub.StateOffline {
		t.Errorf("alice's nodes = %+v, want her one offline node", v.Nodes)
	}
	if v.Balance != -19 || v.Floor != -50 || v.Earnings != 0 {
		t.Errorf("alice's numbers = %+v, want her own", v)
	}

	if v.Address != "" {
		t.Errorf("alice's address = %q, want none on file", v.Address)
	}
	if err := s.led.RecordAddress(ctx, "alice", "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := s.led.RecordAddress(ctx, "bob", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	v, err = acct.ViewOf(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if v.Address != "alice@example.com" {
		t.Errorf("alice's address = %q, want the recorded word", v.Address)
	}
}

func TestAccountWithoutLedgerIsUnavailable(t *testing.T) {
	ctx := context.Background()
	idm := identity.NewMap(map[string]string{"n_a": "ntok_a"})
	if err := idm.Bind(ctx, "n_a", "alice"); err != nil {
		t.Fatal(err)
	}
	h := hub.New(hub.Config{Store: idm})
	t.Cleanup(h.Close)
	acct := &account.Surface{
		Nodes:        idm,
		Ledger:       nil,
		Hub:          h,
		FloorDefault: -100,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/account/status", nil)
	req.Header.Set("X-Guild-Node", "n_a")
	req.Header.Set("Authorization", "GuildNode ntok_a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("ledgerless status route %d, want 503", resp.StatusCode)
	}
	if body, _ := io.ReadAll(resp.Body); !strings.Contains(
		string(body), "no ledger is open",
	) {
		t.Errorf("the 503 does not name the missing store: %s", body)
	}
}

// faultingStore is an identity.Store whose every Lookup faults: the
// shape a broken store keeps when the read leg cannot answer. The
// status route's auth gate stays closed under it — the fixed 401,
// no oracle — instead of failing open (#412).
type faultingStore struct{ err error }

func (s *faultingStore) Lookup(
	context.Context, string,
) (string, string, bool, error) {
	return "", "", false, s.err
}

func (s *faultingStore) Mint(context.Context, string, string) error {
	return nil
}

func (s *faultingStore) Bind(context.Context, string, string) error {
	return nil
}

func (s *faultingStore) Revoke(context.Context, string) error {
	return nil
}

func (s *faultingStore) RevokeMember(context.Context, string) (int, error) {
	return 0, nil
}

func (s *faultingStore) List(context.Context) ([]identity.Binding, error) {
	return nil, nil
}

// TestStatusRefusesAFaultedLookup pins the auth seam's half of the
// fault split: the gate claims nothing about a credential, so a
// fault answers the same 401 an unknown node does — with the
// fault logged as the operator's signal (#412).
func TestStatusRefusesAFaultedLookup(t *testing.T) {
	ctx := context.Background()
	var logs syncBuffer
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("ensure ada: %v", err)
	}

	h := hub.New(hub.Config{})
	t.Cleanup(h.Close)
	acct := &account.Surface{
		Nodes:        &faultingStore{err: errors.New("store: disk on fire")},
		Ledger:       led,
		Hub:          h,
		FloorDefault: -100,
		Log:          slog.New(slog.NewTextHandler(&logs, nil)),
	}
	mux := http.NewServeMux()
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/account/status", nil)
	req.Header.Set("X-Guild-Node", "n_a")
	req.Header.Set("Authorization", "GuildNode ntok_a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("faulted lookup: %d %s, want the shared 401",
			resp.StatusCode, b)
	}
	if !strings.Contains(string(b), "unknown node or bad token") {
		t.Fatalf("the refusal lost its fixed sentence: %s", b)
	}
	if out := logs.String(); !strings.Contains(out, "node auth lookup failed") {
		t.Errorf("the fault is not the operator's signal:\n%s", out)
	}
}

// syncBuffer is a mutex-guarded bytes.Buffer: the handler logs
// from the server's goroutine while the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestViewRefusesBrokenStores pins the read refusals: a dead
// context fails the first read, a dropped floors table fails the
// floor read, a dropped invitations table fails the address read,
// and a broken identity file fails the node list into an empty
// answer.
func TestViewRefusesBrokenStores(t *testing.T) {
	ctx := context.Background()
	stack := startAccountStack(t)
	s := newSurface(stack.nodes, stack.led, stack.hub)

	dead, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ViewOf(dead, "alice"); err == nil {
		t.Error("a dead context answered a view")
	}

	if _, err := stack.led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE floors",
	); err != nil {
		t.Fatalf("drop floors: %v", err)
	}
	if _, err := s.ViewOf(ctx, "alice"); err == nil {
		t.Error("a dropped floors table answered a view")
	}

	stack2 := startAccountStack(t)
	s2 := newSurface(stack2.nodes, stack2.led, stack2.hub)
	if _, err := stack2.led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE invitations",
	); err != nil {
		t.Fatalf("drop invitations: %v", err)
	}
	if _, err := s2.ViewOf(ctx, "alice"); err == nil {
		t.Error("a dropped invitations table answered a view")
	}

	stack3 := startAccountStack(t)
	// A broken identity file lists no nodes: the view answers with
	// an empty node list, not an error.
	broken := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(broken, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	brokenStore, err := identity.OpenFile(broken)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s3 := newSurface(brokenStore, stack3.led, stack3.hub)
	v, err := s3.ViewOf(ctx, "alice")
	if err != nil {
		t.Fatalf("a view with a broken identity file: %v", err)
	}
	if len(v.Nodes) != 0 {
		t.Fatalf("nodes = %v, want none", v.Nodes)
	}
}

// TestStatusRefusesNonGET: the account page answers GET only.
func TestStatusRefusesNonGET(t *testing.T) {
	stack := startAccountStack(t)
	mux := http.NewServeMux()
	mux.Handle(
		"POST /account/status",
		newSurface(stack.nodes, stack.led, stack.hub).StatusHandler(),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	resp, err := http.Post(
		srv.URL+"/account/status", "text/plain", strings.NewReader("x"),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d, want 405", resp.StatusCode)
	}
}
