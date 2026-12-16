// Command guildhall is the guild's server: sign-in, the model
// catalog, request routing, and the ledger (see README and
// docs/DESIGN.md).
//
// What exists today (issue #8): the /node WebSocket endpoint —
// hello/welcome session setup, the node registry, and liveness. The
// OpenAI-facing HTTP endpoints, the catalog push, and routing are
// later subissues; see issue #1, the phase-0 checklist.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mcdonc/inferguild/guildhall/internal/hub"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address (plain ws:// in dev; TLS is a later subissue)")
	tokensPath := flag.String("tokens", "", "path to the phase-0 tokens file (JSON: node_id → token)")
	showVersion := flag.Bool("version", false, "print name and version, exit 0")
	flag.Parse()

	if *showVersion {
		fmt.Println("guildhall", version)
		return
	}
	if *tokensPath == "" {
		fmt.Fprintln(os.Stderr, "guildhall: -tokens is required (phase-0 manual minting, PROTOCOL.md §2)")
		os.Exit(2)
	}
	tokens, err := loadTokens(*tokensPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(1)
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	h := hub.New(hub.Config{Tokens: tokens, Log: log})

	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	srv := &http.Server{Addr: *addr, Handler: mux}

	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "guildhall %s listening on ws://%s/node (%d node token(s))\n",
			version, *addr, len(tokens))
		errCh <- srv.ListenAndServe()
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
			os.Exit(1)
		}
	case <-sig:
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: shutdown: %v\n", err)
	}
	h.Close() // disconnect the nodes; registry marks them offline
	fmt.Fprintln(os.Stderr, "guildhall: shut down")
}

// loadTokens reads the phase-0 tokens file: a JSON object of node_id
// → token. Empty node ids or token values are rejected — an empty
// secret would authenticate a node that sends nothing, which is a
// silent hole, not a shortcut. The values are bearer secrets: this
// file is the dev fixture, not production auth — the linking flow
// (PROTOCOL.md §2) is the target shape.
func loadTokens(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read tokens file: %w", err)
	}
	var tokens map[string]string
	if err := json.Unmarshal(b, &tokens); err != nil {
		return nil, fmt.Errorf("parse tokens file %s: %w", path, err)
	}
	for id, token := range tokens {
		if id == "" || token == "" {
			return nil, fmt.Errorf("tokens file %s: empty node id or token", path)
		}
	}
	return tokens, nil
}
