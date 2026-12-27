package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

type guild struct {
	identity string
	dir      string
	store    *verify.Store
}

func mintGuild(identity, modelID, modelPath string) (*guild, error) {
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
		_ = os.RemoveAll(dir)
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
	return &guild{identity: identity, dir: dir, store: store}, nil
}

func (g *guild) close() { _ = os.RemoveAll(g.dir) }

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
	engDone := make(chan struct{}, 1)
	go func() { _ = eng.Wait(); engDone <- struct{}{} }()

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
	done := make(chan struct{}, 1)
	runCtx, cancel := context.WithCancel(ctx)
	go func() { _ = sup.Run(runCtx); done <- struct{}{} }()
	stop := func() {
		cancel()
		// The kill is best-effort: the process may already be gone.
		_ = eng.Process.Kill()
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
