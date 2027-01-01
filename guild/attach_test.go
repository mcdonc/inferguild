package main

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

type attachHall struct {
	srv    *httptest.Server
	mu     sync.Mutex
	mints  int
	bearer string

	bodies  []string
	pinBody []byte
	pinStat int

	pinFetches     int
	sentinelPinDir string
}

func newAttachHall(t *testing.T) *attachHall {
	t.Helper()
	h := &attachHall{pinStat: http.StatusOK}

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

func (h *attachHall) setPin(body []byte, status int) {
	h.mu.Lock()
	h.pinBody, h.pinStat = body, status
	h.mu.Unlock()
}

func (h *attachHall) pinCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pinFetches
}

type attachEnv struct {
	hall  *attachHall
	state string
	tok   string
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

func (e *attachEnv) run(t *testing.T, extra ...string) (int, string) {
	t.Helper()
	args := append([]string{
		"--hall", e.hall.srv.URL,
		"--engine-url", e.engineStub(t),
		"--model", "mock-8b-q4",
		"--quant", "q4_0",
		"--context", "8192",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"),
	}, extra...)
	code, _, errOut := execGuild(t, append([]string{"attach"}, args...)...)
	return code, errOut
}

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

// TestAttachHealthPathFlagLands pins #505's attach intake: a
// --health-path flag lands on the written engine.json, so a
// K8s-shaped engine attaches with its own health path stated.
func TestAttachHealthPathFlagLands(t *testing.T) {
	e := newAttachEnv(t)
	if code, errOut := e.run(t, "--health-path", "/healthz"); code != 0 {
		t.Fatalf("attach: exit %d: %s", code, errOut)
	}
	b, err := os.ReadFile(filepath.Join(e.state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		HealthPath string `json:"health_path"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.HealthPath != "/healthz" {
		t.Errorf("health_path = %q, want /healthz", cfg.HealthPath)
	}
}

// TestAttachRefusesBadHealthPath pins #505's intake refusal: a
// --health-path the probe cannot send refuses the attach, and the
// message names the flag's value — the member's own typo, not a
// hand-edited file's.
func TestAttachRefusesBadHealthPath(t *testing.T) {
	e := newAttachEnv(t)
	code, errOut := e.run(t, "--health-path", "healthz")
	if code == 0 {
		t.Fatalf("attach: exit 0, want a refusal: %s", errOut)
	}
	if !strings.Contains(errOut, "no leading slash") {
		t.Errorf("stderr = %q, want the no-leading-slash refusal", errOut)
	}
}

// TestAttachParallelFlagLands pins #531's attach intake: a
// --parallel flag lands on the written engine.json, stating the
// concurrency an engine that speaks no /slots never reports
// itself.
func TestAttachParallelFlagLands(t *testing.T) {
	e := newAttachEnv(t)
	if code, errOut := e.run(t, "--parallel", "4"); code != 0 {
		t.Fatalf("attach: exit %d: %s", code, errOut)
	}
	cfg, err := loadEngineConfig(filepath.Join(e.state, "engine.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Parallel != 4 {
		t.Errorf("parallel = %d, want 4", cfg.Parallel)
	}
}

// TestAttachIdentityDefaultFillsAnEmptyIdentity pins #562: the
// "attached" default stands in when the config does not carry an
// identity yet — the file absent, or an empty identity standing in
// it. A config that carries a label keeps its own.
func TestAttachIdentityDefaultFillsAnEmptyIdentity(t *testing.T) {
	e := newAttachEnv(t)
	enginePath := filepath.Join(e.state, "engine.json")
	if err := os.WriteFile(enginePath,
		[]byte(`{"identity":"","url":"http://127.0.0.1:8000","models":[]}`),
		0o644); err != nil {
		t.Fatal(err)
	}
	if code, errOut := e.run(t); code != 0 {
		t.Fatalf("empty-identity attach: exit %d, stderr %s", code, errOut)
	}
	if cfg := readEngineFile(t, e); cfg.Identity != "attached" {
		t.Errorf("identity = %q, want the default", cfg.Identity)
	}
	// A config that carries a label keeps its own: the default
	// never overwrites a standing identity.
	e2 := newAttachEnv(t)
	if err := os.WriteFile(filepath.Join(e2.state, "engine.json"),
		[]byte(`{"identity":"vllm 0.8","url":"http://127.0.0.1:8000",`+
			`"models":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, errOut := e2.run(t); code != 0 {
		t.Fatalf("standing-identity attach: exit %d, stderr %s", code, errOut)
	}
	if cfg := readEngineFile(t, e2); cfg.Identity != "vllm 0.8" {
		t.Errorf("identity = %q, want the config's own label", cfg.Identity)
	}
}

// TestAttachNoModelParallelChangesStandingConfig pins #531's
// re-point half through the CLI: a no-model run stating only
// --parallel changes the standing config's value, notes the
// change, and names the restart that applies it. No --engine-url
// is stated, so the URL and the models keep their lanes.
func TestAttachNoModelParallelChangesStandingConfig(t *testing.T) {
	e := newAttachEnv(t)
	if code, errOut := e.run(t, "--parallel", "2"); code != 0 {
		t.Fatalf("attach: exit %d: %s", code, errOut)
	}
	code, _, errOut := execGuild(t, "attach",
		"--hall", e.hall.srv.URL,
		"--parallel", "5",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"))
	if code != 0 {
		t.Fatalf("the parallel re-run: exit %d, stderr %s", code, errOut)
	}
	if !strings.Contains(errOut, "parallel changed: 2 -> 5") {
		t.Errorf("the re-run did not note the change: %s", errOut)
	}
	if !strings.Contains(errOut, "restart") {
		t.Errorf("the re-run did not name the restart: %s", errOut)
	}
	cfg := readEngineFile(t, e)
	if cfg.Parallel != 5 {
		t.Fatalf("parallel = %d, want 5", cfg.Parallel)
	}
	if cfg.URL == "" || len(cfg.Models) != 1 {
		t.Fatalf("the parallel-only run moved the config: %+v", cfg)
	}
}

// TestAttachNoModelHealthPathAlone pins the re-point trigger's
// widened facts: a no-model run stating only --health-path reaches
// the re-point pipeline and lands the path on the standing
// config. Before #531 the pipeline ran only when --engine-url was
// stated, so a health path alone touched nothing.
func TestAttachNoModelHealthPathAlone(t *testing.T) {
	e := newAttachEnv(t)
	if code, errOut := e.run(t); code != 0 {
		t.Fatalf("attach: exit %d: %s", code, errOut)
	}
	code, _, errOut := execGuild(t, "attach",
		"--hall", e.hall.srv.URL,
		"--health-path", "/healthz",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"))
	if code != 0 {
		t.Fatalf("the health-path re-run: exit %d, stderr %s", code, errOut)
	}
	cfg := readEngineFile(t, e)
	if cfg.HealthPath != "/healthz" {
		t.Fatalf("health_path = %q, want /healthz", cfg.HealthPath)
	}
	if cfg.URL == "" || len(cfg.Models) != 1 {
		t.Fatalf("the health-path-only run moved the config: %+v", cfg)
	}
}

// TestAttachNoModelAPIKeyEnvAlone pins the same widening for the
// credential: a no-model run stating only --engine-api-key-env
// records the $VAR form on the standing config, the secret
// staying out of the file.
func TestAttachNoModelAPIKeyEnvAlone(t *testing.T) {
	e := newAttachEnv(t)
	if code, errOut := e.run(t); code != 0 {
		t.Fatalf("attach: exit %d: %s", code, errOut)
	}
	t.Setenv("GUILD_TEST_REPOINT_KEY", "k")
	code, _, errOut := execGuild(t, "attach",
		"--hall", e.hall.srv.URL,
		"--engine-api-key-env", "GUILD_TEST_REPOINT_KEY",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"))
	if code != 0 {
		t.Fatalf("the credential re-run: exit %d, stderr %s", code, errOut)
	}
	cfg := readEngineFile(t, e)
	if cfg.APIKey != "$GUILD_TEST_REPOINT_KEY" {
		t.Fatalf("api_key = %q, want $GUILD_TEST_REPOINT_KEY", cfg.APIKey)
	}
}

// TestAttachNoModelNoFactsTouchesNothing pins the no-op branch: a
// no-model run that states none of the re-point's facts leaves
// the config byte-for-byte alone — the run re-pins the trust root
// and re-adopts the identity, nothing more.
func TestAttachNoModelNoFactsTouchesNothing(t *testing.T) {
	e := newAttachEnv(t)
	if code, errOut := e.run(t); code != 0 {
		t.Fatalf("attach: exit %d: %s", code, errOut)
	}
	before, err := os.ReadFile(filepath.Join(e.state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	code, _, errOut := execGuild(t, "attach",
		"--hall", e.hall.srv.URL,
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"))
	if code != 0 {
		t.Fatalf("the no-op re-run: exit %d, stderr %s", code, errOut)
	}
	after, err := os.ReadFile(filepath.Join(e.state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("the no-op re-run rewrote the config:\n%s", after)
	}
}

// TestAttachRefusesParallelLessThanOne pins #531's intake
// refusal: --parallel 0 is a stated nothing, not an absent flag,
// and it refuses at intake with the member's typo named — before
// any config is written.
func TestAttachRefusesParallelLessThanOne(t *testing.T) {
	e := newAttachEnv(t)
	code, errOut := e.run(t, "--parallel", "0")
	if code != 2 {
		t.Fatalf("attach --parallel 0: exit %d, stderr %s", code, errOut)
	}
	if !strings.Contains(errOut, "less than one") {
		t.Errorf("stderr = %q, want the less-than-one refusal", errOut)
	}
	if _, err := os.Stat(filepath.Join(e.state, "engine.json")); err == nil {
		t.Errorf("the refused run wrote a config")
	}
}

func TestAttachRefusesContainerFlags(t *testing.T) {
	e := newAttachEnv(t)
	for _, pair := range [][]string{
		{"--container", "gguf"}, {"--path", "dev/weights"},
		{"--file", "new-model.gguf"},
	} {
		code, errOut := e.run(t, pair...)
		if code == 0 {
			t.Errorf("attach %s: exit 0, want an unknown-flag refusal",
				pair[0])
		}
		if !strings.Contains(errOut, "unknown flag: "+pair[0]) {
			t.Errorf("attach %s: stderr %q, want the unknown-flag error",
				pair[0], errOut)
		}
	}
}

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

	if strings.Contains(errOut, "--engine") ||
		strings.Contains(errOut, "--catalog-key") {
		t.Fatalf("the serve line still carries config flags: %s", errOut)
	}
	if !strings.Contains(errOut, "guild serve --hall") ||
		!strings.Contains(errOut, "--state "+e.state) {
		t.Fatalf("the serve line lost its shape: %s", errOut)
	}
}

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

	matches, _ := filepath.Glob(filepath.Join(e.state, "catalog.pub.tmp-*"))
	if len(matches) != 0 {
		t.Fatalf("orphan temp files left behind: %v", matches)
	}
}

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

	if strings.Contains(bodies[0], "replaces") {
		t.Fatalf("the first mint carries a replaces: %s", bodies[0])
	}

	if !strings.Contains(bodies[1], `"replaces":"n_test1"`) {
		t.Fatalf("the re-mint lost the replaced identity: %s", bodies[1])
	}
}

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

func (e *attachEnv) runNoContext(
	t *testing.T, engineURL string,
) (int, string) {
	t.Helper()
	args := []string{
		"--hall", e.hall.srv.URL,
		"--engine-url", engineURL,
		"--model", "mock-8b-q4",
		"--quant", "q4_0",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"),
	}
	code, _, errOut := execGuild(t, append([]string{"attach"}, args...)...)
	return code, errOut
}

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

	line, _, _ := strings.Cut(out, "\n")
	if strings.Contains(line, "--quant") {
		t.Errorf("the refusal asks for --quant though it was given: %q",
			line)
	}
}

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

// attachArgs is one model run's full flag set: attach through the
// CLI with the facts spelled, context stated so derivation stays
// out of the way.
func (e *attachEnv) attachRun(
	t *testing.T, model, engineURL string,
) (int, string) {
	t.Helper()
	args := []string{
		"--hall", e.hall.srv.URL,
		"--engine-url", engineURL,
		"--model", model,
		"--quant", "q4_0",
		"--context", "8192",
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"),
	}
	code, _, errOut := execGuild(t, append([]string{"attach"}, args...)...)
	return code, errOut
}

func readEngineFile(t *testing.T, e *attachEnv) engineFile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg engineFile
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestAttachSecondURLKeepsTheFirstsModel is #394's repro: a second
// model at a different engine URL must not re-point the first. The
// second model takes its own URL (#81's map); the shared URL the
// first model resolves to stands.
func TestAttachSecondURLKeepsTheFirstsModel(t *testing.T) {
	e := newAttachEnv(t)
	u1, u2 := e.engineStub(t), e.engineStub(t)
	if code, out := e.attachRun(t, "m-a", u1); code != 0 {
		t.Fatalf("first attach: exit %d, stderr %s", code, out)
	}
	code, out := e.attachRun(t, "m-b", u2)
	if code != 0 {
		t.Fatalf("second attach: exit %d, stderr %s", code, out)
	}
	if !strings.Contains(out, "model url set") {
		t.Errorf("the second run did not note its own url: %s", out)
	}
	cfg := readEngineFile(t, e)
	if cfg.URL != u1 {
		t.Fatalf("shared url = %s, want the first run's %s", cfg.URL, u1)
	}
	if len(cfg.Models) != 2 {
		t.Fatalf("models: %+v", cfg.Models)
	}
	if cfg.Models[0].ID != "m-a" || cfg.Models[0].URL != "" {
		t.Fatalf("m-a left the shared lane: %+v", cfg.Models[0])
	}
	if cfg.Models[1].ID != "m-b" || cfg.Models[1].URL != u2 {
		t.Fatalf("m-b missed its own url: %+v", cfg.Models[1])
	}
}

// TestAttachNoModelRepointDropsTheOldURLsModels walks the engine
// move: the no-model run re-points the shared URL, and the models
// it served leave the offer. A model with its own URL stays.
func TestAttachNoModelRepointDropsTheOldURLsModels(t *testing.T) {
	e := newAttachEnv(t)
	u1, u2, u3 := e.engineStub(t), e.engineStub(t), e.engineStub(t)
	if code, out := e.attachRun(t, "m-a", u1); code != 0 {
		t.Fatalf("first attach: exit %d, stderr %s", code, out)
	}
	if code, out := e.attachRun(t, "m-b", u2); code != 0 {
		t.Fatalf("second attach: exit %d, stderr %s", code, out)
	}
	code, _, errOut := execGuild(t, "attach",
		"--hall", e.hall.srv.URL,
		"--engine-url", u3,
		"--state", e.state,
		"--engine", filepath.Join(e.state, "engine.json"))
	if code != 0 {
		t.Fatalf("the re-point: exit %d, stderr %s", code, errOut)
	}
	if !strings.Contains(errOut, "left the offer") {
		t.Errorf("the re-point did not name the drop: %s", errOut)
	}
	cfg := readEngineFile(t, e)
	if cfg.URL != u3 {
		t.Fatalf("shared url = %s, want the re-point's %s", cfg.URL, u3)
	}
	if len(cfg.Models) != 1 || cfg.Models[0].ID != "m-b" {
		t.Fatalf("models: %+v", cfg.Models)
	}
	if cfg.Models[0].URL != u2 {
		t.Fatalf("m-b's own url moved: %+v", cfg.Models[0])
	}
}
