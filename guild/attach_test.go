package main

// `guild attach`'s tests (#243 round 4): the identity switch's four
// branches — a fresh machine mints (one POST /nodes, node.json
// written 0600), a re-run adopts (no hall call), --mint replaces
// (a second mint, a fresh secret on disk), and --adopt with
// nothing standing refuses. The engine-config half rides a stub
// engine on loopback so writeConfig's validators pass; the hall is
// a stub that records the mint calls and answers the mint shape
// the real route returns.

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// attachHall is the mint route's stub: it counts the mints, records
// the Bearer, and answers 201 with the reply shape the real route
// carries. mintN is the identity counter — every mint a fresh node
// id, as the real route promises. It also serves the release
// route's trust root (#252): pinBody is the key body answered at
// /release/guild-engine-signing.pub, pinStatus its status, and
// pinFetches counts the fetches — the pin-once proofs read it.
// A nil pinBody answers 404, the hall-without-a-release-set shape.
// sentinelPinDir, when set, makes the release route drop a
// sentinel catalog.pub into that state dir before answering — the
// pin that appears while the fetch is in flight.
type attachHall struct {
	srv    *httptest.Server
	mu     sync.Mutex
	mints  int
	bearer string
	// bodies carries every mint request's body, in order — the
	// replaces field's proof reads it (#245).
	bodies  []string
	pinBody []byte
	pinStat int
	// pinBody nil answers 404; otherwise pinStatus (0 defaults to 200).
	pinFetches     int
	sentinelPinDir string
}

func newAttachHall(t *testing.T) *attachHall {
	t.Helper()
	h := &attachHall{pinStat: http.StatusOK}
	// The served trust root: a freshly minted ed25519 public half,
	// PEM-wrapped the way 'guildhall catalog keygen' prints it.
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	h.pinBody = pem.EncodeToMemory(
		&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /nodes", func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		h.mu.Lock()
		h.mints++
		h.bearer = r.Header.Get("Authorization")
		h.bodies = append(h.bodies, string(buf[:n]))
		cnt := h.mints
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w,
			`{"member": "ada", "node_id": "n_test%d", "token": "ntok_test%d"}`,
			cnt, cnt)
	})
	mux.HandleFunc("GET /release/guild-engine-signing.pub",
		func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			h.pinFetches++
			body, status := h.pinBody, h.pinStat
			sentinel := h.sentinelPinDir
			h.mu.Unlock()
			if body == nil {
				http.NotFound(w, r)
				return
			}
			// The pin that appears mid-fetch: the state dir already
			// exists (attachConfig made it), so the sentinel lands
			// before the reply does.
			if sentinel != "" {
				if err := os.WriteFile(
					filepath.Join(sentinel, "catalog.pub"),
					[]byte("sentinel pin\n"), 0o644,
				); err != nil {
					t.Errorf("sentinel pin: %v", err)
				}
			}
			w.WriteHeader(status)
			_, _ = w.Write(body)
		})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

// setPin overrides the release route's reply — the refusal tests
// serve a body that is not a key, or no route at all (nil body).
func (h *attachHall) setPin(body []byte, status int) {
	h.mu.Lock()
	h.pinBody, h.pinStat = body, status
	h.mu.Unlock()
}

// pinCount is how many times the release route was fetched.
func (h *attachHall) pinCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pinFetches
}

// attachEnv is one test's machine: a state dir, an engine config,
// a hall stub, and the member token piped through the environment
// (the verbs' own order — never argv).
type attachEnv struct {
	hall    *attachHall
	state   string
	tok     string
	machine int
}

func newAttachEnv(t *testing.T) *attachEnv {
	t.Helper()
	e := &attachEnv{
		hall:  newAttachHall(t),
		state: t.TempDir(),
		tok:   "mt_attach_test",
	}
	t.Setenv("GUILD_TOKEN", e.tok)
	t.Setenv("GUILD_HALL", "")
	// The XDG config default must not leak a tokenfile into the
	// test's resolution.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// A developer's real ~/.config/guild/config.yaml must not leak in
	// either: it would fire the misplaced-config warning (#324) and
	// make stderr depend on the home the run happens under. HOME is the
	// Unix variable, USERPROFILE the Windows one; Go's UserHomeDir
	// reads each on its platform.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return e
}

// engineStub boots a loopback engine answering /v1/models with the
// one id the tests attach — writeConfig's probe is not part of
// attach, but the URL's shape is validated, so a live one keeps the
// path honest.
func (e *attachEnv) engineStub(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(
			`{"data":[{"id":"mock-8b-q4"}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// run runs one attach invocation with the model intake and the
// env's state dir, capturing the exit code and stderr.
func (e *attachEnv) run(t *testing.T, extra ...string) (int, string) {
	t.Helper()
	args := append([]string{
		"--hall", e.hall.srv.URL,
		"--engine-url", e.engineStub(t),
		"--model", "mock-8b-q4", "--container", "gguf",
		"--path", "dev/weights", "--quant", "q4_0",
		"--context", "8192",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"),
	}, extra...)
	code, _, errOut := execGuild(t, append([]string{"attach"}, args...)...)
	return code, errOut
}

// nodeJSON reads the state dir's identity.
func (e *attachEnv) nodeJSON(t *testing.T) (nodeID, token string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.state, "node.json"))
	if err != nil {
		t.Fatalf("node.json: %v", err)
	}
	var n struct {
		NodeID string `json:"node_id"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal(b, &n); err != nil {
		t.Fatalf("parse node.json: %v", err)
	}
	return n.NodeID, n.Token
}

// TestAttachFreshMachineMints pins the first run: one mint call
// under the member token, the identity stored 0600, exit 0.
func TestAttachFreshMachineMints(t *testing.T) {
	e := newAttachEnv(t)
	code, errOut := e.run(t)
	if code != 0 {
		t.Fatalf("fresh attach: exit %d, stderr %s", code, errOut)
	}
	if e.hall.mints != 1 {
		t.Fatalf("mints = %d, want 1", e.hall.mints)
	}
	if e.hall.bearer != "Bearer "+e.tok {
		t.Fatalf("bearer = %q, want the member token", e.hall.bearer)
	}
	id, tok := e.nodeJSON(t)
	if id != "n_test1" || tok != "ntok_test1" {
		t.Fatalf("identity = %s/%s", id, tok)
	}
	info, err := os.Stat(filepath.Join(e.state, "node.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("node.json perm %o, want 600", perm)
	}
	// The trust root rides along (#252): the state dir is the whole
	// configuration, so the serve line carries no --engine and no
	// --catalog-key.
	if strings.Contains(errOut, "--engine") ||
		strings.Contains(errOut, "--catalog-key") {
		t.Fatalf("the serve line still carries config flags: %s", errOut)
	}
	if !strings.Contains(errOut, "guild serve --guildhall") ||
		!strings.Contains(errOut, "--state "+e.state) {
		t.Fatalf("the serve line lost its shape: %s", errOut)
	}
}

// ---------------------------------------------------------------- pin

// TestAttachPinsTrustRoot pins the pin (#252): a fresh attach
// fetches the hall's release route once, checks the body parses,
// and writes catalog.pub 0644 — public data, never 0600.
func TestAttachPinsTrustRoot(t *testing.T) {
	e := newAttachEnv(t)
	code, out := e.run(t)
	if code != 0 {
		t.Fatalf("attach: exit %d, stderr %s", code, out)
	}
	if e.hall.pinCount() != 1 {
		t.Fatalf("release route fetched %d times, want 1", e.hall.pinCount())
	}
	got, err := os.ReadFile(filepath.Join(e.state, "catalog.pub"))
	if err != nil {
		t.Fatalf("catalog.pub: %v", err)
	}
	e.hall.mu.Lock()
	want := append([]byte(nil), e.hall.pinBody...)
	e.hall.mu.Unlock()
	if string(got) != string(want) {
		t.Fatalf("pinned body is not the served key:\n got %q\nwant %q",
			got, want)
	}
	info, err := os.Stat(filepath.Join(e.state, "catalog.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("catalog.pub perm %o, want 644 (public data)", perm)
	}
	if !strings.Contains(out, "pinned the catalog trust root") {
		t.Fatalf("the pin never announced itself: %s", out)
	}
}

// TestAttachPinOnce pins the pin-once rule: a standing catalog.pub
// is never overwritten and the route is not fetched at all — an
// operator's, an earlier attach's, or the module's seed owns the
// file.
func TestAttachPinOnce(t *testing.T) {
	e := newAttachEnv(t)
	pinPath := filepath.Join(e.state, "catalog.pub")
	sentinel := []byte("-----BEGIN PUBLIC KEY-----\nstanding\n")
	if err := os.WriteFile(pinPath, sentinel, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := e.run(t)
	if code != 0 {
		t.Fatalf("attach: exit %d, stderr %s", code, out)
	}
	if e.hall.pinCount() != 0 {
		t.Fatalf("a standing pin still fetched the route %d times",
			e.hall.pinCount())
	}
	got, err := os.ReadFile(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(sentinel) {
		t.Fatalf("the standing pin was overwritten: %q", got)
	}
	if !strings.Contains(out, "keeps its catalog trust root") {
		t.Fatalf("the re-run did not say it kept the pin: %s", out)
	}
}

// TestAttachPinRaceKeepsStandingPin is the pin-once guarantee under
// the race the exclusive claim exists for: the pin appears while the
// fetch is in flight — the stub hall drops it into the state dir
// before answering — and attach keeps that pin instead of claiming
// the name. The fetched body must not land.
func TestAttachPinRaceKeepsStandingPin(t *testing.T) {
	e := newAttachEnv(t)
	pinPath := filepath.Join(e.state, "catalog.pub")
	e.hall.sentinelPinDir = e.state
	code, out := e.run(t)
	if code != 0 {
		t.Fatalf("attach: exit %d, stderr %s", code, out)
	}
	if e.hall.pinCount() != 1 {
		t.Fatalf("the race test fetched the route %d times", e.hall.pinCount())
	}
	got, err := os.ReadFile(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "sentinel pin\n" {
		t.Fatalf("the standing pin was overwritten: %q", got)
	}
	if !strings.Contains(out, "keeps its catalog trust root") {
		t.Fatalf("attach did not say it kept the pin: %s", out)
	}
	// The orphan temp must not survive the run.
	matches, _ := filepath.Glob(filepath.Join(e.state, "catalog.pub.tmp-*"))
	if len(matches) != 0 {
		t.Fatalf("orphan temp files left behind: %v", matches)
	}
}

// TestAttachRefusesNonPEMPin pins the parse refusal: the release
// route serves a body that is not a parseable PEM public key,
// attach refuses, and nothing lands in the state dir.
func TestAttachRefusesNonPEMPin(t *testing.T) {
	e := newAttachEnv(t)
	e.hall.setPin([]byte("this is not a key"), http.StatusOK)
	code, out := e.run(t)
	if code != 1 {
		t.Fatalf("non-PEM pin: exit %d, want 1, stderr %s", code, out)
	}
	if !strings.Contains(out, "parseable") {
		t.Fatalf("the refusal does not name the parse: %s", out)
	}
	if _, err := os.Stat(filepath.Join(e.state, "catalog.pub")); err == nil {
		t.Fatal("an unparsed body landed in catalog.pub")
	}
}

// TestAttachRefusesMissingRoute pins the no-key refusal: the hall
// serves no release set, attach refuses naming the route, and the
// fix it offers is the operator's own pin.
func TestAttachRefusesMissingRoute(t *testing.T) {
	e := newAttachEnv(t)
	e.hall.setPin(nil, 0)
	code, out := e.run(t)
	if code != 1 {
		t.Fatalf("missing route: exit %d, want 1, stderr %s", code, out)
	}
	if !strings.Contains(out, "/release/guild-engine-signing.pub") {
		t.Fatalf("the refusal does not name the route: %s", out)
	}
	if !strings.Contains(out, "catalog.pub") {
		t.Fatalf("the refusal does not name the fix: %s", out)
	}
	if _, err := os.Stat(filepath.Join(e.state, "catalog.pub")); err == nil {
		t.Fatal("a missing route wrote a pin")
	}
}

// TestAttachRerunAdopts pins adopt-by-default: the second run makes
// no hall call and the identity stands unchanged.
func TestAttachRerunAdopts(t *testing.T) {
	e := newAttachEnv(t)
	if code, out := e.run(t); code != 0 {
		t.Fatalf("first attach: exit %d, %s", code, out)
	}
	beforeID, beforeTok := e.nodeJSON(t)
	code, out := e.run(t)
	if code != 0 {
		t.Fatalf("re-run attach: exit %d, %s", code, out)
	}
	if e.hall.mints != 1 {
		t.Fatalf("a re-run minted again: %d calls", e.hall.mints)
	}
	afterID, afterTok := e.nodeJSON(t)
	if afterID != beforeID || afterTok != beforeTok {
		t.Fatalf("a re-run replaced the identity: %s -> %s",
			beforeID, afterID)
	}
	if !strings.Contains(out, "keeps its identity") {
		t.Fatalf("the re-run did not say it kept the identity: %s", out)
	}
}

// TestAttachMintFlagReplaces pins --mint: a forced fresh secret,
// a second hall call, a new identity on disk — and the second
// mint carries the identity it replaces (#245), so the hall
// revokes the old row in the same transaction.
func TestAttachMintFlagReplaces(t *testing.T) {
	e := newAttachEnv(t)
	if code, out := e.run(t); code != 0 {
		t.Fatalf("first attach: exit %d, %s", code, out)
	}
	code, out := e.run(t, "--mint")
	if code != 0 {
		t.Fatalf("mint attach: exit %d, %s", code, out)
	}
	if e.hall.mints != 2 {
		t.Fatalf("mints = %d, want 2", e.hall.mints)
	}
	id, tok := e.nodeJSON(t)
	if id != "n_test2" || tok != "ntok_test2" {
		t.Fatalf("the minted replacement = %s/%s", id, tok)
	}
	e.hall.mu.Lock()
	bodies := append([]string(nil), e.hall.bodies...)
	e.hall.mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("mint bodies = %d, want 2", len(bodies))
	}
	// The fresh machine's mint replaces nothing.
	if strings.Contains(bodies[0], "replaces") {
		t.Fatalf("the first mint carries a replaces: %s", bodies[0])
	}
	// The re-mint names the standing identity it supersedes.
	if !strings.Contains(bodies[1], `"replaces":"n_test1"`) {
		t.Fatalf("the re-mint lost the replaced identity: %s", bodies[1])
	}
}

// TestAttachAdoptWithNothingRefuses pins --adopt's error: no
// identity stands, no mint happens, exit 1.
func TestAttachAdoptWithNothingRefuses(t *testing.T) {
	e := newAttachEnv(t)
	code, out := e.run(t, "--adopt")
	if code != 1 {
		t.Fatalf("--adopt with no identity: exit %d, %s", code, out)
	}
	if e.hall.mints != 0 {
		t.Fatalf("--adopt minted anyway: %d calls", e.hall.mints)
	}
	if !strings.Contains(out, "found no identity") {
		t.Fatalf("the refusal does not name the fault: %s", out)
	}
}

// TestAttachMintAdoptComboRefused pins the flags' disagreement:
// exit 2 before anything runs.
func TestAttachMintAdoptComboRefused(t *testing.T) {
	e := newAttachEnv(t)
	code, out := e.run(t, "--mint", "--adopt")
	if code != 2 {
		t.Fatalf("--mint --adopt: exit %d, %s", code, out)
	}
	if e.hall.mints != 0 {
		t.Fatalf("the combo minted: %d calls", e.hall.mints)
	}
}

// ---------------------------------------------------------------- context

// runNoContext runs one attach invocation with the env's state
// dir and the given engine URL, without --context — the intake
// the derivation (#246) fills or refuses.
func (e *attachEnv) runNoContext(
	t *testing.T, engineURL string,
) (int, string) {
	t.Helper()
	args := []string{
		"--hall", e.hall.srv.URL,
		"--engine-url", engineURL,
		"--model", "mock-8b-q4", "--container", "gguf",
		"--path", "dev/weights", "--quant", "q4_0",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"),
	}
	code, _, errOut := execGuild(t, append([]string{"attach"}, args...)...)
	return code, errOut
}

// configContext reads the written engine.json's one model's
// context window.
func configContext(t *testing.T, e *attachEnv) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg engineFile
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Models) != 1 {
		t.Fatalf("config models: %+v", cfg.Models)
	}
	return cfg.Models[0].Context
}

// TestAttachDerivesContextFromEngine pins the derivation: the
// engine states max_model_len, the member omits --context, and
// the config carries the engine's number (#246).
func TestAttachDerivesContextFromEngine(t *testing.T) {
	e := newAttachEnv(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(
		w http.ResponseWriter, _ *http.Request,
	) {
		_, _ = w.Write([]byte(
			`{"data":[{"id":"mock-8b-q4","max_model_len":32768}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	code, out := e.runNoContext(t, srv.URL)
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, out)
	}
	if !strings.Contains(out, "derived") {
		t.Errorf("the note does not name the derivation: %s", out)
	}
	if got := configContext(t, e); got != 32768 {
		t.Errorf("context = %d, want 32768", got)
	}
}

// TestAttachContextRefusesWhenEngineSaysNothing pins the refusal's
// other face: the engine answers but states no window, and the
// intake refusal stands with the reason named (#246).
func TestAttachContextRefusesWhenEngineSaysNothing(t *testing.T) {
	e := newAttachEnv(t)
	code, out := e.runNoContext(t, e.engineStub(t))
	if code != 2 {
		t.Fatalf("exit %d, want 2, stderr %s", code, out)
	}
	if !strings.Contains(out, "--context") {
		t.Errorf("the refusal does not name the fix: %s", out)
	}
	if !strings.Contains(out, "states no context") {
		t.Errorf("the note does not name the engine's silence: %s",
			out)
	}
	// The refusal names only what is missing: --container, --path,
	// and --quant were given, so the diagnosis line must not ask
	// for them. (The usage line below does name every flag — that
	// is the flag set's text, not the diagnosis.)
	line, _, _ := strings.Cut(out, "\n")
	for _, flag := range []string{"--container", "--path", "--quant"} {
		if strings.Contains(line, flag) {
			t.Errorf("the refusal asks for %s though it was given: %q",
				flag, line)
		}
	}
}

// TestAttachNotesNoServedModel pins the absent-model note (#246):
// the engine answers with a list that carries none of the model
// attach named, so the note says the list carries no such model
// and the refusal names the context the engine never offered.
func TestAttachNotesNoServedModel(t *testing.T) {
	e := newAttachEnv(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(
			`{"data":[{"id":"other-model","max_model_len":4096}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	code, out := e.runNoContext(t, srv.URL)
	if code != 2 {
		t.Fatalf("exit %d, want 2, stderr %s", code, out)
	}
	if !strings.Contains(out, "model list carries no") {
		t.Errorf("the note does not name the absent model: %s", out)
	}
}

// TestAttachContextDerivationNamesRefusedScan pins the refused
// URL's note: the engine never answered, the note says so, and
// the intake refusal stands (#246). The scan list is emptied so
// the refusal is deterministic on any machine.
func TestAttachContextDerivationNamesRefusedScan(t *testing.T) {
	e := newAttachEnv(t)
	old := commonEnginePorts
	commonEnginePorts = nil
	defer func() { commonEnginePorts = old }()
	code, out := e.runNoContext(t, closedLoopbackURL(t))
	if code != 2 {
		t.Fatalf("exit %d, want 2, stderr %s", code, out)
	}
	if !strings.Contains(out, "did not answer") {
		t.Errorf("the note does not name the refusal: %s", out)
	}
}

// TestAttachDerivesContextFromDiscoveredEngine pins the two gaps
// meeting: the URL's port is wrong, the scan finds the engine,
// and the context derives from the engine that answered — while
// the config keeps the member's URL and the note names the
// mismatch (#246).
func TestAttachDerivesContextFromDiscoveredEngine(t *testing.T) {
	e := newAttachEnv(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(
		w http.ResponseWriter, _ *http.Request,
	) {
		_, _ = w.Write([]byte(
			`{"data":[{"id":"mock-8b-q4","max_model_len":32768}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	old := commonEnginePorts
	commonEnginePorts = []int{portOf(t, srv.URL)}
	defer func() { commonEnginePorts = old }()
	dead := closedLoopbackURL(t)
	code, out := e.runNoContext(t, dead)
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, out)
	}
	if !strings.Contains(out, "answered at") {
		t.Errorf("the note does not name the mismatch: %s", out)
	}
	if got := configContext(t, e); got != 32768 {
		t.Errorf("context = %d, want 32768", got)
	}
	b, err := os.ReadFile(filepath.Join(e.state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg engineFile
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.URL != dead {
		t.Errorf("config url = %s, want the member's %s",
			cfg.URL, dead)
	}
}
