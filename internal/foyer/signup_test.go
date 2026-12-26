package foyer_test

// The signup page (#120): the form beside the house rules, the
// mint behind it, and the honest refusals. The seam is canned
// here — the ledger side of the gate and the grant is pinned in
// internal/ledger and the guildhall's wiring tests.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/foyer"
)

// startSignupPage mounts exactly the routes the guildhall mounts
// for the signup page, over the canned lookup and seam.
func startSignupPage(
	t *testing.T,
	lookup func(string) (foyer.InviteView, error),
	signup func(string, string) (foyer.SignupGrant, error),
	prefix string,
) *httptest.Server {
	t.Helper()
	return startSignupSurface(t, &foyer.Surface{
		Name: "Longhall", Origin: "http://127.0.0.1:8080",
		InviteLookup: lookup, Signup: signup, Prefix: prefix,
	})
}

// startSignupSurface mounts the signup routes over a ready Surface
// — the origin, release channel, and prefix a test needs live in
// the surface itself.
func startSignupSurface(t *testing.T, s *foyer.Surface) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET "+s.Prefix+"/signup/{code}", s.SignupPageHandler())
	mux.Handle("POST "+s.Prefix+"/signup/{code}", s.SignupHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// liveLookup answers for one live code — the attestation the page
// renders.
func liveLookup(code string) (foyer.InviteView, error) {
	if code != "inv_GOODCODE23" {
		if code == "inv_DEADCODE99" {
			return foyer.InviteView{}, foyer.ErrInviteExpired
		}
		return foyer.InviteView{}, foyer.ErrInviteUnknown
	}
	return foyer.InviteView{
		Invitee: "cy", Email: "cy@example.com",
		Sponsor: "ada", Cosigner: "brin",
		Reason:  "climbing partner",
		Expires: "4 July 2025",
	}, nil
}

func TestSignupPageRenders(t *testing.T) {
	srv := startSignupPage(t, liveLookup, nil, "")
	status, body := get(t, srv.URL+"/signup/inv_GOODCODE23")
	if status != http.StatusOK {
		t.Fatalf("GET signup: %d, want 200", status)
	}
	for _, want := range []string{
		"join Longhall",
		"invited by <strong>ada</strong>",
		"vouched by <strong>brin</strong>",
		"climbing partner",
		"the house rules",
		"be fair",
		"not yours to listen to",
		"you answer for who you bring",
		`value="cy@example.com" readonly`,
		`name="name" value="cy"`,
		`type="checkbox" name="agree"`,
		`action="/signup/inv_GOODCODE23"`,
		"join Longhall</button>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestSignupPageRefusals(t *testing.T) {
	srv := startSignupPage(t, liveLookup, nil, "")

	status, body := get(t, srv.URL+"/signup/inv_DEADCODE99")
	if status != http.StatusGone || !strings.Contains(body, "expired") {
		t.Fatalf("expired: %d %s; want the 410 refusal", status, body)
	}
	status, body = get(t, srv.URL+"/signup/inv_SPENTCODE1")
	if status != http.StatusNotFound ||
		!strings.Contains(body, "grants exactly once") {
		t.Fatalf("unknown: %d %s; want the 404 refusal", status, body)
	}
	// A code outside the minted shape was never minted: no form is
	// rendered around the forged bytes.
	status, body = get(t, srv.URL+"/signup/a%2Fb")
	if status != http.StatusNotFound || strings.Contains(body, "<form") {
		t.Fatalf("forged: %d, want the bare refusal", status)
	}
}

func TestSignupFormMints(t *testing.T) {
	var gotCode, gotName string
	srv := startSignupPage(t, liveLookup,
		func(code, name string) (foyer.SignupGrant, error) {
			gotCode, gotName = code, name
			return foyer.SignupGrant{Member: name, Token: "mt_one"}, nil
		}, "")

	status, body := postForm(t,
		srv.URL+"/signup/inv_GOODCODE23", "text/html",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusOK {
		t.Fatalf("POST signup: %d %s", status, body)
	}
	if gotCode != "inv_GOODCODE23" || gotName != "cy" {
		t.Fatalf("seam got code %q name %q", gotCode, gotName)
	}
	for _, want := range []string{
		"welcome to Longhall, cy",
		"mt_one",
		"shown once, and never again",
		"hall: http://127.0.0.1:8080",
		"token: mt_one",
		"chmod 600",
		"guild issue",
		// #342: joining and sharing a GPU are separate sections; a
		// hall with no release channel keeps the ask-the-founder
		// lines and prints no fetch or attach command.
		"use the guild",
		"share a GPU (optional)",
		"serves no guild binary",
		"Ask the founder for the install command",
		// #342's property: the join needs no hardware, and the pi
		// path lives with the member verbs, not the share.
		"machine with a graphics card to use the guild",
		"Using pi?",
		"settings.json",
		"apiKeyFile",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("joined page lacks %q", want)
		}
	}
	if strings.Contains(body, "curl -fsSL") {
		t.Error("no release channel, yet the joined page printed a fetch line")
	}
	if strings.Count(body, "mt_one") != 1 {
		t.Errorf("the token renders %d times; once is the contract",
			strings.Count(body, "mt_one"))
	}
	// #342's collision guard: the CLI reads GUILD_TOKEN as the
	// member token, so the page must never teach it as the pi key.
	if strings.Contains(body, "GUILD_TOKEN") ||
		strings.Contains(body, "GUILD_HALL") {
		t.Error("the joined page teaches the CLI's member-token env vars to pi")
	}
	// The origin branch stamps the hall address into the pi block;
	// the no-origin phrasing stays out of it.
	if strings.Contains(body, "this page's address") {
		t.Error("the origin branch used the no-origin hall phrasing")
	}

	// A machine client (no Accept header) reads the mint as JSON —
	// the redemption route's reply shape.
	status, body = postForm(t,
		srv.URL+"/signup/inv_GOODCODE23", "",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusCreated {
		t.Fatalf("machine POST: %d %s", status, body)
	}
	// The wire bytes are the redemption route's shape — the tags,
	// not struct-field luck (Go's decoder matches case-blind, so an
	// untagged struct would decode fine and still be wrong).
	for _, want := range []string{`"member": "cy"`, `"token": "mt_one"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("machine reply is not the redeem shape: %s", body)
		}
	}
	var reply struct {
		Member string `json:"member"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if reply.Member != "cy" || reply.Token != "mt_one" {
		t.Fatalf("reply = %+v", reply)
	}
}

// TestSignupJoinedInstallBranch pins #342's other half: a hall
// that serves the release channel stamps the install line under the
// optional "share a GPU" section — separate from the token and the
// site's own verbs — and the ask-the-founder fallback stays away.
func TestSignupJoinedInstallBranch(t *testing.T) {
	srv := startSignupSurface(t, &foyer.Surface{
		Name: "Longhall", Origin: "http://127.0.0.1:8080",
		InviteLookup: liveLookup,
		Signup: func(code, name string) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{Member: name, Token: "mt_one"}, nil
		},
		Releases: true,
	})
	status, body := postForm(t,
		srv.URL+"/signup/inv_GOODCODE23", "text/html",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusOK {
		t.Fatalf("POST signup: %d %s", status, body)
	}
	for _, want := range []string{
		"use the guild",
		"share a GPU (optional)",
		"curl -fsSL http://127.0.0.1:8080/release/guild-$(uname -s",
		"guild issue --label myapp",
		"joined your account",
		"guild attach",
		"http://127.0.0.1:8080/guild-recipe",
		"http://127.0.0.1:8080/v1",
		"Using pi?",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("joined page lacks %q", want)
		}
	}
	if strings.Contains(body, "Ask the founder") {
		t.Error("the install branch rendered the ask-the-founder fallback")
	}
	// #342: the binary download belongs to the member verbs (the
	// keys come from it), so the fetch must come before the share's
	// attach command — fetching is not part of attaching.
	fetch := strings.Index(body, "curl -fsSL")
	attach := strings.Index(body, "./guild attach")
	if fetch < 0 || attach < 0 || fetch > attach {
		t.Errorf("the binary fetch (index %d) must come before the "+
			"attach command (index %d)", fetch, attach)
	}
	if strings.Count(body, "mt_one") != 1 {
		t.Errorf("the token renders %d times; once is the contract",
			strings.Count(body, "mt_one"))
	}
}

// TestSignupJoinedFallbackNoOrigin pins #330's fallback branch: a hall
// that stamps no usable web origin hands the member the bare token and
// the password-manager advice — the config block stays away, and the
// token still renders exactly once. The pi paragraph still renders
// (#342's nits), and with no origin to stamp its hall is the page's
// own address.
func TestSignupJoinedFallbackNoOrigin(t *testing.T) {
	srv := startSignupSurface(t, &foyer.Surface{
		Name: "Longhall", Origin: "ftp://127.0.0.1:8080",
		InviteLookup: liveLookup,
		Signup: func(code, name string) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{Member: name, Token: "mt_one"}, nil
		},
	})

	status, body := postForm(t,
		srv.URL+"/signup/inv_GOODCODE23", "text/html",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusOK {
		t.Fatalf("POST signup: %d %s", status, body)
	}
	for _, want := range []string{
		"password manager",
		"<pre>mt_one</pre>",
		// #342's nits: the pi paragraph renders in the fallback
		// branch too, and with no origin to stamp, its hall is
		// the page's own address.
		"Using pi?",
		"settings.json",
		"this page's address",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("joined page lacks %q", want)
		}
	}
	if strings.Contains(body, "hall: ftp://") {
		t.Error("the config block rendered without a usable origin")
	}
	if strings.Count(body, "mt_one") != 1 {
		t.Errorf("the token renders %d times; once is the contract",
			strings.Count(body, "mt_one"))
	}
}

func TestSignupFormFaults(t *testing.T) {
	srv := startSignupPage(t, liveLookup,
		func(code, name string) (foyer.SignupGrant, error) {
			switch code {
			case "inv_DEADCODE99":
				return foyer.SignupGrant{}, foyer.ErrInviteExpired
			case "inv_SPENTCODE1":
				return foyer.SignupGrant{}, foyer.ErrInviteUnknown
			}
			switch name {
			case "mallory":
				return foyer.SignupGrant{}, &foyer.NameMismatch{
					Attested: "cy",
				}
			case "racer":
				return foyer.SignupGrant{}, foyer.ErrInviteSpent
			case "glitch":
				// The store broke: the client reads the fixed sentence,
				// never the error (its text carries paths).
				return foyer.SignupGrant{}, errors.New(
					"boom: /home/secret/keys.json: no such file")
			}
			return foyer.SignupGrant{Member: name, Token: "mt_x"}, nil
		}, "")

	post := func(form map[string][]string) (int, string) {
		return postForm(t, srv.URL+"/signup/inv_GOODCODE23",
			"text/html, text/plain", form)
	}

	// The empty name: the form again, with the complaint.
	status, body := post(map[string][]string{"agree": {"yes"}})
	if status != http.StatusBadRequest ||
		!strings.Contains(body, "type your display name") {
		t.Fatalf("empty name: %d %s", status, body)
	}

	// No agreement, no member: the name the form typed survives.
	status, body = post(map[string][]string{"name": {"cy"}})
	if status != http.StatusBadRequest ||
		!strings.Contains(body, "the signup is the agreement") {
		t.Fatalf("no agree: %d %s", status, body)
	}
	if !strings.Contains(body, `value="cy"`) {
		t.Errorf("the re-render lost the typed name: %s", body)
	}

	// A name that is not the attested invitee: 403, and the page
	// names the person the sponsor vouched for.
	status, body = post(map[string][]string{
		"name": {"mallory"}, "agree": {"yes"},
	})
	if status != http.StatusForbidden ||
		!strings.Contains(body, "mints cy") {
		t.Fatalf("mismatch: %d %s", status, body)
	}

	// The once-gate lost at write time: 409 with the honest
	// sentence.
	status, body = post(map[string][]string{
		"name": {"racer"}, "agree": {"yes"},
	})
	if status != http.StatusConflict ||
		!strings.Contains(body, "grants exactly once") {
		t.Fatalf("spent: %d %s", status, body)
	}

	// The dead codes keep their statuses through the POST: the form
	// against an expired code answers 410, against an unknown one
	// 404 — the same sentences the GET page renders.
	status, body = postForm(t, srv.URL+"/signup/inv_DEADCODE99",
		"text/html, text/plain",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}})
	if status != http.StatusGone || !strings.Contains(body, "expired") {
		t.Fatalf("expired POST: %d %s", status, body)
	}
	status, body = postForm(t, srv.URL+"/signup/inv_SPENTCODE1",
		"text/html, text/plain",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}})
	if status != http.StatusNotFound ||
		!strings.Contains(body, "grants exactly once") {
		t.Fatalf("unknown POST: %d %s", status, body)
	}

	// A broken store: the fixed sentence, and nothing of the error
	// behind it.
	status, body = post(map[string][]string{
		"name": {"glitch"}, "agree": {"yes"},
	})
	if status != http.StatusInternalServerError ||
		!strings.Contains(body, "could not complete the signup") ||
		strings.Contains(body, "keys.json") {
		t.Fatalf("broken-store POST: %d %s", status, body)
	}
}

func TestSignupPrefixTwins(t *testing.T) {
	srv := startSignupPage(t, liveLookup,
		func(string, string) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{Member: "cy", Token: "mt_one"}, nil
		}, "/my/hall")
	status, body := get(t, srv.URL+"/my/hall/signup/inv_GOODCODE23")
	if status != http.StatusOK {
		t.Fatalf("prefixed GET: %d", status)
	}
	if !strings.Contains(body,
		`action="/my/hall/signup/inv_GOODCODE23"`) {
		t.Errorf("prefixed action wrong: %s", body)
	}
	if !strings.Contains(body, `href="/my/hall/style.css"`) {
		t.Errorf("prefixed href wrong: %s", body)
	}
}

func TestInvitePageLinksSignup(t *testing.T) {
	// With the mint mounted the confirm page points at the form.
	srv := startInvitePageFull(t, liveLookup)
	status, body := get(t, srv.URL+"/invite/inv_GOODCODE23")
	if status != http.StatusOK ||
		!strings.Contains(body, `href="/signup/inv_GOODCODE23"`) {
		t.Fatalf("invite page lacks the signup link: %d %s", status, body)
	}
}

// startInvitePageFull is startInvitePage with the signup seam set —
// the shape the guildhall wires when the mint exists.
func startInvitePageFull(
	t *testing.T,
	lookup func(string) (foyer.InviteView, error),
) *httptest.Server {
	t.Helper()
	s := &foyer.Surface{
		Name: "Longhall", Origin: "http://127.0.0.1:8080",
		InviteLookup: lookup,
		Signup: func(string, string) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{}, nil
		},
	}
	mux := http.NewServeMux()
	mux.Handle("GET /invite/{code}", s.InvitePageHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}
