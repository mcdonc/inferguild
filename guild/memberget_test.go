package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type jsonStub struct {
	srv    *httptest.Server
	path   string
	bearer string
	body   string
}

func newJSONStub(t *testing.T, body string) *jsonStub {
	t.Helper()
	st := &jsonStub{body: body}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(st.body))
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func TestTabRefusalNamesTheRule(t *testing.T) {
	st := newJSONStub(t, `{}`)
	clearMemberEnv(t)

	code, _, errOut := execGuild(t, "tab", "--hall", st.srv.URL, "mt_secret")
	if code != 2 {
		t.Fatalf("positional: exit = %d, want 2", code)
	}
	for _, want := range []string{
		"takes no arguments",
		"never rides argv",
	} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("the refusal lacks %q:\n%s", want, errOut)
		}
	}
	if strings.Contains(errOut, "mt_secret") {
		t.Fatalf("the refusal echoed the secret:\n%s", errOut)
	}
}

func TestTabJSONVerbatim(t *testing.T) {
	body := `{"member":"cy","balance":-5,"floor":-100,"earnings":0}`
	st := newJSONStub(t, body)
	clearMemberEnv(t)

	code, out, _ := execGuild(t, "tab", "--json", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("--json: exit %d, output %s", code, out)
	}
	if strings.TrimSpace(out) != body {
		t.Fatalf("--json did not render verbatim:\n%s", out)
	}
	if st.path != "/account/tab" {
		t.Fatalf("tab hit %s, want /account/tab", st.path)
	}
}
