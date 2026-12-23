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
	"encoding/json"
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
// id, as the real route promises.
type attachHall struct {
	srv    *httptest.Server
	mu     sync.Mutex
	mints  int
	bearer string
}

func newAttachHall(t *testing.T) *attachHall {
	t.Helper()
	h := &attachHall{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /nodes", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.mints++
		h.bearer = r.Header.Get("Authorization")
		n := h.mints
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w,
			`{"member": "ada", "node_id": "n_test%d", "token": "ntok_test%d"}`,
			n, n)
	})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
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
	out := captureVerbErr(t, func() int { return runAttach(args) })
	return out.code, out.err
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
// a second hall call, a new identity on disk.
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
	out := captureVerbErr(t, func() int { return runAttach(args) })
	return out.code, out.err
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
