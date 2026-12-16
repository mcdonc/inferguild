// Command beadle is the node agent a guild member runs on their own
// machine: it offers spare GPU hours to the guild and streams answers
// back over an outbound connection to the guildhall (see README and
// docs/DESIGN.md).
//
// What exists today (issue #12): the guildhall link — hello with the
// phase-0 manually minted token, capacity advertisement on the
// welcome heartbeat, and reconnect with backoff. Engine supervision,
// honest capacity measurement, the linking device flow, and job
// serving are later subissues; see issue #1, the phase-0 checklist.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/mcdonc/inferguild/beadle/internal/dial"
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

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	d := dial.New(dial.Config{
		URL:    *guildhallURL,
		NodeID: *nodeID,
		Token:  token,
		Daemon: daemonReport(),
		Log:    log,
	})

	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	fmt.Fprintf(os.Stderr, "beadle %s linking to %s as %s\n", version, *guildhallURL, *nodeID)
	select {
	case err := <-done:
		// A configuration error is permanent; anything else here is
		// cancellation, which is the plain shutdown path.
		if err != nil && err != context.Canceled {
			fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
			os.Exit(1)
		}
	case <-sig:
		cancel()
		// Run unwinds its session on cancellation; give it a
		// bounded wait rather than exiting mid-write.
		if err := <-done; err != nil && err != context.Canceled {
			fmt.Fprintf(os.Stderr, "beadle: shutdown: %v\n", err)
		}
	}
	fmt.Fprintln(os.Stderr, "beadle: shut down")
}

// daemonReport is hello's inventory (PROTOCOL.md §1): the daemon's
// own name and version, the engine build string, and the OS. The
// engine is honestly "unwired" until the engine supervisor subissue;
// the guildhall routes against engine build numbers, so a made-up
// value here would poison future routing.
func daemonReport() protocol.DaemonReport {
	return protocol.DaemonReport{
		Name:    "beadle",
		Version: version,
		Engine:  "unwired",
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
