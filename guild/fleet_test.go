package main

// The fleet verb's tests (#319): the flat list and the model-grouped
// view print what the hall sent, --json renders the hall's answer
// verbatim, a refusal or a malformed answer fails honestly, and the
// token never goes through argv — the refusal names the rule.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fleetStub answers /fleet with a canned snapshot and records the
// last call's path and Bearer. The status defaults to 200.
type fleetStub struct {
	srv    *httptest.Server
	path   string
	bearer string
	body   string
	status int
}

// newFleetStub boots the capture server and closes it with the test.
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

// clearFleetEnv points the verb at a world with no config file and a
// known token, so the test's resolution is the flags' alone.
func clearFleetEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_fleet_test")
	t.Setenv("GUILD_HALL", "")
}

// TestFleetPrint pins the flat view's shape: the count line, one row
// per node with member, state, and models, and the unbound node's
// dash.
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

// TestFleetByModel pins the grouped view: the catalog spine in
// order, the nodes under each model with their state and slots, and
// the cataloged model with no node called out as absent.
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

// TestFleetEmpty pins the honest empty fleet: the sentence that says
// so, and no rows.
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

// TestFleetJSON pins the script's path: --json renders the hall's
// answer verbatim, the same contract as `guild leaderboard --json`.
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

// TestFleetRefused pins the refusal: a non-200 exits 1 and the
// sentence names the verb and the status.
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

// TestFleetPositional pins the token's rule: a secret on argv is
// refused, the refusal names the rule, and the secret never echoes.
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

// TestFleetNotAFleet pins the malformed answer: a 200 that is not
// JSON exits 1 and says the answer is not a fleet view.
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
