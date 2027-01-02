package foyer_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/foyer"
)

// wantFetchLine is the joined page's fetch one-liner prefix: the
// GitHub release base and the guild tarball naming the page renders.
var wantFetchLine = "curl -fsSL https://github.com/mcdonc/" +
	"inferguild/releases/latest/download/guild-$(uname -s"

func startSignupPage(
	t *testing.T,
	lookup func(context.Context, string) (foyer.InviteView, error),
	signup func(context.Context, string, string) (foyer.SignupGrant, error),
	prefix string,
) *httptest.Server {
	t.Helper()
	return startSignupSurface(t, &foyer.Surface{
		Name: "Longhall", Origin: "http://127.0.0.1:8080",
		InviteLookup: lookup, Signup: signup, Prefix: prefix,
	})
}

func startSignupSurface(t *testing.T, s *foyer.Surface) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET "+s.Prefix+"/signup/{code}", s.SignupPageHandler())
	mux.Handle("POST "+s.Prefix+"/signup/{code}", s.SignupHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func liveLookup(_ context.Context, code string) (foyer.InviteView, error) {
	if code != "inv_TESTCREW23" {
		if code == "inv_DEADCAFE99" {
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
	status, body := get(t, srv.URL+"/signup/inv_TESTCREW23")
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
		`action="/signup/inv_TESTCREW23"`,
		"join Longhall</button>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestSignupPageRefusals(t *testing.T) {
	srv := startSignupPage(t, liveLookup, nil, "")

	status, body := get(t, srv.URL+"/signup/inv_DEADCAFE99")
	if status != http.StatusGone || !strings.Contains(body, "expired") {
		t.Fatalf("expired: %d %s; want the 410 refusal", status, body)
	}
	status, body = get(t, srv.URL+"/signup/inv_SPENTCASE9")
	if status != http.StatusNotFound ||
		!strings.Contains(body, "grants exactly once") {
		t.Fatalf("unknown: %d %s; want the 404 refusal", status, body)
	}

	status, body = get(t, srv.URL+"/signup/a%2Fb")
	if status != http.StatusNotFound || strings.Contains(body, "<form") {
		t.Fatalf("forged: %d, want the bare refusal", status)
	}
}

// TestSignupPageBrokenLedgerRefusal pins the signup page's read
// door: a lookup that would not read answers 500 with the fixed
// sentence. The old answer was the unknown-code 404 — a lie about
// a code the ledger may well hold, and one the invitee then takes
// to their sponsor, who can find nothing wrong.
func TestSignupPageBrokenLedgerRefusal(t *testing.T) {
	broken := func(context.Context, string) (foyer.InviteView, error) {
		return foyer.InviteView{}, foyer.ErrInviteUnreadable
	}
	srv := startSignupPage(t, broken, nil, "")
	status, body := get(t, srv.URL+"/signup/inv_TESTCREW23")
	if status != http.StatusInternalServerError ||
		!strings.Contains(body, "could not read this invitation") {
		t.Fatalf("GET signup under a broken store: %d %s, want the 500 "+
			"fixed sentence", status, body)
	}
	if strings.Contains(body, "never minted") {
		t.Fatalf("the broken store read as an unknown code: %s", body)
	}
}

func TestSignupFormMints(t *testing.T) {
	var gotCode, gotName string
	srv := startSignupPage(t, liveLookup,
		func(_ context.Context, code, name string) (foyer.SignupGrant, error) {
			gotCode, gotName = code, name
			return foyer.SignupGrant{Member: name, Token: "mt_one"}, nil
		}, "")

	status, body := postForm(t,
		srv.URL+"/signup/inv_TESTCREW23", "text/html",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusOK {
		t.Fatalf("POST signup: %d %s", status, body)
	}
	if gotCode != "inv_TESTCREW23" || gotName != "cy" {
		t.Fatalf("seam got code %q name %q", gotCode, gotName)
	}
	for _, want := range []string{
		"welcome to Longhall, cy",
		`<a href="https://mcdonc.github.io/inferguild/">` +
			`mcdonc.github.io/inferguild/</a>`,
		"mt_one",
		"shown once, and never again",
		"hall: http://127.0.0.1:8080",
		"token: mt_one",
		"chmod 600",
		"guild issue",

		"use the guild",
		"share a GPU (optional)",
		wantFetchLine,
		"https://mcdonc.github.io/inferguild/recipe/",

		"machine with a graphics card to use the guild",
		"Using pi?",
		"credential store",
		"hall's address",
		"/login inferguild",
		"asks for nothing",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("joined page lacks %q", want)
		}
	}
	// #385: the pi steps shrank to install and /login — the mint
	// step and the settings.json block are gone, and login asks
	// for the hall rather than reading a guild config.
	if strings.Contains(body, "guild issue --label pi") {
		t.Error("the joined page still teaches the guild issue mint step for pi")
	}
	if strings.Contains(body, `"inferguild":`) {
		t.Error("the joined page still renders the settings.json pi block")
	}
	if strings.Count(body, "mt_one") != 1 {
		t.Errorf("the token renders %d times; once is the contract",
			strings.Count(body, "mt_one"))
	}

	if strings.Contains(body, "GUILD_TOKEN") ||
		strings.Contains(body, "GUILD_HALL") {
		t.Error("the joined page teaches the CLI's member-token env vars to pi")
	}
	if strings.Contains(body, "this page's address") {
		t.Error("the joined page used the no-origin hall phrasing")
	}

	status, body = postForm(t,
		srv.URL+"/signup/inv_TESTCREW23", "",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusCreated {
		t.Fatalf("machine POST: %d %s", status, body)
	}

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

func TestSignupJoinedInstallBranch(t *testing.T) {
	srv := startSignupSurface(t, &foyer.Surface{
		Name: "Longhall", Origin: "http://127.0.0.1:8080",
		InviteLookup: liveLookup,
		Signup: func(
			_ context.Context,
			code, name string,
		) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{Member: name, Token: "mt_one"}, nil
		},
	})
	status, body := postForm(t,
		srv.URL+"/signup/inv_TESTCREW23", "text/html",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusOK {
		t.Fatalf("POST signup: %d %s", status, body)
	}
	for _, want := range []string{
		"use the guild",
		"share a GPU (optional)",
		wantFetchLine,
		"guild issue --label myapp",
		"joined your account",
		"guild attach",
		"An appliance box (an Olares One)",
		"https://mcdonc.github.io/inferguild/recipe/",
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
// (#342's nits); since #385 it teaches no settings.json block and no
// guild issue mint step — /login mints the key itself. The download
// pointer still renders (#596): it is the GitHub release, not the
// hall's URL, so an unstampable origin takes nothing from it.
func TestSignupJoinedFallbackNoOrigin(t *testing.T) {
	srv := startSignupSurface(t, &foyer.Surface{
		Name: "Longhall", Origin: "ftp://127.0.0.1:8080",
		InviteLookup: liveLookup,
		Signup: func(
			_ context.Context,
			code, name string,
		) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{Member: name, Token: "mt_one"}, nil
		},
	})

	status, body := postForm(t,
		srv.URL+"/signup/inv_TESTCREW23", "text/html",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusOK {
		t.Fatalf("POST signup: %d %s", status, body)
	}
	for _, want := range []string{
		"password manager",
		"<pre>mt_one</pre>",
		wantFetchLine,
		"guild attach",

		"Using pi?",
		"/login inferguild",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("joined page lacks %q", want)
		}
	}
	if strings.Contains(body, "hall: ftp://") {
		t.Error("the config block rendered without a usable origin")
	}
	if strings.Contains(body, `"inferguild":`) ||
		strings.Contains(body, "this page's address") {
		t.Error("the pi steps still render the settings.json hall block")
	}
	if strings.Contains(body, "guild issue --label pi") {
		t.Error("the pi steps still render the guild issue mint step")
	}
	if strings.Count(body, "mt_one") != 1 {
		t.Errorf("the token renders %d times; once is the contract",
			strings.Count(body, "mt_one"))
	}
}

// TestSignupJoinedUnstampableOrigin pins the safeOrigin guard on the
// one page that still stamps origin: a web-shaped base carrying
// shell metacharacters stamps nothing, so the joined page takes the
// no-origin branch — the bare token and the password-manager advice,
// no config block — and the metacharacters never reach the page. The
// download pointer still renders (#596): it carries no origin, so
// the guard has nothing to strip from it.
func TestSignupJoinedUnstampableOrigin(t *testing.T) {
	srv := startSignupSurface(t, &foyer.Surface{
		Name: "Longhall", Origin: "https://hall.example/$(reboot)",
		InviteLookup: liveLookup,
		Signup: func(
			_ context.Context,
			code, name string,
		) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{Member: name, Token: "mt_one"}, nil
		},
	})
	status, body := postForm(t,
		srv.URL+"/signup/inv_TESTCREW23", "text/html",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}},
	)
	if status != http.StatusOK {
		t.Fatalf("POST signup: %d %s", status, body)
	}
	if strings.Contains(body, "$(reboot)") {
		t.Error("the unstampable base reached the page")
	}
	for _, want := range []string{
		"password manager",
		"<pre>mt_one</pre>",
		wantFetchLine,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("joined page lacks %q", want)
		}
	}
}

func TestSignupFormFaults(t *testing.T) {
	srv := startSignupPage(t, liveLookup,
		func(_ context.Context, code, name string) (foyer.SignupGrant, error) {
			switch code {
			case "inv_DEADCAFE99":
				return foyer.SignupGrant{}, foyer.ErrInviteExpired
			case "inv_SPENTCASE9":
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

				return foyer.SignupGrant{}, errors.New(
					"boom: /home/secret/keys.json: no such file")
			}
			return foyer.SignupGrant{Member: name, Token: "mt_x"}, nil
		}, "")

	post := func(form map[string][]string) (int, string) {
		return postForm(t, srv.URL+"/signup/inv_TESTCREW23",
			"text/html, text/plain", form)
	}

	status, body := post(map[string][]string{"agree": {"yes"}})
	if status != http.StatusBadRequest ||
		!strings.Contains(body, "type your display name") {
		t.Fatalf("empty name: %d %s", status, body)
	}

	status, body = post(map[string][]string{"name": {"cy"}})
	if status != http.StatusBadRequest ||
		!strings.Contains(body, "the signup is the agreement") {
		t.Fatalf("no agree: %d %s", status, body)
	}
	if !strings.Contains(body, `value="cy"`) {
		t.Errorf("the re-render lost the typed name: %s", body)
	}

	status, body = post(map[string][]string{
		"name": {"mallory"}, "agree": {"yes"},
	})
	if status != http.StatusForbidden ||
		!strings.Contains(body, "mints cy") {
		t.Fatalf("mismatch: %d %s", status, body)
	}

	status, body = post(map[string][]string{
		"name": {"racer"}, "agree": {"yes"},
	})
	if status != http.StatusConflict ||
		!strings.Contains(body, "grants exactly once") {
		t.Fatalf("spent: %d %s", status, body)
	}

	status, body = postForm(t, srv.URL+"/signup/inv_DEADCAFE99",
		"text/html, text/plain",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}})
	if status != http.StatusGone || !strings.Contains(body, "expired") {
		t.Fatalf("expired POST: %d %s", status, body)
	}
	status, body = postForm(t, srv.URL+"/signup/inv_SPENTCASE9",
		"text/html, text/plain",
		map[string][]string{"name": {"cy"}, "agree": {"yes"}})
	if status != http.StatusNotFound ||
		!strings.Contains(body, "grants exactly once") {
		t.Fatalf("unknown POST: %d %s", status, body)
	}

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
		func(context.Context, string, string) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{Member: "cy", Token: "mt_one"}, nil
		}, "/my/hall")
	status, body := get(t, srv.URL+"/my/hall/signup/inv_TESTCREW23")
	if status != http.StatusOK {
		t.Fatalf("prefixed GET: %d", status)
	}
	if !strings.Contains(body,
		`action="/my/hall/signup/inv_TESTCREW23"`) {
		t.Errorf("prefixed action wrong: %s", body)
	}
	if !strings.Contains(body, `href="/my/hall/style.css"`) {
		t.Errorf("prefixed href wrong: %s", body)
	}
}

func TestInvitePageLinksSignup(t *testing.T) {

	srv := startInvitePageFull(t, liveLookup)
	status, body := get(t, srv.URL+"/invite/inv_TESTCREW23")
	if status != http.StatusOK ||
		!strings.Contains(body, `href="/signup/inv_TESTCREW23"`) {
		t.Fatalf("invite page lacks the signup link: %d %s", status, body)
	}
}

func startInvitePageFull(
	t *testing.T,
	lookup func(context.Context, string) (foyer.InviteView, error),
) *httptest.Server {
	t.Helper()
	s := &foyer.Surface{
		Name: "Longhall", Origin: "http://127.0.0.1:8080",
		InviteLookup: lookup,
		Signup: func(context.Context, string, string) (foyer.SignupGrant, error) {
			return foyer.SignupGrant{}, nil
		},
	}
	mux := http.NewServeMux()
	mux.Handle("GET /invite/{code}", s.InvitePageHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}
