package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The governance verbs' client tests (#580): the stub hall answers
// each route, and the verb's job is the call's shape — the path,
// the Bearer, the body — and the success line the answer earns.
// The refusals and the usage errors are the verb's own.

type govStub struct {
	srv    *httptest.Server
	path   string
	body   string
	bearer string
}

func newGovStub(t *testing.T, reply string, status int) *govStub {
	t.Helper()
	st := &govStub{}
	seen := func(w http.ResponseWriter, r *http.Request) {
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		st.body = string(buf[:n])
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /members/{name}/elevate", seen)
	mux.HandleFunc("POST /members/{name}/opt-out", seen)
	mux.HandleFunc("POST /members/{name}/opt-in", seen)
	mux.HandleFunc("POST /members/{name}/draw-cap", seen)
	mux.HandleFunc("POST /gift", seen)
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func TestMemberElevateVerb(t *testing.T) {
	st := newGovStub(t, `{"member":"ada","elevated":true}`,
		http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, out, _ := execGuild(t, "member", "elevate", "ada",
		"--reason", "the assembly's decision", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("elevate: exit %d", code)
	}
	if !strings.Contains(out,
		"ada is of the founding cohort — the mark is permanent") {
		t.Fatalf("elevate output: %q", out)
	}
	if st.path != "/members/ada/elevate" {
		t.Fatalf("elevate hit %s", st.path)
	}
	if st.bearer != "Bearer mt_founder_test" {
		t.Fatalf("elevate lost the Bearer: %q", st.bearer)
	}
	if !strings.Contains(st.body, "the assembly's decision") {
		t.Fatalf("elevate body lost the reason: %s", st.body)
	}
}

func TestMemberOptInOutVerbs(t *testing.T) {
	st := newGovStub(t, `{"member":"ada","exempt":true}`,
		http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, out, _ := execGuild(t, "member", "opt-out", "ada",
		"--reason", "the member asked", "--hall", st.srv.URL)
	if code != 0 ||
		!strings.Contains(out, "ada is exempt from the surplus sweep") {
		t.Fatalf("opt-out: exit %d, output %q", code, out)
	}
	if st.path != "/members/ada/opt-out" {
		t.Fatalf("opt-out hit %s", st.path)
	}

	st2 := newGovStub(t, `{"member":"ada","exempt":false}`,
		http.StatusOK)
	code, out, _ = execGuild(t, "member", "opt-in", "ada",
		"--reason", "the member returned", "--hall", st2.srv.URL)
	if code != 0 ||
		!strings.Contains(out, "ada contributes to the sweep again") {
		t.Fatalf("opt-in: exit %d, output %q", code, out)
	}
	if st2.path != "/members/ada/opt-in" {
		t.Fatalf("opt-in hit %s", st2.path)
	}
	if !strings.Contains(st2.body, "the member returned") {
		t.Fatalf("opt-in body lost the reason: %s", st2.body)
	}
}

func TestMemberDrawCapVerb(t *testing.T) {
	st := newGovStub(t, `{"member":"ada","cap":500}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, out, _ := execGuild(t, "member", "draw-cap", "ada", "500",
		"--reason", "the cap stands", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out,
		"ada may draw groats per sweep interval") {
		t.Fatalf("draw-cap: exit %d, output %q", code, out)
	}
	if st.path != "/members/ada/draw-cap" {
		t.Fatalf("draw-cap hit %s", st.path)
	}
	if !strings.Contains(st.body, `"cap":500`) {
		t.Fatalf("draw-cap body lost the cap: %s", st.body)
	}

	// The cap of zero is the draw opt-out, and the line says so.
	st2 := newGovStub(t, `{"member":"ada","cap":0}`, http.StatusOK)
	code, out, _ = execGuild(t, "member", "draw-cap", "ada", "0",
		"--reason", "the key leaked", "--hall", st2.srv.URL)
	if code != 0 || !strings.Contains(out,
		"ada is opted out of draws") {
		t.Fatalf("draw-cap 0: exit %d, output %q", code, out)
	}
}

func TestGiftVerb(t *testing.T) {
	st := newGovStub(t,
		`{"entry":7,"from":"ada","to":"bob","groats":30,`+
			`"note":"thanks","from_balance":20,"to_balance":30}`,
		http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, out, _ := execGuild(t, "gift", "ada", "bob", "30",
		"--note", "thanks", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("gift: exit %d", code)
	}
	for _, want := range []string{
		"gift recorded — entry 7",
		"ada → bob: 30 groats",
		`"thanks"`,
		"ada balance: 20 groats",
		"bob balance: 30 groats",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("gift output %q lacks %q", out, want)
		}
	}
	if st.path != "/gift" {
		t.Fatalf("gift hit %s", st.path)
	}
	for _, want := range []string{`"from":"ada"`, `"to":"bob"`,
		`"groats":30`, `"note":"thanks"`} {
		if !strings.Contains(st.body, want) {
			t.Fatalf("gift body lacks %s: %s", want, st.body)
		}
	}

	// The hall's echo is best-effort: a reply without the balances
	// still prints the committed gift.
	st2 := newGovStub(t,
		`{"entry":8,"from":"ada","to":"bob","groats":1}`,
		http.StatusOK)
	code, out, _ = execGuild(t, "gift", "ada", "bob", "1",
		"--hall", st2.srv.URL)
	if code != 0 || !strings.Contains(out, "gift recorded — entry 8") {
		t.Fatalf("gift without echo: exit %d, output %q", code, out)
	}
	if strings.Contains(out, "balance") {
		t.Fatalf("gift without echo printed a balance: %q", out)
	}
}

func TestGovernanceVerbsRefuse(t *testing.T) {
	st := newGovStub(t, "the founding cohort alone may act here",
		http.StatusForbidden)
	t.Setenv("GUILD_TOKEN", "mt_member_test")

	code, _, errOut := execGuild(t, "member", "elevate", "ada",
		"--reason", "x", "--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("refused elevate: exit %d, want 1", code)
	}
	if !strings.Contains(errOut, "Forbidden") ||
		!strings.Contains(errOut, "founding cohort") {
		t.Fatalf("refused elevate lost the refusal: %s", errOut)
	}

	// The gift refuses the same way.
	code, _, errOut = execGuild(t, "gift", "ada", "bob", "5",
		"--hall", st.srv.URL)
	if code != 1 || !strings.Contains(errOut, "Forbidden") {
		t.Fatalf("refused gift: exit %d, stderr %s", code, errOut)
	}
}

func TestGovernanceVerbsFaultedCalls(t *testing.T) {
	t.Setenv("GUILD_TOKEN", "mt_founder_test")
	// The hall that is not there: the call fails, the verb refuses.
	code, _, _ := execGuild(t, "member", "elevate", "ada",
		"--reason", "x", "--hall", "http://127.0.0.1:1")
	if code != 1 {
		t.Fatalf("elevate to a dead hall: exit %d, want 1", code)
	}
	code, _, _ = execGuild(t, "gift", "ada", "bob", "5",
		"--hall", "http://127.0.0.1:1")
	if code != 1 {
		t.Fatalf("gift to a dead hall: exit %d, want 1", code)
	}
	// The hall's answer that is not a gift: the verb refuses.
	st := newGovStub(t, "not json", http.StatusOK)
	code, _, _ = execGuild(t, "gift", "ada", "bob", "5",
		"--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("gift on a non-gift answer: exit %d, want 1", code)
	}
}

func TestGovernanceVerbsConfigFaults(t *testing.T) {
	// A malformed config: a usage error, the daemon's own rule.
	bad := writeMemberConfig(t, "bogus_key: 1\n")
	code, _, _ := execGuild(t, "member", "elevate", "ada",
		"--reason", "x", "--config", bad)
	if code != 2 {
		t.Fatalf("malformed config: exit %d, want 2", code)
	}
	code, _, _ = execGuild(t, "gift", "ada", "bob", "5",
		"--config", bad)
	if code != 2 {
		t.Fatalf("malformed config gift: exit %d, want 2", code)
	}
	// A tokenfile that is not there: the token fails to resolve.
	missing := writeMemberConfig(t, "tokenfile: /no/such/token/file\n")
	code, _, errOut := execGuild(t, "member", "elevate", "ada",
		"--reason", "x", "--config", missing)
	if code != 2 {
		t.Fatalf("missing tokenfile: exit %d, want 2", code)
	}
	if !strings.Contains(errOut, "token file") {
		t.Errorf("missing tokenfile lost the refusal: %s", errOut)
	}
	code, _, _ = execGuild(t, "gift", "ada", "bob", "5",
		"--config", missing)
	if code != 2 {
		t.Fatalf("missing tokenfile gift: exit %d, want 2", code)
	}
}

func TestGovernanceVerbsRefuseUsage(t *testing.T) {
	t.Setenv("GUILD_TOKEN", "mt_founder_test")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"elevate no name", []string{"member", "elevate"}},
		{"elevate no reason", []string{"member", "elevate", "ada"}},
		{"elevate stray", []string{"member", "elevate", "a", "b"}},
		{"opt-out no name", []string{"member", "opt-out"}},
		{"opt-out no reason", []string{"member", "opt-out", "ada"}},
		{"opt-in no name", []string{"member", "opt-in"}},
		{"opt-in no reason", []string{"member", "opt-in", "ada"}},
		{"draw-cap no reason",
			[]string{"member", "draw-cap", "ada", "5"}},
		{"draw-cap stray",
			[]string{"member", "draw-cap", "ada", "5", "stray"}},
		{"draw-cap bad cap", []string{"member", "draw-cap", "ada",
			"lots", "--reason", "x"}},
		{"gift bad amount",
			[]string{"gift", "ada", "bob", "abc"}},
		{"gift stray", []string{"gift", "ada", "bob"}},
	} {
		code, _, _ := execGuild(t, tc.args...)
		if code != 2 {
			t.Errorf("%s: exit %d, want 2", tc.name, code)
		}
	}
}
