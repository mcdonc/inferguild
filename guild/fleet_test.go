package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fleetStub struct {
	srv    *httptest.Server
	path   string
	bearer string
	body   string
	status int
}

func newFleetStub(t *testing.T, body string, status int) *fleetStub {
	t.Helper()
	if status == 0 {
		status = http.StatusOK
	}
	st := &fleetStub{body: body, status: status}
	mux := http.NewServeMux()
	mux.HandleFunc("/fleet", func(w http.ResponseWriter, r *http.Request) {
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		w.WriteHeader(st.status)
		_, _ = w.Write([]byte(st.body))
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func clearFleetEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_fleet_test")
	t.Setenv("GUILD_HALL", "")
}

func TestFleetPrint(t *testing.T) {
	st := newFleetStub(t, `{
		"nodes": [
			{"id":"node-1","member":"alice","connected":true,
			 "state":"active","last_seen":"2026-12-25T12:00:00Z",
			 "models":[{"id":"mock-8b-q4","slots_free":3}]},
			{"id":"node-2","member":"","connected":false,
			 "state":"offline","models":[]}
		],
		"catalog": ["mock-8b-q4","lonely-model"]
	}`, 0)
	clearFleetEnv(t)

	code, out, _ := execGuild(t, "fleet", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("fleet: exit %d, output %s", code, out)
	}
	if st.path != "/fleet" {
		t.Fatalf("the verb did not read the fleet: hit %s", st.path)
	}
	if st.bearer != "Bearer mt_fleet_test" {
		t.Fatalf("the key did not ride the header: %q", st.bearer)
	}
	for _, want := range []string{
		"the fleet — 2 nodes, 1 connected",
		"node-1  alice  active",
		"mock-8b-q4 (3 slots free)",
		"node-2  -  offline",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestFleetByModel(t *testing.T) {
	st := newFleetStub(t, `{
		"nodes": [
			{"id":"node-1","member":"alice","connected":true,
			 "state":"active","models":[{"id":"mock-8b-q4","slots_free":3}]},
			{"id":"node-2","member":"bob","connected":true,
			 "state":"paused","models":[{"id":"mock-8b-q4","slots_free":0}]}
		],
		"catalog": ["mock-8b-q4","lonely-model"]
	}`, 0)
	clearFleetEnv(t)

	code, out, _ := execGuild(t, "fleet", "--by-model",
		"--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("fleet --by-model: exit %d, output %s", code, out)
	}
	for _, want := range []string{
		"the fleet, by model",
		"  mock-8b-q4",
		"    node-1  alice  active  (3 slots free)",
		"    node-2  bob  paused  (0 slots free)",
		"  lonely-model",
		"(no node advertises this)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestFleetEmpty(t *testing.T) {
	st := newFleetStub(t, `{"nodes":[],"catalog":[]}`, 0)
	clearFleetEnv(t)

	code, out, _ := execGuild(t, "fleet", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("empty fleet: exit %d, output %s", code, out)
	}
	if !strings.Contains(out, "the fleet — no nodes") {
		t.Fatalf("the empty fleet does not say so:\n%s", out)
	}
}

func TestFleetJSON(t *testing.T) {
	body := `{"nodes":[{"id":"node-1","member":"alice",` +
		`"connected":true,"state":"active",` +
		`"last_seen":"2026-12-25T12:00:00Z",` +
		`"models":[{"id":"mock-8b-q4","slots_free":3}]}],` +
		`"catalog":["mock-8b-q4"]}`
	st := newFleetStub(t, body, 0)
	clearFleetEnv(t)

	code, out, _ := execGuild(t, "fleet", "--json", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("--json: exit %d, output %s", code, out)
	}
	if strings.TrimSpace(out) != body {
		t.Fatalf("--json did not render the hall's answer verbatim:\n%s",
			out)
	}
}

func TestFleetRefused(t *testing.T) {
	st := newFleetStub(t, `no`, http.StatusUnauthorized)
	clearFleetEnv(t)

	code, _, errOut := execGuild(t, "fleet", "--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("refused: exit = %d, want 1", code)
	}
	if !strings.Contains(errOut, "refused") ||
		!strings.Contains(errOut, "fleet") {
		t.Fatalf("the refusal does not name the verb:\n%s", errOut)
	}
}

func TestFleetPositional(t *testing.T) {
	st := newFleetStub(t, `{}`, 0)
	clearFleetEnv(t)

	code, _, errOut := execGuild(t, "fleet", "--hall", st.srv.URL,
		"mt_secret")
	if code != 2 {
		t.Fatalf("positional: exit = %d, want 2", code)
	}
	if !strings.Contains(errOut, "never") {
		t.Fatalf("the refusal does not name the rule:\n%s", errOut)
	}
	if strings.Contains(errOut, "mt_secret") {
		t.Fatalf("the refusal echoed the secret:\n%s", errOut)
	}
}

func TestFleetNotAFleet(t *testing.T) {
	st := newFleetStub(t, `this is not json`, 0)
	clearFleetEnv(t)

	code, _, errOut := execGuild(t, "fleet", "--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("malformed: exit = %d, want 1", code)
	}
	if !strings.Contains(errOut, "not a fleet view") {
		t.Fatalf("the error does not name the fault:\n%s", errOut)
	}
}
