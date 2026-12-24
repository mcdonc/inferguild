package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/halladdr"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/protocol"
)

// syncBuffer is a mutex-guarded buffer for loggers read while the
// wired components' goroutines still write (the dial test suite's
// pattern).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// e2eIdentity is the engine identity the end-to-end wiring reports.
const e2eIdentity = "mock-engine b0"

// TestEndToEndWiring is issue #16's in-process acceptance: a real
// hub, a real dialer, a real supervisor, a real mock engine — hello
// carries the real engine string, the registry shows the node active
// with models and a benchmark rate, and killing the engine flips the
// node to unhealthy in the guildhall fast enough that only the
// on-change poke (not the 10s heartbeat) can explain it.
func TestEndToEndWiring(t *testing.T) {
	e, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
		TokenDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	mockSrv := httptest.NewServer(e.Handler())
	t.Cleanup(mockSrv.Close)

	hubLog := &syncBuffer{}
	// The catalog loop (#43): the gates read the signed manifest like
	// production's do.
	cl := newCatalogLoop(t, "mock-8b-q4")
	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_e2e": "ntok_e2e"},
		Catalog: cl.Hub,
		Log:     slog.New(slog.NewTextHandler(hubLog, nil)),
	})
	hubSrv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		hubSrv.Close()
		h.Close()
	})

	sup := engine.New(engine.Config{
		Identity: e2eIdentity,
		URL:      mockSrv.URL,
		Models:   []engine.ModelSpec{{ID: "mock-8b-q4"}},
		// main's wiring: the probe seam is installed, not defaulted
		GPUProbe:       gpu.OS,
		Verifier:       cl.Store, // the gates read the signed manifest (#43)
		HealthInterval: 20 * time.Millisecond,
		BenchInterval:  10 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	d := dial.New(dial.Config{
		URL:         hubSrv.URL + "/node",
		Credentials: stubCreds{id: "n_e2e", tok: "ntok_e2e"},
		Daemon:      daemonReport(e2eIdentity),
		Capacity:    sup.Capacity,
		Catalog:     cl.Store.SetCatalog,
	})
	go func() {
		for range sup.Changes() {
			d.Notify()
		}
	}()

	supCtx, supCancel := context.WithCancel(context.Background())
	t.Cleanup(supCancel)
	go func() { _ = sup.Run(supCtx) }()
	dialCtx, dialCancel := context.WithCancel(context.Background())
	t.Cleanup(dialCancel)
	go func() { _ = d.Run(dialCtx) }()

	poll(t, "node active in the registry", 3*time.Second, func() bool {
		n, ok := h.Get("n_e2e")
		return ok && n.Connected && n.State == protocol.NodeStateActive
	})
	// hello's engine string, through the real hub: the identity the
	// daemon report wired, not a placeholder. (slog quotes values
	// with spaces — engine="mock-engine b0".)
	if !strings.Contains(hubLog.String(), `engine="`+e2eIdentity+`"`) {
		t.Errorf(
			"the hub's connect log never names the engine identity %q:\n%s",
			e2eIdentity,
			hubLog,
		)
	}
	n, _ := h.Get("n_e2e")
	c := n.Capacity
	if c == nil {
		t.Fatal("registry capacity is nil")
	}
	if len(c.Models) != 1 || c.Models[0].ID != "mock-8b-q4" ||
		c.Models[0].SlotsFree != 2 {
		t.Errorf(
			"capacity models = %+v, want the mock model with 2 slots",
			c.Models,
		)
	}
	if c.Bench["mock-8b-q4_tok_s"] <= 0 {
		t.Errorf("capacity bench = %v, want a measured rate", c.Bench)
	}

	// The engine dies. The heartbeat here is the hub's default 10s,
	// so an unhealthy registry entry within a second can only be the
	// supervisor's flip poking an out-of-band advertisement.
	e.SetHealthy(false)
	poll(
		t,
		"node unhealthy in the registry after the engine dies",
		3*time.Second,
		func() bool {
			n, _ := h.Get("n_e2e")
			return n.State == protocol.NodeStateUnhealthy
		},
	)
	if n, _ := h.Get("n_e2e"); !n.Connected {
		t.Error(
			"the node went offline — an unhealthy engine must keep its connection",
		)
	}

	// Recovery: probe plus re-benchmark, advertised on change.
	e.SetHealthy(true)
	poll(t, "node active again after recovery", 3*time.Second, func() bool {
		n, _ := h.Get("n_e2e")
		return n.State == protocol.NodeStateActive
	})
	if n, _ := h.Get("n_e2e"); n.Capacity.Bench["mock-8b-q4_tok_s"] <= 0 {
		t.Error("no fresh benchmark rate after recovery")
	}
}

// poll waits for cond to hold, failing the test on deadline.
func poll(t *testing.T, what string, deadline time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Errorf("timed out waiting for %s", what)
}

// TestLoadEngineConfig pins the file contract: the dev fixture
// loads, and every unusable shape dies naming the file.
func TestLoadEngineConfig(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "engine.json")
	body := `{"identity":"mock-engine b0","url":"http://127.0.0.1:8081",` +
		`"parallel":2,"models":[{"id":"m","container":"gguf",` +
		`"path":"/srv/models/m","quant":"q4_0","context":8192}]}`
	if err := os.WriteFile(valid, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadEngineConfig(valid, "")
	if err != nil {
		t.Fatalf("valid file: %v", err)
	}
	if cfg.Identity != "mock-engine b0" || cfg.URL != "http://127.0.0.1:8081" ||
		cfg.Parallel != 2 ||
		len(cfg.Models) != 1 ||
		cfg.Models[0].ID != "m" {
		t.Errorf("loaded %+v, want the fixture's values", cfg)
	}

	// Attach-only (#110): the URL shape is the member's own engine.
	// Every model declares the container its engine loads and the
	// directory it lies in (#147's floor — an id alone is refused
	// below), and the location carries the words with it: the hash
	// lane's declaration plus the claimed serving facts the word
	// check compares against the signed entry. The engine-level
	// parallel (#82) is the shape's concurrency: the slots_free
	// fallback when the engine speaks no /slots.
	attach := filepath.Join(dir, "attach.json")
	if err := os.WriteFile(
		attach,
		[]byte(`{"identity":"attached engine","url":"http://127.0.0.1:8000",`+
			`"parallel":4,"models":[{"id":"qwen3-32b","container":"gguf",`+
			`"path":"/srv/models/qwen3-32b","quant":"q4_k_m","context":32768}]}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	attachCfg, err := loadEngineConfig(attach, "")
	if err != nil {
		t.Fatalf("attach config: %v", err)
	}
	if attachCfg.Parallel != 4 {
		t.Errorf("attach parallel = %d, want 4", attachCfg.Parallel)
	}
	locs := modelLocations(attachCfg)
	if len(locs) != 1 ||
		locs[0].Container != "gguf" ||
		locs[0].Base != "/srv/models/qwen3-32b" ||
		locs[0].Quant != "q4_k_m" ||
		locs[0].Context != 32768 {
		t.Errorf(
			"modelLocations(attach) = %+v, want the container, the directory, "+
				"and the claimed words carried to the gates",
			locs,
		)
	}

	// The map (#81): several ids behind the one URL (the Radiance
	// shape) and a url per model with no shared one (the vLLM shape)
	// both load.
	radiance := filepath.Join(dir, "radiance.json")
	if err := os.WriteFile(
		radiance,
		[]byte(`{"identity":"radiance 1.4","url":"http://127.0.0.1:8000",`+
			`"models":[{"id":"qwen3-32b","container":"rad",`+
			`"path":"/srv/models/qwen3-32b"},{"id":"gpt-oss-20b",`+
			`"container":"rad","path":"/srv/models/gpt-oss-20b"}]}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	vllm := filepath.Join(dir, "vllm.json")
	if err := os.WriteFile(
		vllm,
		[]byte(`{"identity":"vllm 0.8","models":[{"id":"qwen3-32b",`+
			`"url":"http://127.0.0.1:8000","container":"safetensors",`+
			`"path":"/srv/models/qwen3-32b"},{"id":"llama-3.3-70b",`+
			`"url":"http://127.0.0.1:8001","container":"safetensors",`+
			`"path":"/srv/models/llama-3.3-70b"}]}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"radiance shape": radiance,
		"vllm shape":     vllm,
	} {
		if _, err := loadEngineConfig(path, ""); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// The container lane (#89): an attached model that names the
	// catalog container its engine loads and the directory it lies
	// in loads, and the location carries both to the verifier — the
	// hash rung's declaration, not the declared rung's silence.
	container := filepath.Join(dir, "container.json")
	if err := os.WriteFile(
		container,
		[]byte(`{"identity":"vllm 0.8","models":[{"id":"qwen3-32b",`+
			`"url":"http://127.0.0.1:8000","container":"safetensors",`+
			`"path":"/home/m/.cache/hf/snapshots/8dcd"}]}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	containerCfg, err := loadEngineConfig(container, "")
	if err != nil {
		t.Fatalf("container config: %v", err)
	}
	locs = modelLocations(containerCfg)
	if len(locs) != 1 || locs[0].Container != "safetensors" ||
		locs[0].Base != "/home/m/.cache/hf/snapshots/8dcd" {
		t.Errorf(
			"modelLocations(container) = %+v, want the container and directory "+
				"carried to the hash lane",
			locs,
		)
	}

	for name, body := range map[string]string{
		"no identity":     `{"url":"http://x","models":[{"id":"m"}]}`,
		"no url anywhere": `{"identity":"x","models":[{"id":"m"}]}`,
		"command is refused": `{"identity":"x","url":"http://x",` +
			`"command":["bin"],"models":[{"id":"m"}]}`,
		"command alone is refused": `{"identity":"x","command":["bin"],` +
			`"models":[{"id":"m"}]}`,
		"no models":     `{"identity":"x","url":"http://x"}`,
		"not an object": ` ["x"]`,
		"negative parallel": `{"identity":"x","url":"http://x",` +
			`"parallel":-1,"models":[{"id":"m"}]}`,
		"duplicate model id": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m"},{"id":"m"}]}`,
		"map hole": `{"identity":"x","models":[{"id":"a",` +
			`"url":"http://a"},{"id":"b"}]}`,
		"id-only attach": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m"}]}`,
		"path without container": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m","path":"/w"}]}`,
		"container without path": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m","container":"safetensors"}]}`,
		"unknown container": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m","path":"/w","container":"onnx"}]}`,
		"negative context": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m","container":"gguf","path":"/w",` +
			`"context":-1}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "bad.json")
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := loadEngineConfig(path, "")
			if err == nil || !strings.Contains(err.Error(), "bad.json") {
				t.Errorf("want an error naming the file, got %v", err)
			}
		})
	}

	missing := filepath.Join(dir, "missing.json")
	if _, err := loadEngineConfig(missing, ""); err == nil {
		t.Error("missing file: want error, got nil")
	}
}

// TestWaitShutdown pins the exit paths: a signal cancels both Runs
// and a clean nil comes back; a configuration error from one side
// is fatal and cancels the peer immediately — the shape a live
// dialer (which only returns on cancellation) must not deadlock.
// fakeDrainer records the drain ask.
type fakeDrainer struct {
	drained chan struct{}
}

func (f *fakeDrainer) Drain() { f.drained <- struct{}{} }

func TestWaitShutdown(t *testing.T) {
	t.Run("signal drains", func(t *testing.T) {
		// A signal drains (§1.5), not drops: the dialer is asked to
		// drain, and the engine is cancelled only once the dialer is
		// done — in-flight jobs finish generating on it.
		dialDone := make(chan error, 1)
		engDone := make(chan error, 1)
		d := &fakeDrainer{drained: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-d.drained // the drain ask happened: the dialer's clean exit follows
			dialDone <- nil
		}()
		go func() {
			<-ctx.Done()
			engDone <- ctx.Err()
		}()
		sig := make(chan os.Signal, 1)
		sig <- os.Interrupt
		if err := waitShutdown(sig, d, cancel, dialDone, engDone); err != nil {
			t.Errorf("clean shutdown returned %v, want nil", err)
		}
		// The nil return proves the sequence: the dialer exited
		// (which its goroutine does only on the drain ask), and the
		// engine was cancelled after it (its goroutine's exit).
	})

	t.Run(
		"engine config error is fatal while the dialer keeps running",
		func(t *testing.T) {
			dialDone := make(chan error, 1)
			engDone := make(chan error, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				<-ctx.Done() // a live dialer returns only on cancellation
				dialDone <- ctx.Err()
			}()
			go func() { engDone <- errors.New("engine: no identity configured") }()
			sig := make(
				chan os.Signal,
				1,
			) // no signal: the error path must not need one
			start := time.Now()
			if err := waitShutdown(
				sig,
				&fakeDrainer{drained: make(chan struct{}, 1)},
				cancel,
				dialDone,
				engDone,
			); err == nil {
				t.Fatal(
					"engine configuration error swallowed — startup must fail",
				)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Errorf(
					"exit took %v — a Run error must cancel the peer immediately, not "+
						"wait it out",
					elapsed,
				)
			}
		},
	)
}

func TestVerifierConfigWiring(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "guild.pub")
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		keyPath,
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubPEM}),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	snap := filepath.Join(dir, "snapshot")
	if err := os.Mkdir(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	weights := []byte("the member's own weights — the hash is the verdict")
	file := filepath.Join(snap, "model.gguf")
	if err := os.WriteFile(file, weights, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(weights)
	sha := hex.EncodeToString(sum[:])
	entry := protocol.ModelEntry{
		ID: "m", Quant: "q4_0", Context: 8192, TierMin: "t1",
		Files: []protocol.ModelFile{{
			Name: "model.gguf", SHA256: sha, Bytes: int64(len(weights)),
			URL: "https://guildhall.example/w/model.gguf",
		}},
		Artifacts: []protocol.ArtifactSet{
			{Format: "gguf", Files: []protocol.ModelFile{
				{Name: "model.gguf", SHA256: sha, Bytes: int64(len(weights))},
			}},
		},
	}

	// The map shape: no shared url, a per-model url; the model
	// declares the gguf container its engine loads, hashed in place
	// (#89). loadEngineConfig, then verifierConfig — runDaemon's
	// exact path.
	cfgPath := filepath.Join(dir, "engine.json")
	body := fmt.Sprintf(
		`{"identity":"vllm 0.8","models":[{"id":"m",`+
			`"url":"http://127.0.0.1:8000","container":"gguf","path":%q}]}`,
		snap,
	)
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadEngineConfig(cfgPath, "")
	if err != nil {
		t.Fatalf("map config: %v", err)
	}
	vcfg := verifierConfig(cfg, keyPath, slog.New(slog.DiscardHandler))

	accept := func(t *testing.T, store *verify.Store) {
		t.Helper()
		signed, err := catalog.Sign(
			catalog.Document{Version: 1, Models: []protocol.ModelEntry{entry}},
			priv,
		)
		if err != nil {
			t.Fatalf("catalog.Sign: %v", err)
		}
		passes := store.Passes()
		if err := store.SetCatalog(
			signed.Version,
			signed.Catalog,
			signed.Signature,
		); err != nil {
			t.Fatalf("SetCatalog: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if !store.WaitPass(ctx, passes) {
			t.Fatal("the verification pass never landed")
		}
	}

	// Hash lane through the wiring: the store's floor is gone
	// (#110) — EngineBuildMin 9999 in the entry judges nothing — and
	// the ad carries the container set's digest.
	store, err := verify.New(vcfg)
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	accept(t, store)
	digest, assurance, ok := store.Verified("m")
	if !ok || assurance != protocol.AssuranceHashVerified {
		t.Fatalf(
			"the map-shaped attach store did not verify hash-verified (ok=%v "+
				"assurance=%q)",
			ok,
			assurance,
		)
	}
	if want, _ := catalog.FilesDigest(entry.Artifacts[0].Files); digest != want {
		t.Errorf("digest = %q, want the container set's %q", digest, want)
	}

	// A missing weights file refuses the model — through the real
	// wiring: there is no fetch to fill the hole (#89).
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	store, err = verify.New(
		verifierConfig(cfg, keyPath, slog.New(slog.DiscardHandler)),
	)
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	accept(t, store)
	if _, _, ok := store.Verified("m"); ok {
		t.Fatal("a missing weights file verified on a map-shaped attach store")
	}
}

// TestHallDefault pins the connect defaults (#194): the member
// verbs' hall resolves to the shared default address, `guild
// serve`'s --guildhall defaults to the shared /node URL, and a
// portless hall URL keeps its scheme's standard port — the hall's
// number arrives only from the flag or the environment. The
// `guild status` default is pinned by TestStatusDefaultHall; the
// guildhall --addr default lives in main()'s flag setup, which has
// no test seam, and is pinned only through internal/halladdr's own
// TestDefaults.
func TestHallDefault(t *testing.T) {
	for hall, want := range map[string]string{
		"":                       halladdr.Base(),
		"https://host":           "https://host",
		"https://host/":          "https://host",
		"http://host:8080":       "http://host:8080",
		"http://host:8080/":      "http://host:8080",
		"ws://hall.example/node": "ws://hall.example/node",
	} {
		if got := hallOf(hall); got != want {
			t.Errorf("hallOf(%q) = %q, want %q", hall, got, want)
		}
	}
	if got := daemonFlagsNoArgs(t).guildhallURL; got != halladdr.Node() {
		t.Errorf(
			"guild serve --guildhall default = %q, want %q",
			got, halladdr.Node(),
		)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{
			args: []string{"--guildhall", "ws://hall.example/node"},
			want: "ws://hall.example/node",
		},
		{
			args: []string{"--guildhall", "wss://hall.example:443/node"},
			want: "wss://hall.example:443/node",
		},
	} {
		opts, code := daemonFlags(tc.args)
		if code != 0 {
			t.Fatalf("daemonFlags(%q): exit %d", tc.args, code)
		}
		if opts.guildhallURL != tc.want {
			t.Errorf(
				"daemonFlags(%q).guildhallURL = %q, want %q",
				tc.args, opts.guildhallURL, tc.want,
			)
		}
	}
}

// daemonFlagsNoArgs parses an empty flag line, failing the test on
// the shapes that stop before the daemon runs.
func daemonFlagsNoArgs(t *testing.T) *daemonOpts {
	t.Helper()
	opts, code := daemonFlags(nil)
	if code != 0 || opts == nil {
		t.Fatalf("daemonFlags(nil) = %v, %d; want opts, 0", opts, code)
	}
	return opts
}

// TestServeStateDirDefaults pins the state dir as the whole
// configuration (#252): an unset --engine or --catalog-key resolves
// to the state dir's own engine.json and catalog.pub, --state moves
// both together, and an explicit flag still wins.
func TestServeStateDirDefaults(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)

	opts := daemonFlagsNoArgs(t)
	if want := filepath.Join(state, "inferguild"); opts.stateDir != want {
		t.Fatalf("stateDir = %q, want %q", opts.stateDir, want)
	}
	if got := opts.enginePath; got !=
		filepath.Join(state, "inferguild", "engine.json") {
		t.Errorf("engine default = %q, want the state dir's engine.json",
			got)
	}
	if got := opts.catalogKeyPath; got !=
		filepath.Join(state, "inferguild", "catalog.pub") {
		t.Errorf("catalog-key default = %q, want the state dir's catalog.pub",
			got)
	}

	opts, code := daemonFlags([]string{
		"--state", "/srv/guild",
		"--engine", "/etc/guild/engine.json",
		"--catalog-key", "/etc/guild/guild.pub",
	})
	if code != 0 {
		t.Fatalf("daemonFlags: exit %d", code)
	}
	if opts.enginePath != "/etc/guild/engine.json" ||
		opts.catalogKeyPath != "/etc/guild/guild.pub" {
		t.Errorf("explicit flags lost: %q / %q",
			opts.enginePath, opts.catalogKeyPath)
	}

	opts, code = daemonFlags([]string{"--state", "/srv/guild"})
	if code != 0 {
		t.Fatalf("daemonFlags: exit %d", code)
	}
	if opts.enginePath != "/srv/guild/engine.json" ||
		opts.catalogKeyPath != "/srv/guild/catalog.pub" {
		t.Errorf("--state did not move the defaults: %q / %q",
			opts.enginePath, opts.catalogKeyPath)
	}

	// An explicitly empty flag resolves like an unset one — the
	// same rule attach applies to its own --engine.
	opts, code = daemonFlags([]string{
		"--state", "/srv/guild", "--engine", "",
		"--catalog-key", "",
	})
	if code != 0 {
		t.Fatalf("daemonFlags: exit %d", code)
	}
	if opts.enginePath != "/srv/guild/engine.json" {
		t.Errorf("empty --engine did not resolve to the state dir: %q",
			opts.enginePath)
	}
	if opts.catalogKeyPath != "/srv/guild/catalog.pub" {
		t.Errorf("empty --catalog-key did not resolve to the state dir: %q",
			opts.catalogKeyPath)
	}
}

// TestStatusDefaultHall pins the `guild status` --guildhall default
// (#194) through the help text: the usage renderer (internal/usage,
// #166) appends a non-zero default to the flag's entry, so a
// one-sided change to the default shows up here as a missing address
// in the usage output.
func TestStatusDefaultHall(t *testing.T) {
	got := captureVerbErr(t, func() int {
		return runStatus(captureLog(), []string{"-h"})
	})
	if got.code != 2 {
		t.Errorf("runStatus(-h) exit = %d, want 2", got.code)
	}
	if !strings.Contains(got.err, halladdr.Base()) {
		t.Errorf(
			"status help lacks the default hall %q:\n%s",
			halladdr.Base(), got.err,
		)
	}
}

// TestResolveIdentityStateDirOperatorOwned pins #248's posture: the
// daemon creates nothing and forces no mode. A pre-made private dir
// (0700, the operator's choice) resolves fine and stays 0700 — the
// old contract re-moded it to 0755 on every start (#184, advisory
// now). The identity file itself stays 0600: the dir's openness
// never opens the secret.
func TestResolveIdentityStateDirOperatorOwned(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("seed a 0700 state dir: %v", err)
	}

	// An empty dir hands back an empty store — the daemon's
	// startup posture names the fix, and no mode is touched.
	stored, err := resolveIdentity(dir)
	if err != nil {
		t.Fatalf("resolveIdentity with a fresh state dir: %v", err)
	}
	if stored == nil {
		t.Fatal("resolveIdentity: want the state-dir kind (stored)")
	}
	if _, _, ok := stored.Current(); ok {
		t.Fatal("a fresh state dir reports an identity — want none")
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat state dir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("state dir perm: got %o, want 700 — the daemon must "+
			"not force a mode onto the operator's dir (#248)", perm)
	}

	// An identity saved the attach flow's way lands 0600 in the
	// private dir, and a fresh resolve reads it.
	if err := stored.Save("n_184", "tok_184"); err != nil {
		t.Fatalf("save identity: %v", err)
	}
	if info, err = os.Stat(filepath.Join(dir, "node.json")); err != nil {
		t.Fatalf("stat node.json: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("node.json perm: got %o, want 600 — the private dir "+
			"must not change the secret's mode", perm)
	}
	stored, err = resolveIdentity(dir)
	if err != nil {
		t.Fatalf("resolveIdentity with a stored identity: %v", err)
	}
	nodeID, token, ok := stored.Current()
	if !ok || nodeID != "n_184" || token != "tok_184" {
		t.Fatalf("stored identity: got (%q, %q, %v), "+
			"want (n_184, tok_184, true)", nodeID, token, ok)
	}
}

// TestResolveIdentityStateDirCreated pins the one creation the
// daemon may perform (#250): a missing state dir is made, not a
// crash loop — the unit starts before the operator's first attach
// runs, and the empty-dir posture (warn about no identity, retry)
// is the right first-run shape. The created mode is umask-filtered;
// the test asserts existence, not a mode.
func TestResolveIdentityStateDirCreated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	stored, err := resolveIdentity(dir)
	if err != nil {
		t.Fatalf("resolveIdentity with a missing state dir: %v", err)
	}
	if stored == nil {
		t.Fatal("resolveIdentity: want the state-dir kind (stored)")
	}
	if _, _, ok := stored.Current(); ok {
		t.Fatal("a created state dir reports an identity — want none")
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("state dir after resolve: %v — want it created", err)
	}
}

// TestResolveIdentityStateDirUnwritable pins the boot-time probe: a
// dir that exists but is not writable to the daemon's user refuses
// loudly (naming the fix) instead of degrading — no guild.sock, no
// persisted catalog, a hello retried forever.
func TestResolveIdentityStateDirUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through the 0500 dir — the probe's refusal " +
			"needs a non-root runner")
	}
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("seed the state dir: %v", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("strip write bits: %v", err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	_, err := resolveIdentity(dir)
	if err == nil {
		t.Fatal("resolveIdentity over an unwritable state dir: want a refusal")
	}
	for _, want := range []string{"not writable", "chown"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal lacks %q: %v", want, err)
		}
	}
}

// stubCreds is a fixed identity for tests that need a non-nil
// dial.Credentials but no state dir. The real thing is the state
// dir's node.json (#250).
type stubCreds struct{ id, tok string }

func (s stubCreds) Current() (string, string, bool) { return s.id, s.tok, true }
func (s stubCreds) Save(string, string) error       { return nil }
func (s stubCreds) Clear() error                    { return nil }
