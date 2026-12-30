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

	"github.com/mcdonc/inferguild/guild/internal/creds"
	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/halladdr"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/testutil"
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

const e2eIdentity = "mock-engine b0"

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

	cl := newCatalogLoop(t)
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

		GPUProbe:       gpu.OS,
		Verifier:       cl.Store,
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

	testutil.Poll(t, "node active in the registry", 3*time.Second, func() bool {
		n, ok := h.Get("n_e2e")
		return ok && n.Connected && n.State == protocol.NodeStateActive
	})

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

	e.SetHealthy(false)
	testutil.Poll(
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

	e.SetHealthy(true)
	testutil.Poll(t, "node active again after recovery", 3*time.Second,
		func() bool {
			n, _ := h.Get("n_e2e")
			return n.State == protocol.NodeStateActive
		})
	if n, _ := h.Get("n_e2e"); n.Capacity.Bench["mock-8b-q4_tok_s"] <= 0 {
		t.Error("no fresh benchmark rate after recovery")
	}
}

func TestLoadEngineConfig(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "engine.json")
	body := `{"identity":"mock-engine b0","url":"http://127.0.0.1:8081",` +
		`"parallel":2,"models":[{"id":"m","container":"gguf",` +
		`"path":"/srv/models/m","quant":"q4_0","context":8192}]}`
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
	attachCfg, err := loadEngineConfig(attach)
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
		if _, err := loadEngineConfig(path); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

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
			_, err := loadEngineConfig(path)
			if err == nil || !strings.Contains(err.Error(), "bad.json") {
				t.Errorf("want an error naming the file, got %v", err)
			}
		})
	}

	missing := filepath.Join(dir, "missing.json")
	if _, err := loadEngineConfig(missing); err == nil {
		t.Error("missing file: want error, got nil")
	}
}

type fakeDrainer struct {
	drained chan struct{}
}

func (f *fakeDrainer) Drain() { f.drained <- struct{}{} }

func TestLoadEngineConfigFileFact(t *testing.T) {
	dir := t.TempDir()
	write := func(file string) string {
		p := filepath.Join(dir, "engine.json")
		body := `{"identity":"mock-engine b0","url":"http://127.0.0.1:8081",` +
			`"models":[{"id":"m","container":"gguf",` +
			`"path":"/srv/models/m","file":"` + file +
			`","quant":"q4_0","context":8192}]}`
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg, err := loadEngineConfig(write("model.gguf"))
	if err != nil {
		t.Fatalf("a bare file name refused: %v", err)
	}
	if cfg.Models[0].File != "model.gguf" {
		t.Fatalf("file fact lost: %+v", cfg.Models[0])
	}
	for _, bad := range []string{
		"sub/model.gguf", "../model.gguf", "..", ".", `a\\b.gguf`,
	} {
		if _, err := loadEngineConfig(write(bad)); err == nil {
			t.Errorf("file %q booted, want a refusal", bad)
		}
	}
}

func TestWaitShutdown(t *testing.T) {
	t.Run("signal drains", func(t *testing.T) {

		dialDone := make(chan error, 1)
		engDone := make(chan error, 1)
		d := &fakeDrainer{drained: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-d.drained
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
				<-ctx.Done()
				dialDone <- ctx.Err()
			}()
			go func() { engDone <- errors.New("engine: no identity configured") }()
			sig := make(
				chan os.Signal,
				1,
			)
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

	cfgPath := filepath.Join(dir, "engine.json")
	body := fmt.Sprintf(
		`{"identity":"vllm 0.8","models":[{"id":"m",`+
			`"url":"http://127.0.0.1:8000","container":"gguf","path":%q}]}`,
		snap,
	)
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadEngineConfig(cfgPath)
	if err != nil {
		t.Fatalf("map config: %v", err)
	}
	vcfg := verifierConfig(
		cfg,
		keyPath,
		filepath.Join(dir, "verify-stamps.json"),
		slog.New(slog.DiscardHandler),
	)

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

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	store, err = verify.New(
		verifierConfig(
			cfg,
			keyPath,
			filepath.Join(dir, "verify-stamps.json"),
			slog.New(slog.DiscardHandler),
		),
	)
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	accept(t, store)
	if _, _, ok := store.Verified("m"); ok {
		t.Fatal("a missing weights file verified on a map-shaped attach store")
	}
}

func TestHallDefault(t *testing.T) {
	t.Setenv("GUILD_HALL", "")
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
	if got := serveOptsFrom(t).nodeURL; got != halladdr.Node() {
		t.Errorf(
			"guild serve --hall default = %q, want %q",
			got, halladdr.Node(),
		)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{
			args: []string{"--hall", "https://hall.example"},
			want: "wss://hall.example/node",
		},
		{
			args: []string{"--hall", "http://hall.example:8080"},
			want: "ws://hall.example:8080/node",
		},
		{
			// A reverse-proxy prefix survives: the socket is the
			// prefix plus /node.
			args: []string{"--hall", "https://host/guildhall"},
			want: "wss://host/guildhall/node",
		},
		{
			// The serve lines printed before #395 carried the
			// socket URL; NodeURL passes one through instead of
			// doubling /node.
			args: []string{"--hall", "wss://hall.example:443/node"},
			want: "wss://hall.example:443/node",
		},
	} {
		opts := serveOptsFrom(t, tc.args...)
		if opts.nodeURL != tc.want {
			t.Errorf(
				"serve --hall %q = %q, want %q",
				tc.args, opts.nodeURL, tc.want,
			)
		}
	}
	// $GUILD_HALL is the flag's default (#395): the env var beats
	// the dev hall when nothing else names one.
	t.Setenv("GUILD_HALL", "https://env.example")
	if got := serveOptsFrom(t).nodeURL; got != "wss://env.example/node" {
		t.Errorf("serve with $GUILD_HALL = %q, want the env hall's socket", got)
	}
	// The config file's hall is the usual road (#395): no flag, and
	// the file's base derives the socket. An explicit flag beats it.
	path := writeMemberConfig(t, "hall: https://hall.example\n")
	t.Setenv("GUILD_HALL", "")
	got := serveOptsFrom(t, "--config", path)
	if got.nodeURL != "wss://hall.example/node" {
		t.Errorf("serve from the config = %q, want the file's hall", got.nodeURL)
	}
	got = serveOptsFrom(t, "--config", path, "--hall", "http://explicit.example")
	if got.nodeURL != "ws://explicit.example/node" {
		t.Errorf("explicit --hall = %q, want the flag's", got.nodeURL)
	}
}

func TestServeStateDirDefaults(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)

	opts := serveOptsFrom(t)
	if want := filepath.Join(state, "guild"); opts.stateDir != want {
		t.Fatalf("stateDir = %q, want %q", opts.stateDir, want)
	}
	if got := opts.enginePath; got !=
		filepath.Join(state, "guild", "engine.json") {
		t.Errorf("engine default = %q, want the state dir's engine.json",
			got)
	}
	if got := opts.catalogKeyPath; got !=
		filepath.Join(state, "guild", "catalog.pub") {
		t.Errorf("catalog-key default = %q, want the state dir's catalog.pub",
			got)
	}

	opts = serveOptsFrom(t,
		"--state", "/srv/guild",
		"--engine", "/etc/guild/engine.json",
		"--catalog-key", "/etc/guild/guild.pub",
	)
	if opts.enginePath != "/etc/guild/engine.json" ||
		opts.catalogKeyPath != "/etc/guild/guild.pub" {
		t.Errorf("explicit flags lost: %q / %q",
			opts.enginePath, opts.catalogKeyPath)
	}

	opts = serveOptsFrom(t, "--state", "/srv/guild")
	if opts.enginePath != "/srv/guild/engine.json" ||
		opts.catalogKeyPath != "/srv/guild/catalog.pub" {
		t.Errorf("--state did not move the defaults: %q / %q",
			opts.enginePath, opts.catalogKeyPath)
	}

	opts = serveOptsFrom(t,
		"--state", "/srv/guild", "--engine", "",
		"--catalog-key", "",
	)
	if opts.enginePath != "/srv/guild/engine.json" {
		t.Errorf("empty --engine did not resolve to the state dir: %q",
			opts.enginePath)
	}
	if opts.catalogKeyPath != "/srv/guild/catalog.pub" {
		t.Errorf("empty --catalog-key did not resolve to the state dir: %q",
			opts.catalogKeyPath)
	}
}

func TestStatusDefaultHall(t *testing.T) {
	code, out, _ := execGuild(t, "status", "-h")
	if code != 0 {
		t.Errorf("status -h exit = %d, want 0", code)
	}
	if !strings.Contains(out, halladdr.Base()) {
		t.Errorf(
			"status help lacks the default hall %q:\n%s",
			halladdr.Base(), out,
		)
	}
}

func TestResolveIdentityStateDirOperatorOwned(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("seed a 0700 state dir: %v", err)
	}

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
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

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

type stubCreds struct{ id, tok string }

func (s stubCreds) Current() (string, string, bool) { return s.id, s.tok, true }
func (s stubCreds) Save(string, string) error       { return nil }
func (s stubCreds) Clear() error                    { return nil }

// TestDaemonBootRefusesUnsetAPIKeyVar: the credential refusal (#153)
// happens at boot — a config whose api_key names an unset variable
// fails daemonBoot before any loop starts, and the reason names the
// credential. The log assertion is what makes the test discriminating:
// the temp dir holds no catalog key, so a permissive credential check
// would still fail the boot one step later (verify.New, missing key),
// with the same exit code — but without naming the credential.
func TestDaemonBootRefusesUnsetAPIKeyVar(t *testing.T) {
	state := t.TempDir()
	if err := creds.SaveNew(
		filepath.Join(state, "node.json"), "node_1", "tok_1",
	); err != nil {
		t.Fatal(err)
	}
	enginePath := filepath.Join(state, "engine.json")
	body := `{
  "identity": "llama.cpp b6322",
  "url": "http://127.0.0.1:8000",
  "api_key": "$GUILD_TEST_DAEMON_NEVER_SET",
  "models": [
    {"id": "mock-8b-q4", "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8}
  ]
}`
	if err := os.WriteFile(enginePath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := &daemonOpts{
		nodeURL:        "http://127.0.0.1:0/node",
		stateDir:       state,
		enginePath:     enginePath,
		catalogKeyPath: filepath.Join(state, "catalog.pub"),
	}
	var logBuf bytes.Buffer
	bits := daemonBoot(slog.New(slog.NewTextHandler(&logBuf, nil)), opts)
	if bits.code != 1 {
		t.Fatalf("code = %d, want the boot refusal", bits.code)
	}
	if !strings.Contains(logBuf.String(), "the engine config's api_key") {
		t.Fatalf("the refusal did not name the credential: %s",
			logBuf.String())
	}
}
