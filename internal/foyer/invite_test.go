package foyer_test

// The invite confirm page (#117): what the invitee's click renders,
// and the honest refusals. The lookup is a seam here — the ledger
// side of the resolution is pinned in the guildhall's tests.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/foyer"
)

// startInvitePage mounts exactly the route the guildhall mounts for
// the invite page, over the canned lookup.
func startInvitePage(
	t *testing.T,
	lookup func(string) (foyer.InviteView, error),
) *httptest.Server {
	t.Helper()
	s := &foyer.Surface{
		Name: "Longhall", Origin: "http://127.0.0.1:8080",
		InviteLookup: lookup,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /invite/{code}", s.InvitePageHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestInviteConfirmPage(t *testing.T) {
	live := func(code string) (foyer.InviteView, error) {
		if code != "inv_GOODCODE23" {
			return foyer.InviteView{}, foyer.ErrInviteUnknown
		}
		return foyer.InviteView{
			Invitee: "cy", Email: "cy@example.com",
			Sponsor: "ada", Cosigner: "brin",
			Reason:  "climbing partner",
			Expires: "4 July 2025",
		}, nil
	}
	srv := startInvitePage(t, live)
	status, body := get(t, srv.URL+"/invite/inv_GOODCODE23")
	if status != http.StatusOK {
		t.Fatalf("GET invite: %d, want 200", status)
	}
	for _, want := range []string{
		"you are invited to Longhall",
		"invited by <strong>ada</strong>",
		"vouched by <strong>brin</strong>",
		"climbing partner",
		"cy@example.com",
		"expires 4 July 2025",
		"inv_GOODCODE23",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

// TestInviteConfirmFounder pins the founder's wording: a self-
// executed invitation never prints the founder twice as a vouch.
func TestInviteConfirmFounder(t *testing.T) {
	live := func(string) (foyer.InviteView, error) {
		return foyer.InviteView{
			Invitee: "cy", Email: "cy@example.com",
			Sponsor: "founder", Cosigner: "founder",
			Reason: "my brother", Expires: "4 July 2025",
		}, nil
	}
	srv := startInvitePage(t, live)
	status, body := get(t, srv.URL+"/invite/inv_GOODCODE23")
	if status != http.StatusOK {
		t.Fatalf("GET invite: %d", status)
	}
	if !strings.Contains(body, "invited by <strong>founder</strong>") ||
		strings.Contains(body, "vouched by") {
		t.Errorf("founder page wording wrong:\n%s", body)
	}
}

// TestInviteRefusals pins the confirm page's honest refusals: an
// expired code is 410 with the fresh-invite sentence; an unknown,
// unminted, or spent code is 404 with the one-sentence answer; a
// code outside the minted shape is refused before the lookup runs.
func TestInviteRefusals(t *testing.T) {
	lookup := func(code string) (foyer.InviteView, error) {
		if code == "inv_EXPIRED234" {
			return foyer.InviteView{}, foyer.ErrInviteExpired
		}
		return foyer.InviteView{}, foyer.ErrInviteUnknown
	}
	srv := startInvitePage(t, lookup)
	for name, tc := range map[string]struct {
		path string
		want int
		text string
	}{
		"expired":   {"/invite/inv_EXPIRED234", http.StatusGone, "expired"},
		"unknown":   {"/invite/inv_UNKNOWN234", http.StatusNotFound, "unknown"},
		"shapeless": {"/invite/hello", http.StatusNotFound, "unknown"},
		"truncated": {"/invite/inv_", http.StatusNotFound, "unknown"},
	} {
		status, body := get(t, srv.URL+tc.path)
		if status != tc.want {
			t.Errorf("%s: %d, want %d", name, status, tc.want)
		}
		if !strings.Contains(body, tc.text) {
			t.Errorf("%s: refusal says nothing of %q:\n%s", name, tc.text, body)
		}
	}
}

// TestInviteLookupShapeGate pins the syntax gate the page applies
// before the lookup: exactly inv_ plus ten unambiguous characters.
// A shapeless code never reaches the seam.
func TestInviteLookupShapeGate(t *testing.T) {
	lookups := 0
	srv := startInvitePage(t, func(string) (foyer.InviteView, error) {
		lookups++
		return foyer.InviteView{}, foyer.ErrInviteUnknown
	})
	for _, code := range []string{
		"inv_goodlower", "inv_0AAAAAAAAA", "inv_AAAAAAAAAAA",
		"inv_ABC", "inv_", "ABCD-1234",
	} {
		status, _ := get(t, srv.URL+"/invite/"+code)
		if status != http.StatusNotFound {
			t.Errorf("GET %q: %d, want 404", code, status)
		}
	}
	if lookups != 0 {
		t.Errorf("the lookup ran %d times for shapeless codes; want 0",
			lookups)
	}
}

// TestUnmountedInviteLookup pins the no-ledger shape: a Surface
// with no lookup answers the route with the honest refusal instead
// of a panic.
func TestUnmountedInviteLookup(t *testing.T) {
	s := &foyer.Surface{Name: "Longhall"}
	mux := http.NewServeMux()
	mux.Handle("GET /invite/{code}", s.InvitePageHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	status, _ := get(t, srv.URL+"/invite/inv_GOODCODE23")
	if status != http.StatusNotFound {
		t.Fatalf("unmounted lookup: %d, want 404", status)
	}
}

// TestHouseRulesCarryTheDuty pins the front door's norm line: the
// mechanism (#117) and the house rules say the same sentence about
// bringing someone in.
func TestHouseRulesCarryTheDuty(t *testing.T) {
	s := &foyer.Surface{Name: "Longhall"}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", s.FrontHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	status, page := get(t, srv.URL+"/")
	if status != http.StatusOK {
		t.Fatalf("front door: %d", status)
	}
	if !strings.Contains(page, "an invitation is two members' word") ||
		!strings.Contains(page, "answer for who you bring") {
		t.Errorf("house rules lack the duty sentence:\n%s", page)
	}
}

// TestInviteJSONAnswer pins the machine shape (#157): `guild join`
// asks for the attestation without an HTML Accept and gets the same
// facts as JSON.
func TestInviteJSONAnswer(t *testing.T) {
	live := func(code string) (foyer.InviteView, error) {
		if code != "inv_GOODCODE23" {
			return foyer.InviteView{}, foyer.ErrInviteUnknown
		}
		return foyer.InviteView{
			Invitee: "cy", Email: "cy@example.com",
			Sponsor: "ada", Cosigner: "brin",
			Reason:  "climbing partner",
			Expires: "4 July 2025",
		}, nil
	}
	srv := startInvitePage(t, live)
	url := srv.URL + "/invite/inv_GOODCODE23"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("GET invite: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET invite: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET invite: %d, want 200", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "application/json") {
		t.Fatalf("content type %q, want JSON", ct)
	}
	var v foyer.InviteView
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v.Invitee != "cy" || v.Sponsor != "ada" || v.Cosigner != "brin" {
		t.Errorf("attestation mismatch: %+v", v)
	}
}

// TestInviteJSONRefusals pins the machine client's refusals
// (#157): `guild join` reads plain sentences at the same statuses
// the page answers — expired is 410, unknown or spent is 404.
func TestInviteJSONRefusals(t *testing.T) {
	lookup := func(code string) (foyer.InviteView, error) {
		switch code {
		case "inv_EXPIRED234":
			return foyer.InviteView{}, foyer.ErrInviteExpired
		case "inv_GOODCODE23":
			return foyer.InviteView{Invitee: "cy"}, nil
		}
		return foyer.InviteView{}, foyer.ErrInviteUnknown
	}
	srv := startInvitePage(t, lookup)
	jsonGet := func(path string) (int, string) {
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	sc, body := jsonGet("/invite/inv_EXPIRED234")
	if sc != http.StatusGone || !strings.Contains(body, "expired") {
		t.Errorf("expired: %d %q", sc, body)
	}
	sc, body = jsonGet("/invite/inv_UNKNOWN123")
	if sc != http.StatusNotFound || body == "" {
		t.Errorf("unknown: %d %q", sc, body)
	}
}
