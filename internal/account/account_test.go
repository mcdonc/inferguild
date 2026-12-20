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
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberkey"
)

// accountStack is the account surface's test rig: one hub, one
// ledger with two members' entries, one identity store with one
// node bound to each member, one keys file with a key per member,
// and both account routes mounted on one test server — the shape
// runServer boots with auth on.
type accountStack struct {
	srv   *httptest.Server
	led   *ledger.Store
	alice string // alice's member key (plaintext, printed once)
	bob   string
}

// newSurface builds the surface over the stack's pieces — the shape
// guildhall main wires at boot.
func newSurface(
	keys *memberkey.File,
	nodes identity.Store,
	led *ledger.Store,
	h *hub.Hub,
) *account.Surface {
	return &account.Surface{
		Keys:         keys,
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

	keys, err := memberkey.CreateFile(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatalf("keys open: %v", err)
	}
	aliceKey, err := keys.Issue("alice")
	if err != nil {
		t.Fatalf("issue alice: %v", err)
	}
	bobKey, err := keys.Issue("bob")
	if err != nil {
		t.Fatalf("issue bob: %v", err)
	}

	h := hub.New(hub.Config{Store: idm})
	t.Cleanup(h.Close)
	acct := newSurface(keys, idm, led, h)
	mux := http.NewServeMux()
	mux.Handle("GET /account", acct.PageHandler())
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &accountStack{srv: srv, led: led, alice: aliceKey, bob: bobKey}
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

// TestAccountPageShowsOwnNumbersOnly pins #55's acceptance: the
// page serves the authenticated member's balance, floor, and
// earnings — and nothing of any other member's. Alice's floor is
// her own row (−50); bob's is the guildhall default (−100).
func TestAccountPageShowsOwnNumbersOnly(t *testing.T) {
	s := startAccountStack(t)

	status, body := getAccount(t, s.srv.URL+"/account", "Bearer "+s.alice)
	if status != http.StatusOK {
		t.Fatalf("alice's page status %d, want 200:\n%s", status, body)
	}
	// Balance −19 (both spend legs), her own floor row −50, earnings
	// 0 — she served nobody yet.
	for _, want := range []string{"alice", "-19", "-50", "0 groats"} {
		if !strings.Contains(body, want) {
			t.Errorf("alice's page lacks %q:\n%s", want, body)
		}
	}
	// Bob's numbers — balance 10, earnings 12, default floor −100 —
	// must not leak into alice's page.
	if strings.Contains(body, "bob") {
		t.Errorf("alice's page names bob:\n%s", body)
	}

	status, body = getAccount(t, s.srv.URL+"/account", "Bearer "+s.bob)
	if status != http.StatusOK {
		t.Fatalf("bob's page status %d, want 200:\n%s", status, body)
	}
	for _, want := range []string{"bob", "10", "-100", "12"} {
		if !strings.Contains(body, want) {
			t.Errorf("bob's page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "alice") || strings.Contains(body, "-19") ||
		strings.Contains(body, "-50") {
		t.Errorf("bob's page leaks alice's numbers:\n%s", body)
	}
}

// TestAccountPageAuth pins the member-key gate: no key, an unknown
// key, and a node token where a member key belongs are all the same
// 401 (no oracle), with the scheme named for a correct retry.
// TestAccountPageCarriesTheAddress pins the page's address line
// (#128): "none on file" while no address stands, the mailbox once
// recorded, and never another member's word.
func TestAccountPageCarriesTheAddress(t *testing.T) {
	s := startAccountStack(t)

	status, body := getAccount(t, s.srv.URL+"/account", "Bearer "+s.alice)
	if status != http.StatusOK {
		t.Fatalf("alice's page status %d, want 200:\n%s", status, body)
	}
	if !strings.Contains(body, "none on file") {
		t.Errorf("alice's page hides the empty address:\n%s", body)
	}
	if strings.Contains(body, "@") {
		t.Errorf("alice's page shows an address nobody recorded:\n%s", body)
	}

	if err := s.led.RecordAddress("alice", "alice@example.com"); err != nil {
		t.Fatalf("RecordAddress: %v", err)
	}
	_, body = getAccount(t, s.srv.URL+"/account", "Bearer "+s.alice)
	if !strings.Contains(body, "alice@example.com") {
		t.Errorf("alice's page lacks the recorded address:\n%s", body)
	}

	// Bob re-points too; alice's page keeps alice's word alone.
	if err := s.led.RecordAddress("bob", "bob@example.com"); err != nil {
		t.Fatalf("RecordAddress(bob): %v", err)
	}
	_, body = getAccount(t, s.srv.URL+"/account", "Bearer "+s.alice)
	if !strings.Contains(body, "alice@example.com") ||
		strings.Contains(body, "bob@example.com") {
		t.Errorf("alice's page carries the wrong address:\n%s", body)
	}
}

func TestAccountPageAuth(t *testing.T) {
	s := startAccountStack(t)
	for name, auth := range map[string]string{
		"no key":          "",
		"unknown key":     "Bearer mk_deadbeef",
		"node token":      "GuildNode ntok_a",
		"not a key shape": "magic word",
	} {
		status, body := getAccount(t, s.srv.URL+"/account", auth)
		if status != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401 (body %q)", name, status, body)
		}
	}
}

// TestAccountStatusRoute pins the CLI's skin: the node token
// (#20) authenticates, the binding names the account, the JSON
// carries the same numbers the page renders — the ledger half
// alone, sized to what the CLI reads — and every wrong credential
// is the same 401. A member key is not a node token (two
// credential kinds, no cross-use).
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

	// The page is where the node inventory lives: alice's own node
	// row (linked, never dialed — offline), never bob's.
	status, pageBody := getAccount(t, s.srv.URL+"/account", "Bearer "+s.alice)
	if status != http.StatusOK {
		t.Fatalf("alice's page status %d, want 200:\n%s", status, pageBody)
	}
	if !strings.Contains(pageBody, "n_a") ||
		!strings.Contains(pageBody, "offline") {
		t.Errorf("alice's page lacks her node row:\n%s", pageBody)
	}
	if strings.Contains(pageBody, "n_b") {
		t.Errorf("alice's page lists bob's node:\n%s", pageBody)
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
		{"member key on the node route", "n_a", "Bearer " + s.alice},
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

// TestAccountWithoutLedgerIsUnavailable pins the honesty rule: a
// guildhall that keeps no ledger serves no invented numbers — both
// skins answer 503. The page is not even mounted without a key
// store, so its ledgerless shape is the boot's own refusal.
func TestAccountWithoutLedgerIsUnavailable(t *testing.T) {
	keys, err := memberkey.CreateFile(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := keys.Issue("alice")
	if err != nil {
		t.Fatal(err)
	}
	idm := identity.NewMap(map[string]string{"n_a": "ntok_a"})
	if err := idm.Bind("n_a", "alice"); err != nil {
		t.Fatal(err)
	}
	h := hub.New(hub.Config{Store: idm})
	t.Cleanup(h.Close)
	acct := &account.Surface{
		Keys:         keys,
		Nodes:        idm,
		Ledger:       nil,
		Hub:          h,
		FloorDefault: -100,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /account", acct.PageHandler())
	mux.Handle("GET /account/status", acct.StatusHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	status, _ := getAccount(t, srv.URL+"/account", "Bearer "+key)
	if status != http.StatusServiceUnavailable {
		t.Errorf("ledgerless page status %d, want 503", status)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/account/status", nil)
	req.Header.Set("X-Guild-Node", "n_a")
	req.Header.Set("Authorization", "GuildNode ntok_a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("ledgerless status route %d, want 503", resp.StatusCode)
	}
}

// TestAccountPageEscapes pins the rendering hygiene: a member name
// and a node id carrying HTML land escaped — the page is served to
// browsers, and the names come from operators and the linking flow.
func TestAccountPageEscapes(t *testing.T) {
	keys, err := memberkey.CreateFile(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := keys.Issue("<script>alert(1)</script>")
	if err != nil {
		t.Fatal(err)
	}
	idm := identity.NewMap(map[string]string{"n_<b>": "ntok_x"})
	if err := idm.Bind("n_<b>", "<script>alert(1)</script>"); err != nil {
		t.Fatal(err)
	}
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember("<script>alert(1)</script>"); err != nil {
		t.Fatal(err)
	}
	// The address line is member-controlled text too, and the ledger
	// write path carries no format gate — the page must escape it as
	// it escapes the names.
	if err := led.RecordAddress("<script>alert(1)</script>",
		"<b>evil@</b>example.com"); err != nil {
		t.Fatal(err)
	}
	h := hub.New(hub.Config{Store: idm})
	t.Cleanup(h.Close)
	acct := newSurface(keys, idm, led, h)
	mux := http.NewServeMux()
	mux.Handle("GET /account", acct.PageHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	_, body := getAccount(t, srv.URL+"/account", "Bearer "+key)
	if strings.Contains(body, "<script>") || strings.Contains(body, "<b>") {
		t.Errorf("the page renders unescaped member input:\n%s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") ||
		!strings.Contains(body, "&lt;b&gt;evil@") {
		t.Errorf("the page does not escape member input:\n%s", body)
	}
}
