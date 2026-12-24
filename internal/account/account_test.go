package account_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/account"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// accountStack is the account surface's test rig: one hub, one
// ledger with two members' entries, one identity store with one
// node bound to each member, and the status route mounted on a
// test server — the shape runServer boots with auth on. The member
// page is retracted (#158); the member token's read is the member
// API's tab, tested with the member surface.
type accountStack struct {
	srv *httptest.Server
	led *ledger.Store
}

// newSurface builds the surface over the stack's pieces — the shape
// guildhall main wires at boot.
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
	t.Helper()
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	for _, m := range []string{"alice", "bob", "carol"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	// Alice spent 19 groats (7 to carol, 12 to bob); bob earned 12
	// serving alice and spent 2 himself — two members whose numbers
	// must never cross. Carol is the standing counterparty the
	// guildhall-side entries would name.
	for _, e := range []ledger.Entry{
		{Debit: "alice", Credit: "carol", Groats: 7, Kind: "spend"},
		{Debit: "alice", Credit: "bob", Groats: 12, Kind: "spend"},
		{Debit: "bob", Credit: "carol", Groats: 2, Kind: "spend"},
	} {
		if _, err := led.Append(e); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	if err := led.SetFloor("alice", -50); err != nil {
		t.Fatalf("set floor: %v", err)
	}

	idm := identity.NewMap(
		map[string]string{"n_a": "ntok_a", "n_b": "ntok_b", "n_u": "ntok_u"},
	)
	if err := idm.Bind("n_a", "alice"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := idm.Bind("n_b", "bob"); err != nil {
		t.Fatalf("bind: %v", err)
	}

	h := hub.New(hub.Config{Store: idm})
	t.Cleanup(h.Close)
	acct := newSurface(idm, led, h)
	mux := http.NewServeMux()
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &accountStack{srv: srv, led: led}
}

// getAccount is one GET against the stack with a raw Authorization
// header; the reply's status and body come back whole.
func getAccount(t *testing.T, url, authorization string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestAccountStatusRoute pins the CLI's skin: the node token
// (#20) authenticates, the binding names the account, the JSON
// carries the ledger numbers alone — sized to what the CLI reads —
// and every wrong credential is the same 401. A member token is not
// a node token (two credential kinds, no cross-use).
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

	// A linked-but-unbound node resolves to no account: 403, the
	// message naming the fact the CLI prints.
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

// TestAccountStatusRouteAgainstFingerprintStore pins the account
// surface against the ledger store (#244): nodeAuth authenticates
// the node's token against the stored fingerprint, and the stored
// fingerprint itself is not a credential — presenting it (what a
// read of the database yields) is the same 401 as a wrong token.
func TestAccountStatusRouteAgainstFingerprintStore(t *testing.T) {
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	for _, m := range []string{"alice", "bob"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 5, Kind: "spend",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.MintBound("n_a", "ntok_a", "alice", ""); err != nil {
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

	// The node's token authenticates against the stored fingerprint.
	if code := status("n_a", "ntok_a"); code != http.StatusOK {
		t.Fatalf("node token: status %d, want 200", code)
	}
	// The stored fingerprint is not a credential: what a DB read
	// yields is refused, the same as a wrong token.
	fp := identity.Fingerprint("ntok_a")
	if code := status("n_a", fp); code != http.StatusUnauthorized {
		t.Fatalf("fingerprint as token: status %d, want 401", code)
	}
	if code := status("n_a", "ntok_wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status %d, want 401", code)
	}
}

// TestViewOfJoinsOwnNodesOnly pins the projection's node join: a
// member's view lists the nodes bound to them (linked, never
// dialed — offline), never another member's, and carries the
// ledger numbers with the address on file (#128).
func TestViewOfJoinsOwnNodesOnly(t *testing.T) {
	s := startAccountStack(t)
	idm := identity.NewMap(
		map[string]string{"n_a": "ntok_a", "n_b": "ntok_b"},
	)
	if err := idm.Bind("n_a", "alice"); err != nil {
		t.Fatal(err)
	}
	if err := idm.Bind("n_b", "bob"); err != nil {
		t.Fatal(err)
	}
	h := hub.New(hub.Config{Store: idm})
	t.Cleanup(h.Close)
	acct := newSurface(idm, s.led, h)

	v, err := acct.ViewOf("alice")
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

	// The address on file rides the view: absent reads absent, a
	// recorded mailbox reads once, never another member's.
	if v.Address != "" {
		t.Errorf("alice's address = %q, want none on file", v.Address)
	}
	if err := s.led.RecordAddress("alice", "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := s.led.RecordAddress("bob", "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	v, err = acct.ViewOf("alice")
	if err != nil {
		t.Fatal(err)
	}
	if v.Address != "alice@example.com" {
		t.Errorf("alice's address = %q, want the recorded word", v.Address)
	}
}

// TestAccountWithoutLedgerIsUnavailable pins the honesty rule: a
// guildhall that keeps no ledger serves no invented numbers — the
// status route answers 503.
func TestAccountWithoutLedgerIsUnavailable(t *testing.T) {
	idm := identity.NewMap(map[string]string{"n_a": "ntok_a"})
	if err := idm.Bind("n_a", "alice"); err != nil {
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
