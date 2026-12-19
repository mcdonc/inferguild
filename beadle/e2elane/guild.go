package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/beadle/internal/gpu"
	"github.com/mcdonc/inferguild/beadle/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// enginePin is the slice of engines/version.json the lane reads:
// the build number is the pin's own fact, and the identity string
// the supervisor advertises must agree with it (PROTOCOL.md §4's
// engine_build_min anchor). The lane hardcodes no version literal —
// moving the pin moves everything the lane knows with it.
type enginePin struct {
	Schema   int `json:"schema"`
	LlamaCPP struct {
		Tag    string `json:"tag"`
		Commit string `json:"commit"`
		Build  int    `json:"build"`
	} `json:"llama_cpp"`
}

func readPin(path string) (*enginePin, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var p enginePin
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if p.LlamaCPP.Build <= 0 {
		return nil, fmt.Errorf("%s: llama_cpp.build missing", path)
	}
	return &p, nil
}

func (p *enginePin) identity() string {
	return fmt.Sprintf("llama.cpp b%d", p.LlamaCPP.Build)
}

// guild is the lane's minted trust fixture: a fresh ed25519 pair, a
// signed catalog naming the smoke model's true digest, and the
// verifier store the supervisor's gate consults. Nothing here is
// stubbed — it is the same signature check and container hash the
// production beadle runs, exercised end to end: the lane declares
// the gguf container the smoke model lies in, and the hash rung
// verifies the real weights in place.
type guild struct {
	identity string
	dir      string
	store    *verify.Store
}

func mintGuild(pin *enginePin, modelID, modelPath string) (*guild, error) {
	// The model's true digest: the catalog must name the file the lane
	// was handed, or the verifier would hash a different artifact than
	// the one the child loads.
	sum, size, err := fileDigest(modelPath)
	if err != nil {
		return nil, err
	}
	entry := protocol.ModelEntry{
		ID:      modelID,
		Quant:   "smoke",
		Context: defaultCtx,
		Price:   protocol.Price{InPer1k: 1, OutPer1k: 1},
		TierMin: "t1",
		Files: []protocol.ModelFile{{
			Name:   filepath.Base(modelPath),
			SHA256: hex.EncodeToString(sum[:]),
			Bytes:  size,
			URL:    "https://lane.invalid/" + filepath.Base(modelPath),
		}},
		Artifacts: []protocol.ArtifactSet{{
			Format: "gguf",
			Files: []protocol.ModelFile{{
				Name:   filepath.Base(modelPath),
				SHA256: hex.EncodeToString(sum[:]),
				Bytes:  size,
			}},
		}},
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signed, err := catalog.Sign(
		catalog.Document{Version: 1, Models: []protocol.ModelEntry{entry}},
		priv,
	)
	if err != nil {
		return nil, fmt.Errorf("sign catalog: %w", err)
	}

	dir, err := os.MkdirTemp("", "engine-lane-guild")
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*guild, error) {
		os.RemoveAll(dir)
		return nil, err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return fail(err)
	}
	pubPath := filepath.Join(dir, "guild.pub")
	if err := os.WriteFile(
		pubPath,
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}),
		0o644,
	); err != nil {
		return fail(err)
	}
	store, err := verify.New(verify.Config{
		KeyPath: pubPath,
		Models: []verify.ModelLoc{{
			ID:        modelID,
			Base:      filepath.Dir(modelPath),
			Container: "gguf",
		}},
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		return fail(fmt.Errorf("verify.New: %w", err))
	}
	passes := store.Passes()
	if err := store.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		return fail(fmt.Errorf("accept catalog: %w", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !store.WaitPass(ctx, passes) {
		return fail(fmt.Errorf("the lane's catalog never verified"))
	}
	if digest, _, ok := store.Verified(modelID); !ok {
		return fail(
			fmt.Errorf(
				"the lane's catalog did not verify %s (digest %v)",
				modelID,
				digest,
			),
		)
	}
	return &guild{identity: pin.identity(), dir: dir, store: store}, nil
}

func (g *guild) close() { os.RemoveAll(g.dir) }

// superviseStart is one live supervisor phase: the lane-run engine's
// port, the supervisor attached to it, and the stop that reaps both.
type superviseStart struct {
	sup  *engine.Supervisor
	port int
	stop func()
}

// supervisePhaseA starts the model's-own-template phase: the pinned
// server with the determinism flags, the model's own chat template
// rendering (so the template golden pins what the pinned GGUF
// carries), and the slot count the slots check asserts.
func (g *guild) supervisePhaseA(
	ctx context.Context,
	cfg *laneConfig,
	log *slog.Logger,
) (*superviseStart, error) {
	cmd := []string{
		cfg.llamaBin,
		"-m", cfg.model,
		"--host", "127.0.0.1",
		"--threads", fmt.Sprint(cfg.threads),
	}
	return g.startSupervisor(ctx, cfg, cmd, log)
}

// supervisePhaseB starts the reasoning phase: the think-declaring
// template and the deepseek reasoning format turn the pinned
// server's marker extraction on. The template is a lane constant,
// not the model's — the reasoning check pins the server's
// extraction behavior, which needs a template that declares the
// markers; the model's own template pins separately in phase A.
func (g *guild) supervisePhaseB(
	ctx context.Context,
	cfg *laneConfig,
	log *slog.Logger,
) (*superviseStart, error) {
	cmd := []string{
		cfg.llamaBin, "-m", cfg.model,
		"--host", "127.0.0.1",
		"--threads", fmt.Sprint(cfg.threads),
		"--reasoning-format", "deepseek",
		"--chat-template", thinkTemplate,
	}
	return g.startSupervisor(ctx, cfg, cmd, log)
}

// startSupervisor runs one instance of the pinned engine itself —
// attach-only (#110): the lane is the engine's operator now, the
// supervisor attaches to its URL and meters it the way production
// meters a member's engine. The engine's port is picked free so
// concurrent lane runs cannot collide, and stop reaps the process.
func (g *guild) startSupervisor(
	ctx context.Context,
	cfg *laneConfig,
	cmd []string,
	log *slog.Logger,
) (*superviseStart, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	argv := append(append([]string{}, cmd...),
		"--port", fmt.Sprint(port),
		"--parallel", fmt.Sprint(cfg.parallel),
		"--ctx-size", fmt.Sprint(cfg.ctx),
	)
	eng := exec.Command(argv[0], argv[1:]...)
	eng.Stdout = os.Stderr
	eng.Stderr = os.Stderr
	if err := eng.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", argv[0], err)
	}
	engDone := make(chan error, 1)
	go func() { engDone <- eng.Wait() }()

	sup := engine.New(engine.Config{
		Identity:       g.identity,
		URL:            fmt.Sprintf("http://127.0.0.1:%d", port),
		Parallel:       cfg.parallel,
		Models:         []engine.ModelSpec{{ID: cfg.modelID}},
		GPUProbe:       gpu.OS,
		Verifier:       g.store,
		HealthInterval: 500 * time.Millisecond,
		BenchInterval:  time.Hour,
		RequestTimeout: 30 * time.Second,
		BenchTimeout:   2 * time.Minute,
		Log:            log,
	})
	done := make(chan error, 1)
	runCtx, cancel := context.WithCancel(ctx)
	go func() { done <- sup.Run(runCtx) }()
	stop := func() {
		cancel()
		eng.Process.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			log.Error("supervisor did not stop in time")
		}
		select {
		case <-engDone:
		case <-time.After(5 * time.Second):
			log.Error("engine did not exit in time")
		}
	}
	return &superviseStart{sup: sup, port: port, stop: stop}, nil
}

// waitActive polls the supervisor's capacity snapshot until the node
// advertises active — the health probe and the 50-token
// self-benchmark both passed on the pinned engine.
func waitActive(sup *engine.Supervisor, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c := sup.Capacity(); c != nil &&
			c.State == protocol.NodeStateActive {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	state := "<nil>"
	if c := sup.Capacity(); c != nil {
		state = c.State
	}
	return fmt.Errorf("state %q after %s", state, timeout)
}

// fileDigest is the sha256 and size the catalog entry names.
func fileDigest(path string) ([sha256.Size]byte, int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return [sha256.Size]byte{}, 0, err
	}
	return sha256.Sum256(b), int64(len(b)), nil
}

// freePort picks a port for one child's 127.0.0.1 listen — the
// kernel's choice, released before the spawn claims it (the usual
// small race; acceptable for a lane process).
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
