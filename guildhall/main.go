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
// GET /v1/models, the catalog push, and member auth are later
// subissues; the ledger's store landed with #32 — SQLite via
// modernc.org/sqlite (pure Go, no cgo): members, floors, and the
// append-only double-entry journal, opened at boot when -ledger
// names a path — and #33's metering rows flow into it from the
// relay. See issue #1, the phase-0 checklist.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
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
	"github.com/mcdonc/inferguild/internal/ledger"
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
	tokensPath := flag.String("tokens", "", "path to the tokens file (JSON: node_id → token or {token, member}; link.granted mints into it — 0600)")
	ledgerPath := flag.String("ledger", "", "path to the ledger store (SQLite: members, floors, the append-only journal; the dev member is seeded at boot; the relay writes metering rows (#33), spend entries (#34), and plausibility verdicts (#36))")
	rate := flag.Int64("rate", 1, "groats per 1,000 tokens — the default rate for every model (0: the guild is free, rows but no entries; per-model rates arrive with the Book of Rates)")
	floor := flag.Int64("floor", -100, "groats — the floor for members without a floors row: the moot's number, curated by the founder in phase 0; ≤ 0")
	maxTokens := flag.Int("max-tokens", 2048, "worst-case tokens a request that omits max_tokens is priced at in the floor check")
	maxTokS := flag.Float64("max-tok-s", 1e6, "tokens per second — the plausibility ceiling for models without a band entry: a measured delivery rate above it voids the job's credit (0: unjudged). The default is the test tier, generous enough that the mock engine's instant replies pass; the manifest's performance-class tier replaces it later")
	linkBase := flag.String("link-base", "", "base URL for link approvals (default: http://<addr>); what link.pending carries")
	showVersion := flag.Bool("version", false, "print name and version, exit 0")
	flag.Parse()

	if *showVersion {
		fmt.Println("guildhall", version)
		return
	}
	if err := validateBillingFlags(*floor, *rate, int64(*maxTokens), *maxTokS); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(2)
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

	// Bind before logging: "listening" must be a fact, not a hope —
	// a busy port must fail the startup log with its error, not
	// print a line the lane scripts then grep for.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: listen %s: %v\n", *addr, err)
		os.Exit(1)
	}

	// The ledger store (issue #32) opens before the relay and the
	// serve loop: the relay writes #33's metering rows, #34's spend
	// entries, and #36's plausibility verdicts through it, and no
	// request may arrive before the store is ready — the journal's
	// phase-0 writers have all landed.
	led, err := openLedger(*ledgerPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(1)
	}

	// New attaches the relay to the hub: node frames route to jobs,
	// node deaths fail the jobs they carried — and every terminal
	// job's metering row lands in the ledger (#33) beside its spend
	// entry (#34): the floor gate before dispatch, the double entry
	// at stream end, the serving node's member credited through
	// the same tokens file the hub authenticates against — and
	// #36's plausibility verdict on the credit leg, measured on
	// the gateway's own count and clock.
	r := relay.New(relay.Config{Hub: h, Ledger: led, Identity: store, Log: log,
		Billing: &relay.Billing{
			RateDefault: *rate, FloorDefault: *floor, MaxTokens: int64(*maxTokens),
			BandDefault: *maxTokS,
		}})

	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("POST /link/{code}/approve", h.LinkApproveHandler())
	mux.Handle("/v1/chat/completions", r.Handler())
	srv := &http.Server{Handler: mux}

	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "guildhall %s listening on %s: /node (ws), /v1/chat/completions (http) (tokens: %s); link approvals at POST %s/link/<code>/approve\n",
			version, ln.Addr(), *tokensPath, base)
		errCh <- srv.Serve(ln)
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	var serveErr error
	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			// A dead server still funnels through the shutdown below:
			// the ledger closes on every exit path after it is open
			// (boot failures close inside openLedger; os.Exit skips
			// defers).
			serveErr = err
		}
	case <-sig:
	}

	shutdown(srv, h, led)
	if serveErr != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", serveErr)
		os.Exit(1)
	}
}

// validateBillingFlags refuses the misconfigurations a floor, a
// rate, a budget, or a band cannot mean: a positive floor is a
// minimum balance, not a limit, and would 402 every member at
// balance zero forever; a negative rate would pay members to
// spend; a non-positive worst-case budget would price every
// request that omits max_tokens at zero — the exact dodge the
// estimate exists to close; a negative or non-finite band ceiling
// is silently unjudged otherwise (0 alone means unjudged).
func validateBillingFlags(floor, rate, maxTokens int64, maxTokS float64) error {
	if floor > 0 {
		return fmt.Errorf("-floor is how negative a balance may go (−100, not 100) — it must be ≤ 0")
	}
	if rate < 0 {
		return fmt.Errorf("-rate cannot be negative — a negative rate would pay members to spend")
	}
	if maxTokens <= 0 {
		return fmt.Errorf("-max-tokens is the worst-case budget a request that omits one is priced at — it must be positive")
	}
	if math.IsNaN(maxTokS) || math.IsInf(maxTokS, 0) || maxTokS < 0 {
		return fmt.Errorf("-max-tok-s is the plausibility ceiling in tokens per second — it must be zero (unjudged) or a positive finite number")
	}
	return nil
}

// openLedger opens the store at path when one is named and seeds
// the dev member — the relay's Identify default — so #33's metering
// rows find their member the moment they land. An empty path
// returns a nil store: the ledger is optional, and the relay answers
// with its count either way.
func openLedger(path string) (*ledger.Store, error) {
	if path == "" {
		return nil, nil
	}
	s, err := ledger.Open(path)
	if err != nil {
		return nil, err
	}
	if err := s.EnsureMember("dev"); err != nil {
		s.Close()
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "guildhall: ledger open: %s (metering rows #33, spend entries #34, credit rules #35, plausibility voids #36)\n", path)
	return s, nil
}

// shutdown brings the server down in order: the HTTP server stops
// taking requests, the nodes are disconnected (their in-flight jobs
// fail client-side, §1.4), and the ledger store closes cleanly.
// Every exit path after the store opens funnels through here —
// os.Exit skips defers, so the error path calls this before
// exiting, not a deferred close. Boot failures before this point
// have nothing to shut down: openLedger closes its own store.
func shutdown(srv *http.Server, h *hub.Hub, led *ledger.Store) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: shutdown: %v\n", err)
	}
	h.Close()
	if led != nil {
		if err := led.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "guildhall: ledger close: %v\n", err)
		}
	}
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
