// Command beadle is the node agent a guild member runs on their own
// machine: it offers spare GPU hours to the guild and streams answers
// back over an outbound connection to the guildhall (see README and
// docs/DESIGN.md).
//
// What exists today (issues #12 and #16): the guildhall link — hello
// with the phase-0 manually minted token, capacity advertisement on
// the welcome heartbeat and on change — and the engine supervisor
// behind the advertisement: an external engine URL in dev, a spawned
// llama-server per model otherwise, health-probed and
// self-benchmarked before the node may say active. Honest capacity
// measurement beyond that, the linking device flow, TLS, and job
// serving are later subissues; see issue #1, the phase-0 checklist.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/dial"
	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/protocol"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func main() {
	guildhallURL := flag.String("guildhall", "ws://127.0.0.1:8080/node",
		"guildhall /node URL (plain ws:// in dev; TLS is a later subissue)")
	nodeID := flag.String("node", "", "this node's id (must have an entry in the tokens file)")
	tokensPath := flag.String("tokens", "", "path to the phase-0 tokens file (JSON: node_id → token)")
	enginePath := flag.String("engine", "dev/engine.json",
		"path to the engine config (JSON: identity, url or command, models)")
	showVersion := flag.Bool("version", false, "print name and version, exit 0")
	flag.Parse()

	if *showVersion {
		fmt.Println("beadle", version)
		return
	}
	if *nodeID == "" || *tokensPath == "" {
		fmt.Fprintln(os.Stderr, "beadle: -node and -tokens are required (phase-0 manual minting, PROTOCOL.md §2)")
		os.Exit(2)
	}
	token, err := loadToken(*tokensPath, *nodeID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		os.Exit(1)
	}
	engCfg, err := loadEngineConfig(*enginePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		os.Exit(1)
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	sup := engine.New(engine.Config{
		Identity: engCfg.Identity,
		URL:      engCfg.URL,
		Command:  engCfg.Command,
		Models:   engCfg.Models,
		Log:      log,
	})
	d := dial.New(dial.Config{
		URL:      *guildhallURL,
		NodeID:   *nodeID,
		Token:    token,
		Daemon:   daemonReport(engCfg.Identity),
		Capacity: sup.Capacity,
		Log:      log,
	})
	// §1.3's "and on change": the supervisor's snapshot flips (a
	// health flip, a new benchmark rate) become out-of-band
	// advertisements through the dialer's poke.
	go func() {
		for range sup.Changes() {
			d.Notify()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	dialDone := make(chan error, 1)
	engDone := make(chan error, 1)
	go func() { dialDone <- d.Run(ctx) }()
	go func() { engDone <- sup.Run(ctx) }()

	fmt.Fprintf(os.Stderr, "beadle %s linking to %s as %s (engine %s)\n",
		version, *guildhallURL, *nodeID, engCfg.Identity)
	if err := waitShutdown(sig, cancel, dialDone, engDone); err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "beadle: shut down")
}

// waitShutdown owns main's exit. Each Run's outcome is forwarded
// as it lands: a Run that returns on its own is a configuration
// error (both loops otherwise run until cancelled), and it must
// cancel the other side at once — the dialer never returns while
// it is healthy, so waiting for both before acting would hang the
// exit path. A signal cancels both; the engine supervisor kills
// its children on the way out, and a clean shutdown waits bounded
// for both to unwind — no orphaned engine on a beadle exit.
func waitShutdown(sig <-chan os.Signal, cancel context.CancelFunc, dialDone, engDone <-chan error) error {
	results := make(chan error, 2)
	for _, ch := range []<-chan error{dialDone, engDone} {
		go func(ch <-chan error) { results <- <-ch }(ch)
	}

	remaining := 2
	var firstErr error
	var timeout <-chan time.Time
	for remaining > 0 {
		select {
		case err := <-results:
			remaining--
			if err != nil && !errors.Is(err, context.Canceled) && firstErr == nil {
				firstErr = err
				cancel() // a Run failed on its own; stop the other now
				// The exit bound is not signal-only: a Run that ignored
				// the cancellation could otherwise hang this drain.
				timeout = time.After(10 * time.Second)
			}
		case <-sig:
			cancel()
			sig = nil // swallow later signals; draining from here
			timeout = time.After(10 * time.Second)
		case <-timeout:
			if firstErr != nil {
				return firstErr
			}
			return fmt.Errorf("shutdown timed out with %d component(s) still running", remaining)
		}
	}
	return firstErr
}

// daemonReport is hello's inventory (PROTOCOL.md §1): the daemon's
// own name and version, the engine identity from the engine config,
// and the OS. The identity is config-supplied on purpose (see
// engine.Config.Identity): "llama.cpp b1234" in production,
// "mock-engine b0" in dev — the build number that anchors
// engine_build_min is the pinned bundle's fact, not something the
// beadle could measure honestly at runtime.
func daemonReport(engineIdentity string) protocol.DaemonReport {
	return protocol.DaemonReport{
		Name:    "beadle",
		Version: version,
		Engine:  engineIdentity,
		OS:      runtime.GOOS,
	}
}

// loadToken reads this node's token from the phase-0 tokens file —
// the same JSON object of node_id → token the guildhall reads, so
// one dev fixture serves both sides. An empty node id or token value
// is rejected: an empty secret would authenticate nothing, and a
// beadle that auth-fails forever on a bad file should fail at
// startup instead. The value is a bearer secret: never logged.
func loadToken(path, nodeID string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read tokens file: %w", err)
	}
	var tokens map[string]string
	if err := json.Unmarshal(b, &tokens); err != nil {
		return "", fmt.Errorf("parse tokens file %s: %w", path, err)
	}
	if nodeID == "" {
		return "", fmt.Errorf("empty node id")
	}
	token, ok := tokens[nodeID]
	if !ok || token == "" {
		return "", fmt.Errorf("tokens file %s: no token for node %q", path, nodeID)
	}
	return token, nil
}

// engineFile is the on-disk half of engine.Config: the parts an
// operator sets. The supervisor's timings and log stay code-owned —
// a config file that could silently retune the health cadence is a
// debugging trap, not a feature.
type engineFile struct {
	Identity string             `json:"identity"`
	URL      string             `json:"url,omitempty"`
	Command  []string           `json:"command,omitempty"`
	Models   []engine.ModelSpec `json:"models"`
}

// loadEngineConfig reads the engine config and checks its file-level
// shape, naming the file in every error. Field-level validation —
// ids, ports, paths — is engine.Config's own, at Run: here the goal
// is that an unusable file dies at startup with the path in the
// message, where the operator sees it.
func loadEngineConfig(path string) (engineFile, error) {
	var cfg engineFile
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read engine config: %w", err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("parse engine config %s: %w", path, err)
	}
	switch {
	case cfg.Identity == "":
		return cfg, fmt.Errorf("engine config %s: no identity (hello.daemon.engine must be honest)", path)
	case cfg.URL == "" && len(cfg.Command) == 0:
		return cfg, fmt.Errorf("engine config %s: neither url nor command", path)
	case cfg.URL != "" && len(cfg.Command) > 0:
		return cfg, fmt.Errorf("engine config %s: url and command are mutually exclusive", path)
	case len(cfg.Models) == 0:
		return cfg, fmt.Errorf("engine config %s: no models", path)
	}
	return cfg, nil
}
