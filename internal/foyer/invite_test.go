package foyer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/foyer"
)

func startInvitePage(
	t *testing.T,
	lookup func(context.Context, string) (foyer.InviteView, error),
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
	live := func(_ context.Context, code string) (foyer.InviteView, error) {
		if code != "inv_TESTCREW23" {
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
	status, body := get(t, srv.URL+"/invite/inv_TESTCREW23")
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
		"inv_TESTCREW23",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestInviteConfirmFounder(t *testing.T) {
	live := func(context.Context, string) (foyer.InviteView, error) {
		return foyer.InviteView{
			Invitee: "cy", Email: "cy@example.com",
			Sponsor: "founder", Cosigner: "founder",
			Reason: "my brother", Expires: "4 July 2025",
		}, nil
	}
	srv := startInvitePage(t, live)
	status, body := get(t, srv.URL+"/invite/inv_TESTCREW23")
	if status != http.StatusOK {
		t.Fatalf("GET invite: %d", status)
	}
	if !strings.Contains(body, "invited by <strong>founder</strong>") ||
		strings.Contains(body, "vouched by") {
		t.Errorf("founder page wording wrong:\n%s", body)
	}
}

func TestInviteRefusals(t *testing.T) {
	lookup := func(_ context.Context, code string) (foyer.InviteView, error) {
		if code == "inv_PASTDATE99" {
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
		"expired":   {"/invite/inv_PASTDATE99", http.StatusGone, "expired"},
		"unknown":   {"/invite/inv_STRANGER99", http.StatusNotFound, "unknown"},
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

func TestInviteLookupShapeGate(t *testing.T) {
	lookups := 0
	lookup := func(context.Context, string) (foyer.InviteView, error) {
		lookups++
		return foyer.InviteView{}, foyer.ErrInviteUnknown
	}
	srv := startInvitePage(t, lookup)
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
	status, _ := get(t, srv.URL+"/invite/inv_TESTCREW23")
	if status != http.StatusNotFound {
		t.Fatalf("unmounted lookup: %d, want 404", status)
	}
}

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

func TestInviteJSONAnswer(t *testing.T) {
	live := func(_ context.Context, code string) (foyer.InviteView, error) {
		if code != "inv_TESTCREW23" {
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
	url := srv.URL + "/invite/inv_TESTCREW23"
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

func TestInviteJSONRefusals(t *testing.T) {
	lookup := func(_ context.Context, code string) (foyer.InviteView, error) {
		switch code {
		case "inv_PASTDATE99":
			return foyer.InviteView{}, foyer.ErrInviteExpired
		case "inv_TESTCREW23":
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
	sc, body := jsonGet("/invite/inv_PASTDATE99")
	if sc != http.StatusGone || !strings.Contains(body, "expired") {
		t.Errorf("expired: %d %q", sc, body)
	}
	sc, body = jsonGet("/invite/inv_STRANGER93")
	if sc != http.StatusNotFound || body == "" {
		t.Errorf("unknown: %d %q", sc, body)
	}
}

// TestInviteBrokenLedgerRefusal pins the read door's fault posture:
// a lookup that would not read answers 500 with the fixed sentence,
// never the 404 that calls a live code unknown — the pages' answers
// keep faith with the mint doors' own shape for a broken store, and
// the seam's wrapped cause (errors.Is, not equality) is what the
// handler reads.
func TestInviteBrokenLedgerRefusal(t *testing.T) {
	lookup := func(_ context.Context, code string) (foyer.InviteView, error) {
		if code == "inv_TESTCREW23" {
			return foyer.InviteView{}, fmt.Errorf(
				"ledger: read store: %w", foyer.ErrInviteUnreadable)
		}
		return foyer.InviteView{}, foyer.ErrInviteUnreadable
	}
	srv := startInvitePage(t, lookup)
	for _, path := range []string{
		"/invite/inv_TESTCREW23", // the wrapped cause
		"/invite/inv_BARESENT2X", // the bare sentinel
	} {
		status, body := get(t, srv.URL+path)
		if status != http.StatusInternalServerError ||
			!strings.Contains(body, "could not read this invitation") {
			t.Fatalf("%s under a broken store: %d %q, want the 500 fixed "+
				"sentence", path, status, body)
		}
		if strings.Contains(body, "unknown") ||
			strings.Contains(body, "never minted") {
			t.Errorf("%s answered a broken store as an unknown code: %q",
				path, body)
		}
		if strings.Contains(body, "read store") {
			t.Errorf("%s leaked the seam's cause to the client: %q",
				path, body)
		}
	}
}
