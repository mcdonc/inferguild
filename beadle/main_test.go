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

	"github.com/mcdonc/inferguild/beadle/internal/dial"
	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/beadle/internal/gpu"
	"github.com/mcdonc/inferguild/beadle/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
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
		Models:   []engine.ModelSpec{{ID: "mock-8b-q4", Parallel: 2}},
		// main's wiring: the probe seam is installed, not defaulted
		GPUProbe:       gpu.OS,
		Verifier:       cl.Store, // the gates read the signed manifest (#43)
		HealthInterval: 20 * time.Millisecond,
		BenchInterval:  10 * time.Second,
		RequestTimeout: 2 * time.Second,
	})
	d := dial.New(dial.Config{
		URL:      hubSrv.URL + "/node",
		NodeID:   "n_e2e",
		Token:    "ntok_e2e",
		Daemon:   daemonReport(e2eIdentity),
		Capacity: sup.Capacity,
		Catalog:  cl.Store.SetCatalog,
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
		`"parallel":2,"models":[{"id":"m","source":"m.gguf"}]}`
	if err := os.WriteFile(valid, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadEngineConfig(valid)
	if err != nil {
		t.Fatalf("valid file: %v", err)
	}
	if cfg.Identity != "mock-engine b0" || cfg.URL != "http://127.0.0.1:8081" ||
		cfg.Parallel != 2 ||
		len(cfg.Models) != 1 ||
		cfg.Models[0].ID != "m" {
		t.Errorf("loaded %+v, want the fixture's values", cfg)
	}

	// Attach mode (#80): the URL-mode shape with neither path nor
	// source is the member's own engine — it boots, and its models
	// are refused per catalog pass, never fetched. The engine-level
	// parallel (#82) is the shape's concurrency: the slots_free
	// fallback when the engine speaks no /slots.
	attach := filepath.Join(dir, "attach.json")
	if err := os.WriteFile(
		attach,
		[]byte(`{"identity":"attached engine","url":"http://127.0.0.1:8000",`+
			`"parallel":4,"models":[{"id":"qwen3-32b"}]}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	attachCfg, err := loadEngineConfig(attach)
	if err != nil {
		t.Fatalf("attach config: %v", err)
	}
	if attachCfg.Parallel != 4 {
		t.Errorf("attach parallel = %d, want 4", attachCfg.Parallel)
	}
	locs := modelLocations(attachCfg)
	if len(locs) != 1 || !locs[0].Attached {
		t.Errorf("modelLocations(attach) = %+v, want one Attached loc", locs)
	}

	// The map (#81): several ids behind the one URL (the Radiance
	// shape) and a url per model with no shared one (the vLLM shape)
	// both load, and every path-less model in them is attached.
	radiance := filepath.Join(dir, "radiance.json")
	if err := os.WriteFile(
		radiance,
		[]byte(`{"identity":"radiance 1.4","url":"http://127.0.0.1:8000",`+
			`"models":[{"id":"qwen3-32b"},{"id":"gpt-oss-20b"}]}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	vllm := filepath.Join(dir, "vllm.json")
	if err := os.WriteFile(
		vllm,
		[]byte(`{"identity":"vllm 0.8","models":[{"id":"qwen3-32b",`+
			`"url":"http://127.0.0.1:8000"},{"id":"llama-3.3-70b",`+
			`"url":"http://127.0.0.1:8001"}]}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"radiance shape": radiance,
		"vllm shape":     vllm,
	} {
		cfg, err := loadEngineConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, loc := range modelLocations(cfg) {
			if !loc.Attached {
				t.Errorf(
					"modelLocations(%s) = %+v, want every path-less model attached",
					name,
					locs,
				)
			}
		}
	}
	spawnCfg := engineFile{
		Command: []string{"bin"},
		Models:  []engine.ModelSpec{{ID: "m", Path: "m.gguf", Port: 8093}},
	}
	for _, loc := range modelLocations(spawnCfg) {
		if loc.Attached {
			t.Errorf("modelLocations(spawn) = %+v, want no Attached loc", loc)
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
	containerCfg, err := loadEngineConfig(container)
	if err != nil {
		t.Fatalf("container config: %v", err)
	}
	locs = modelLocations(containerCfg)
	if len(locs) != 1 || locs[0].Container != "safetensors" ||
		locs[0].Base != "/home/m/.cache/hf/snapshots/8dcd" ||
		locs[0].Attached {
		t.Errorf(
			"modelLocations(container) = %+v, want the container and directory "+
				"carried, not Attached",
			locs,
		)
	}

	for name, body := range map[string]string{
		"no identity": `{"url":"http://x","models":[{"id":"m"}]}`,
		"no engine":   `{"identity":"x","models":[{"id":"m"}]}`,
		"both modes": `{"identity":"x","url":"http://x",` +
			`"command":["bin"],"models":[{"id":"m"}]}`,
		"no models":     `{"identity":"x","url":"http://x"}`,
		"not an object": ` ["x"]`,
		"negative parallel": `{"identity":"x","url":"http://x",` +
			`"parallel":-1,"models":[{"id":"m"}]}`,
		"attach, model parallel": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m","parallel":2}]}`,
		"spawn mode, parallel": `{"identity":"x","command":["bin"],` +
			`"parallel":4,"models":[{"id":"m","path":"m.gguf","port":8093}]}`,
		"spawn mode, source stub": `{"identity":"x","command":["bin"],` +
			`"models":[{"id":"m","path":"m.gguf","port":8093,"parallel":2,` +
			`"source":"m.gguf"}]}`,
		"spawn mode, neither": `{"identity":"x","command":["bin"],` +
			`"models":[{"id":"m","port":8093}]}`,
		"duplicate model id": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m"},{"id":"m"}]}`,
		"per-model url beside command": `{"identity":"x","command":["bin"],` +
			`"models":[{"id":"m","url":"http://a","path":"m.gguf","port":8093}]}`,
		"map hole": `{"identity":"x","models":[{"id":"a",` +
			`"url":"http://a"},{"id":"b"}]}`,
		"spawn mode, container": `{"identity":"x","command":["bin"],` +
			`"models":[{"id":"m","path":"m.gguf","port":8093,` +
			`"container":"safetensors"}]}`,
		"container without path": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m","container":"safetensors"}]}`,
		"container beside source": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m","source":"m.gguf","container":"safetensors"}]}`,
		"unknown container": `{"identity":"x","url":"http://x",` +
			`"models":[{"id":"m","path":"/w","container":"onnx"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "bad.json")
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := loadEngineConfig(path)
			if err == nil || !strings.Contains(err.Error(), "bad.json") {
				t.Errorf("want an error naming the file, got %v", err)
			}
		})
	}

	if _, err := loadEngineConfig(filepath.Join(dir, "missing.json")); err == nil {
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

// TestLoadToken pins the beadle's tokens-file contract: the same
// JSON object the guildhall reads, from which this node picks its
// own entry. Missing nodes and empty secrets are rejected — a
// beadle that would auth-fail forever on a bad file should fail at
// startup instead.
func TestLoadToken(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.json")
	if err := os.WriteFile(
		valid,
		[]byte(`{"n_1": "ntok_a", "n_2": "ntok_b"}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	got, err := loadToken(valid, "n_2")
	if err != nil {
		t.Fatalf("valid file: %v", err)
	}
	if got != "ntok_b" {
		t.Errorf("got token %q, want ntok_b", got)
	}

	// The entry-object shape — the guildhall's rewrite format, the
	// shape the dev fixture carries — reads too: one tokens file
	// serves both sides of the dial, whatever its shape.
	rich := filepath.Join(dir, "rich.json")
	if err := os.WriteFile(
		rich,
		[]byte(`{"n_1": {"token": "ntok_rich", "member": "op"}}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	got, err = loadToken(rich, "n_1")
	if err != nil {
		t.Fatalf("rich file: %v", err)
	}
	if got != "ntok_rich" {
		t.Errorf("rich file: got token %q, want ntok_rich", got)
	}

	for name, tc := range map[string]struct {
		body   string
		nodeID string
	}{
		"no entry for this node": {`{"n_1": "ntok_a"}`, "n_other"},
		"empty token value":      {`{"n_1": ""}`, "n_1"},
		"empty node id":          {`{"n_1": "ntok_a"}`, ""},
		"not an object":          {`["n_1", "ntok_a"]`, "n_1"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "bad.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadToken(path, tc.nodeID); err == nil {
				t.Error("want error, got nil")
			}
		})
	}

	if _, err := loadToken(filepath.Join(dir, "missing.json"), "n_1"); err == nil {
		t.Error("missing file: want error, got nil")
	}
}

// TestVerifierConfigIsMapAware pins the store's wiring through the
// one constructor production uses (the review's blocking find): the
// attach flag is urlMode — map-aware — so a per-model-URL config with
// no shared url builds an attached store. There the never-fetch rule
// covers the hash lanes (#89: a missing weights file is a refusal,
// never a download) and engine_build_min floors nothing (#83).
func TestVerifierConfigIsMapAware(t *testing.T) {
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
		// the guild bundle's floor; an attached store skips it (#83)
		EngineBuildMin: 9999,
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

	// The map shape the review caught: no shared url, a per-model url.
	// The path is the weights file itself — the no-container lane's
	// shape, resolved beside its directory like spawn mode's.
	// loadEngineConfig, then verifierConfig — runDaemon's exact path.
	cfgPath := filepath.Join(dir, "engine.json")
	body := fmt.Sprintf(
		`{"identity":"vllm 0.8","models":[{"id":"m",`+
			`"url":"http://127.0.0.1:8000","path":%q}]}`,
		file,
	)
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadEngineConfig(cfgPath)
	if err != nil {
		t.Fatalf("map config: %v", err)
	}
	vcfg := verifierConfig(cfg, keyPath, slog.New(slog.DiscardHandler))
	if !vcfg.Attached {
		t.Fatal(
			"a per-model-URL map built a non-attached store — engine_build_min " +
				"would floor it and ensure would fetch",
		)
	}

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

	// Hash lane through the wiring: the floor is skipped (#83) and
	// the ad carries the files set's digest.
	fetched := 0
	storeCfg := vcfg
	storeCfg.Fetch = func(url, dest string) error {
		fetched++
		return fmt.Errorf("attach mode must never fetch: %s -> %s", url, dest)
	}
	store, err := verify.New(storeCfg)
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	accept(t, store)
	digest, _, assurance, ok := store.Verified("m")
	if !ok || assurance != protocol.AssuranceHashVerified {
		t.Fatalf(
			"the map-shaped attach store did not verify hash-verified (ok=%v "+
				"assurance=%q)",
			ok,
			assurance,
		)
	}
	if want, _ := catalog.ManifestDigest(&entry); digest != want {
		t.Errorf("digest = %q, want the files set's %q", digest, want)
	}

	// A missing weights file refuses the model, and the fetch that
	// would fill the hole never runs (#89) — through the real wiring,
	// not a hand-built Attached flag.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	storeCfg = verifierConfig(cfg, keyPath, slog.New(slog.DiscardHandler))
	storeCfg.Fetch = func(url, dest string) error {
		fetched++
		return fmt.Errorf("attach mode must never fetch: %s -> %s", url, dest)
	}
	store, err = verify.New(storeCfg)
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	accept(t, store)
	if _, _, _, ok := store.Verified("m"); ok {
		t.Fatal("a missing weights file verified on a map-shaped attach store")
	}
	if fetched != 0 {
		t.Errorf(
			"the verifier fetched %d time(s) — attach mode never fetches",
			fetched,
		)
	}

	// The attach flag's table: the shared url and the per-model map
	// are attach mode; the spawn command is not.
	for _, c := range []struct {
		body string
		want bool
	}{
		{`{"identity":"x","url":"http://x","models":[{"id":"m"}]}`, true},
		{`{"identity":"x","models":[{"id":"m","url":"http://x"}]}`, true},
		{`{"identity":"x","command":["bin"],` +
			`"models":[{"id":"m","path":"m.gguf"}]}`, false},
	} {
		p := filepath.Join(dir, "flag.json")
		if err := os.WriteFile(p, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadEngineConfig(p)
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		if got := verifierConfig(
			cfg, keyPath, slog.New(slog.DiscardHandler),
		).Attached; got != c.want {
			t.Errorf("attach flag for %s = %v, want %v", c.body, got, c.want)
		}
	}
}
