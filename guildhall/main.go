// Command guildhall is the guild's server: sign-in, the model
// catalog, request routing, and the ledger (see README and
// docs/DESIGN.md).
//
// What exists today (issues #8, #17, #20): the /node WebSocket
// endpoint — hello/welcome session setup, the node registry, and
// liveness — the OpenAI-facing chat endpoint POST /v1/chat/completions,
// the relay that dispatches jobs to nodes and streams their answers
// back as SSE — and node identity: the §2 device flow (link.request
// → link.pending → approval → link.granted), tokens minted into the
// tokens file, and the operator approval surface
// (POST /link/{code}/approve; "guildhall link approve" posts to it).
// GET /v1/models, the catalog push, member auth, and the ledger are
// later subissues; see issue #1, the phase-0 checklist.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/relay"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "link" {
		// "guildhall link approve …" — the phase-0 approval surface,
		// an HTTP client of the running guildhall, not a second
		// server. See runLink.
		os.Exit(runLink(os.Args[2:]))
	}

	addr := flag.String("addr", "127.0.0.1:8080", "listen address (plain http/ws in dev; TLS is a later subissue)")
	tokensPath := flag.String("tokens", "", "path to the tokens file (JSON: node_id → token; link.granted mints into it — 0600)")
	linkBase := flag.String("link-base", "", "base URL for link approvals (default: http://<addr>); what link.pending carries")
	showVersion := flag.Bool("version", false, "print name and version, exit 0")
	flag.Parse()

	if *showVersion {
		fmt.Println("guildhall", version)
		return
	}
	if *tokensPath == "" {
		fmt.Fprintln(os.Stderr, "guildhall: -tokens is required (phase-0 manual minting or linking target, PROTOCOL.md §2)")
		os.Exit(2)
	}
	store, err := identity.OpenFile(*tokensPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(1)
	}
	base := *linkBase
	if base == "" {
		// A bare ":8080" addr names no host — use the loopback the
		// guildhall listens on, so the human-facing URL stays usable
		// without -link-base (review nit).
		a := *addr
		if strings.HasPrefix(a, ":") {
			a = "127.0.0.1" + a
		}
		base = "http://" + a
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	h := hub.New(hub.Config{Store: store, LinkBaseURL: base, Log: log})
	// New attaches the relay to the hub: node frames route to jobs,
	// node deaths fail the jobs they carried.
	r := relay.New(relay.Config{Hub: h, Log: log})

	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("POST /link/{code}/approve", h.LinkApproveHandler())
	mux.Handle("/v1/chat/completions", r.Handler())
	srv := &http.Server{Handler: mux}

	// Bind before logging: "listening" must be a fact, not a hope —
	// a busy port must fail the startup log with its error, not
	// print a line the lane scripts then grep for.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: listen %s: %v\n", *addr, err)
		os.Exit(1)
	}
	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "guildhall %s listening on %s: /node (ws), /v1/chat/completions (http) (tokens: %s); link approvals at POST %s/link/<code>/approve\n",
			version, ln.Addr(), *tokensPath, base)
		errCh <- srv.Serve(ln)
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
	h.Close() // disconnect the nodes; registry marks them offline; in-flight jobs fail (§1.4)
	fmt.Fprintln(os.Stderr, "guildhall: shut down")
}

// runLink implements "guildhall link approve <code> --member <name>":
// §2's approval step, operator-shaped in phase 0 (the member's
// browser page arrives with sign-in). It posts to the running
// guildhall's approve route — the server stays the only writer of
// the tokens file, so an approval never races a mint.
func runLink(args []string) int {
	fs := flag.NewFlagSet("guildhall link approve", flag.ContinueOnError)
	member := fs.String("member", "", "member name to bind the node to (required)")
	addr := fs.String("addr", "127.0.0.1:8080", "the running guildhall's address")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall link approve <code> --member <name> [--addr host:port]")
		fs.PrintDefaults()
	}
	if len(args) == 0 || args[0] != "approve" {
		fs.Usage()
		return 2
	}
	// The code is positional and the CLI reads naturally with it
	// first ("link approve ABCD-1234 --member alice"), but Go's
	// flag parsing stops at the first positional — so pull a
	// leading positional out before parsing; a trailing one still
	// works through fs.Arg.
	rest := args[1:]
	var code string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		code, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if code == "" && fs.NArg() == 1 {
		code = fs.Arg(0)
	}
	if code == "" || *member == "" {
		fs.Usage()
		return 2
	}

	form := url.Values{"member": {*member}}
	endpoint := fmt.Sprintf("http://%s/link/%s/approve", *addr, code)
	// Bounded: a wedged guildhall fails the CLI in 10s, not never
	// (review nit — the default client has no timeout).
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(endpoint, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: approve %s: %v\n", code, err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := strings.TrimSpace(string(body))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "guildhall: approve %s: %s: %s\n", code, resp.Status, text)
		return 1
	}
	fmt.Println(text)
	return 0
}
