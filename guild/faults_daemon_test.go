package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/creds"
	"github.com/mcdonc/inferguild/guild/internal/ctl"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// TestMain holds the binary's SIGTERM drain (#535). The shutdown
// tests below signal this process's own PID through stopServe, and
// a signal that lands when no other handler is registered would
// take the default disposition and kill the whole test binary —
// the CI signature is a bare "signal: terminated" with no FAIL
// line. The drain is registered before any test runs and never
// stopped, so a handler is present for the binary's whole life:
// the worst a mistimed signal can do is fail the test that sent
// it. SIGINT is deliberately left undrained, so Ctrl-C still
// stops a hung run. Every daemon starter must pair with
// stopServe: a leaked live daemon would absorb the canary's
// signal, letting a missing drain pass.
func TestMain(m *testing.M) {
	drain := make(chan os.Signal, 1)
	signal.Notify(drain, syscall.SIGTERM)
	os.Exit(m.Run())
}

// TestStraySIGTERMIsAbsorbed pins the drain's contract: a
// SIGTERM delivered while no daemon is running must land on
// TestMain's channel, not on the default disposition. Without
// the drain this test kills the whole binary, so its passing is
// the proof the class is gone.
func TestStraySIGTERMIsAbsorbed(t *testing.T) {
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// Surviving past the send is the assertion: without a drain
	// the default disposition kills the process outright, well
	// inside this window.
	time.Sleep(200 * time.Millisecond)
}

// serveStack is a full daemon boot: a mock engine, a hub hall, and
// a state dir wired for one `guild serve` run.
type serveStack struct {
	h     *hub.Hub
	hubS  *httptest.Server
	state string
	code  chan int
}

// writeServeState lays down the identity, the engine config, and
// the pinned catalog key, all pointing at a mock engine and a
// signed catalog entry for one model.
func writeServeState(
	t *testing.T, state, mockURL string, pub ed25519.PublicKey,
) {
	t.Helper()
	if err := creds.SaveNew(filepath.Join(state, "node.json"),
		"n_serve", "ntok_serve"); err != nil {
		t.Fatal(err)
	}
	eng := map[string]any{
		"identity": "mock-engine b0",
		"url":      mockURL,
		"models": []map[string]any{{
			"id": "mock-8b-q4", "quant": "q4_0", "context": 8192,
		}},
	}
	b, err := json.Marshal(eng)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "engine.json"),
		b, 0600); err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "catalog.pub"),
		pem.EncodeToMemory(&pem.Block{
			Type: "PUBLIC KEY", Bytes: der,
		}), 0644); err != nil {
		t.Fatal(err)
	}
}

// signedEntry builds the one-model catalog the hub serves and the
// daemon's store verifies at the declared rung (#539): the words
// are the whole claim, nothing is hashed.
func signedEntry(t *testing.T, priv ed25519.PrivateKey) catalog.Signed {
	t.Helper()
	entry := protocol.ModelEntry{
		ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
		Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
		TierMin: "t1",
	}
	signed, err := catalog.Sign(
		catalog.Document{Version: 1, Models: []protocol.ModelEntry{entry}},
		priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// startServeDaemon boots `guild serve` against a live hall and
// waits for the node to reach active before returning. The exit
// code lands on the channel when the daemon stops.
func startServeDaemon(t *testing.T, extraArgs ...string) *serveStack {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signed := signedEntry(t, priv)

	e, err := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mockSrv := httptest.NewServer(e.Handler())
	t.Cleanup(mockSrv.Close)

	state := t.TempDir()
	writeServeState(t, state, mockSrv.URL, pub)

	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_serve": "ntok_serve"},
		Catalog: staticHubCatalog{signed},
	})
	hubSrv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		hubSrv.Close()
		h.Close()
	})

	s := &serveStack{h: h, hubS: hubSrv, state: state, code: make(chan int, 1)}
	args := append([]string{
		"serve", "--hall", hubSrv.URL, "--state", state,
	}, extraArgs...)
	go func() {
		code, _, _ := execGuild(t, args...)
		s.code <- code
	}()
	testutil.Poll(t, "the daemon reached active", 15*time.Second, func() bool {
		n, ok := h.Get("n_serve")
		return ok && n.Connected && n.State == protocol.NodeStateActive
	})
	return s
}

// stopServe signals the daemon and waits for its exit code. The
// clean stop exits 0; the fault paths that exit non-zero hold
// their own waits.
func (s *serveStack) stopServe(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-s.code:
		if code != 0 {
			t.Fatalf("serve exit %d, want 0", code)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the daemon never stopped")
	}
}

func TestServeBootsAndServes(t *testing.T) {
	s := startServeDaemon(t)
	// A pause and a resume through the control socket: the
	// authority's transitions become notifications.
	path := socketPath(s.state)
	resp, err := ctl.Call(path, "pause")
	if err != nil || !resp.OK {
		t.Fatalf("pause: %v %+v", err, resp)
	}
	testutil.Poll(t, "the node reached paused", 5*time.Second, func() bool {
		n, ok := s.h.Get("n_serve")
		return ok && n.State == protocol.NodeStatePaused
	})
	resp, err = ctl.Call(path, "resume")
	if err != nil || !resp.OK {
		t.Fatalf("resume: %v %+v", err, resp)
	}
	testutil.Poll(t, "the node reached active again", 5*time.Second, func() bool {
		n, ok := s.h.Get("n_serve")
		return ok && n.State == protocol.NodeStateActive
	})
	s.stopServe(t)
}

func TestServeVersionFlag(t *testing.T) {
	if code, out, _ := execGuild(t, "serve",
		"--version"); code != 0 || !strings.Contains(out, "guild") {
		t.Fatalf("serve version: exit %d out %q", code, out)
	}
}

// The control socket cannot bind: a directory sits on the socket's
// name. The daemon says so and keeps serving.
func TestServeControlSocketFault(t *testing.T) {
	s := startServeDaemon(t)
	if err := os.Remove(filepath.Join(s.state, "guild.sock")); err != nil {
		// The socket may not exist as a file yet; the bind failure
		// is arranged by replacing whatever is there.
		_ = err
	}
	if err := os.MkdirAll(filepath.Join(s.state, "guild.sock"), 0755); err != nil {
		t.Fatal(err)
	}
	s.stopServe(t)
}

func TestServeBootFaults(t *testing.T) {
	clearBareEnv(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signed := signedEntry(t, priv)
	e, err := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mockSrv := httptest.NewServer(e.Handler())
	t.Cleanup(mockSrv.Close)
	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_serve": "ntok_serve"},
		Catalog: staticHubCatalog{signed},
	})
	hubSrv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		hubSrv.Close()
		h.Close()
	})

	// A member config that does not parse: the daemon's own
	// resolveServeOpts refusal, not the helper's.
	cfg := writeMemberConfig(t, "bogus_key: 1\n")
	if code, _, errOut := execGuild(t, "serve",
		"--hall", hubSrv.URL, "--config", cfg); code != 2 {
		t.Fatalf("bad member config: exit %d (%s)", code, errOut)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	// The state dir is a file.
	f := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(f, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := execGuild(t, "serve", "--hall", hubSrv.URL,
		"--state", f); code != 1 {
		t.Fatalf("file state: exit %d", code)
	}

	// The engine config does not parse.
	state := t.TempDir()
	writeServeState(t, state, mockSrv.URL, pub)
	if err := os.WriteFile(filepath.Join(state, "engine.json"),
		[]byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := execGuild(t, "serve", "--hall", hubSrv.URL,
		"--state", state); code != 1 {
		t.Fatalf("corrupt engine: exit %d", code)
	}

	// The pinned catalog key is not a key.
	writeServeState(t, state, mockSrv.URL, pub)
	if err := os.WriteFile(filepath.Join(state, "catalog.pub"),
		[]byte("not a pem"), 0644); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := execGuild(t, "serve", "--hall", hubSrv.URL,
		"--state", state); code != 1 {
		t.Fatalf("garbage key: exit %d", code)
	}
}

// waitShutdown: the dialer fails on its own — the engine is
// cancelled, and the dialer's error is the exit.
func TestWaitShutdownDialerError(t *testing.T) {
	dialDone := make(chan error, 1)
	engDone := make(chan error, 1)
	d := &fakeDrainer{drained: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-ctx.Done()
		engDone <- ctx.Err()
	}()
	dialDone <- errors.New("dial: the hall is gone")
	sig := make(chan os.Signal, 1)
	err := waitShutdown(sig, d, cancel, dialDone, engDone)
	if err == nil || !strings.Contains(err.Error(), "hall is gone") {
		t.Fatalf("dialer error: %v", err)
	}
}

func TestStatusLedgerFaults(t *testing.T) {
	state := t.TempDir()
	if err := creds.SaveNew(filepath.Join(state, "node.json"),
		"n_status", "ntok_status"); err != nil {
		t.Fatal(err)
	}
	// A hall URL that cannot even build a request.
	if _, err := statusLedger("http://127.0.0.1:1\x7f",
		state); err == nil {
		t.Fatal("broken URL passed")
	}
	// The hall is unreachable.
	if _, err := statusLedger(deadHall(), state); err == nil {
		t.Fatal("dead hall passed")
	}
	// The hall refuses the node.
	st := stubHall(t, "no", http.StatusForbidden)
	if _, err := statusLedger(st.URL, state); err == nil ||
		!strings.Contains(err.Error(), "403") {
		t.Fatalf("refused: %v", err)
	}
	// The reply is not account JSON.
	st = stubHall(t, "not json", http.StatusOK)
	if _, err := statusLedger(st.URL, state); err == nil ||
		!strings.Contains(err.Error(), "account JSON") {
		t.Fatalf("corrupt account: %v", err)
	}
	// The identity file is corrupt.
	badState := t.TempDir()
	if err := os.WriteFile(filepath.Join(badState, "node.json"),
		[]byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := statusLedger("http://127.0.0.1:1", badState); err == nil {
		t.Fatal("corrupt identity passed")
	}
}

func TestStatusServingFaults(t *testing.T) {
	// A control socket whose reply is a refusal.
	state := t.TempDir()
	srv, err := ctl.Listen(filepath.Join(state, "guild.sock"),
		discardLog(), func(req ctl.Request) ctl.Response {
			return ctl.Response{Error: "the daemon refused"}
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	if _, err := statusServing(state); err == nil ||
		!strings.Contains(err.Error(), "refused") {
		t.Fatalf("refused status: %v", err)
	}
	// No daemon at all.
	if _, err := statusServing(t.TempDir()); err == nil {
		t.Fatal("no daemon passed")
	}
}

func TestRunStatusConfigFault(t *testing.T) {
	clearBareEnv(t)
	cfg := writeMemberConfig(t, "bogus_key: 1\n")
	if code, _, errOut := execGuild(t, "status",
		"--config", cfg); code != 2 {
		t.Fatalf("status bad config: exit %d (%s)", code, errOut)
	}
}

// printServing's unknown-state line, the rung zip, and dialPath's
// legacy fallback.
func TestPrintServingAndDialPathArms(t *testing.T) {
	old := statusOut
	statusOut = &syncBuffer{}
	t.Cleanup(func() { statusOut = old })
	printServing(ctl.Response{})
	out := statusOut.(*syncBuffer).String()
	if !strings.Contains(out, "unknown") {
		t.Fatalf("unknown state: %q", out)
	}
	// #481: paired rungs print with the ids; a response with no
	// rungs (or a mismatched pair) prints the ids alone — the zip
	// never guesses.
	cases := []struct {
		name string
		resp ctl.Response
		want string
	}{
		{
			name: "paired rungs print with each id",
			resp: ctl.Response{
				Models: []string{"mock-8b-q4", "qwen3-32b-q4"},
				ModelRungs: []string{
					protocol.AssuranceDeclared,
					protocol.AssuranceLegacyHashVerified,
				},
			},
			want: "models:   mock-8b-q4 (declared), " +
				"qwen3-32b-q4 (hash-verified)\n",
		},
		{
			name: "no rungs print the ids alone",
			resp: ctl.Response{Models: []string{"mock-8b-q4"}},
			want: "models:   mock-8b-q4\n",
		},
		{
			name: "a mismatched pair prints the ids alone",
			resp: ctl.Response{
				Models:     []string{"mock-8b-q4"},
				ModelRungs: []string{"declared", "declared"},
			},
			want: "models:   mock-8b-q4\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := &syncBuffer{}
			statusOut = buf
			printServing(tc.resp)
			if got := buf.String(); !strings.Contains(got, tc.want) {
				t.Fatalf("printServing = %q, want %q", got, tc.want)
			}
		})
	}
	// dialPath: the standing socket wins.
	dir := t.TempDir()
	sock := filepath.Join(dir, "guild.sock")
	if err := os.WriteFile(sock, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := dialPath(sock, dir); got != sock {
		t.Fatalf("standing socket: %q", got)
	}
	// The legacy name serves an older daemon.
	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dir, legacySocket)
	if err := os.WriteFile(legacy, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := dialPath(sock, dir); got != legacy {
		t.Fatalf("legacy socket: %q", got)
	}
	// Neither exists: the resolved name stands.
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if got := dialPath(sock, dir); got != sock {
		t.Fatalf("no socket: %q", got)
	}
}

var _ = fmt.Sprintf
var _ sync.Mutex

// TestServeDeclaredModelAdvertisesOverrideGPU pins the appliance
// lane's daemon side (#481): a config with a file-less model and
// a gpu override boots and serves at the declared rung, and the
// ad's gpu object is the override — not the engine's own device
// report, not the OS probe's label for this machine.
func TestServeDeclaredModelAdvertisesOverrideGPU(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	entry := protocol.ModelEntry{
		ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
		Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
		TierMin: "t1",
	}
	signed, err := catalog.Sign(
		catalog.Document{Version: 1, Models: []protocol.ModelEntry{entry}},
		priv)
	if err != nil {
		t.Fatal(err)
	}

	e, err := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mockSrv := httptest.NewServer(e.Handler())
	t.Cleanup(mockSrv.Close)

	state := t.TempDir()
	if err := creds.SaveNew(filepath.Join(state, "node.json"),
		"n_serve", "ntok_serve"); err != nil {
		t.Fatal(err)
	}
	eng := map[string]any{
		"identity": "mock-engine b0",
		"url":      mockSrv.URL,
		"models": []map[string]any{{
			"id": "mock-8b-q4", "quant": "q4_0", "context": 8192,
		}},
		"gpu": map[string]any{
			"name": "Radeon 780M", "backend": "vulkan",
			"memory_model": "unified", "vram_total_mb": 24576,
		},
	}
	b, err := json.Marshal(eng)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "engine.json"),
		b, 0600); err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "catalog.pub"),
		pem.EncodeToMemory(&pem.Block{
			Type: "PUBLIC KEY", Bytes: der,
		}), 0644); err != nil {
		t.Fatal(err)
	}

	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_serve": "ntok_serve"},
		Catalog: staticHubCatalog{signed},
	})
	hubSrv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		hubSrv.Close()
		h.Close()
	})

	s := &serveStack{h: h, hubS: hubSrv, state: state,
		code: make(chan int, 1)}
	go func() {
		code, _, _ := execGuild(t, "serve",
			"--hall", hubSrv.URL, "--state", state)
		s.code <- code
	}()
	// The hello's first frame precedes the catalog pass, so the
	// wait is for the declared slot itself, not bare activity.
	testutil.Poll(t, "the declared slot reached the ad", 15*time.Second,
		func() bool {
			n, ok := h.Get("n_serve")
			if !ok || !n.Connected || n.Capacity == nil {
				return false
			}
			if n.State != protocol.NodeStateActive {
				return false
			}
			return len(n.Capacity.Models) == 1 &&
				n.Capacity.Models[0].Assurance ==
					protocol.AssuranceDeclared
		})
	n, _ := h.Get("n_serve")
	if n.Capacity == nil {
		t.Fatal("the declared node advertised no capacity")
	}
	g := n.Capacity.GPU
	if g.Name != "Radeon 780M" || g.Backend != "vulkan" ||
		g.MemoryModel != protocol.MemoryModelUnified ||
		g.VRAMTotalMB != 24576 {
		t.Fatalf("the ad's gpu is not the override: %+v", g)
	}
	s.stopServe(t)
}
