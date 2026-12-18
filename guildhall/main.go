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
// The ledger's store landed with #32 — SQLite via modernc.org/sqlite
// (pure Go, no cgo): members, floors, and the append-only double-entry
// journal, opened at boot when -ledger names a path — and #33's
// metering rows flow into it from the relay. The Book of Rates landed
// with #42: the founder-curated catalog file (-catalog) signed with
// the guild's ed25519 key (-catalog-key, "guildhall catalog keygen"
// mints one) and published to nodes as §4's catalog.update — full
// snapshot on connect, republished on change — with the relay's
// prices and plausibility bands flowing from the manifest entries.
// #45 opens the Book of Rates to clients: GET /v1/models lists the
// catalog verbatim — boring ids, labels leaking live state (nodes
// hot, queue depth), rank, and the price at groat face value in
// x-guild fields. The beadle's verify-before-load and member auth
// are later subissues. See issue #1, the phase-0 checklist.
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

	"github.com/mcdonc/inferguild/internal/catalog"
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
	if len(os.Args) > 1 && os.Args[1] == "catalog" {
		// "guildhall catalog keygen …" — the founder's key mint, a
		// local file operation, not a server. See runCatalog.
		os.Exit(runCatalog(os.Args[2:]))
	}

	addr := flag.String("addr", "127.0.0.1:8080", "listen address (plain http/ws in dev; TLS is a later subissue)")
	tokensPath := flag.String("tokens", "", "path to the tokens file (JSON: node_id → token or {token, member}; link.granted mints into it — 0600)")
	ledgerPath := flag.String("ledger", "", "path to the ledger store (SQLite: members, floors, the append-only journal; the dev member is seeded at boot; the relay writes metering rows (#33), spend entries (#34), and plausibility verdicts (#36))")
	catalogPath := flag.String("catalog", "", "path to the founder-curated catalog file (JSON: version + model manifests, PROTOCOL.md §4; loaded, signed, and published to nodes as catalog.update — a model with a manifest entry is priced and banded by it)")
	catalogKeyPath := flag.String("catalog-key", "", "path to the guild's ed25519 signing key (PKCS#8 PEM, owner-only 0600; signs the catalog — mint one with 'guildhall catalog keygen')")
	rate := flag.Int64("rate", 1, "groats per 1,000 tokens — the default rate for every model (0: the guild is free, rows but no entries; per-model rates arrive with the Book of Rates)")
	floor := flag.Int64("floor", -100, "groats — the floor for members without a floors row: the moot's number, curated by the founder in phase 0; ≤ 0")
	maxTokens := flag.Int("max-tokens", 2048, "worst-case tokens a request that omits max_tokens is priced at in the floor check")
	maxTokS := flag.Float64("max-tok-s", 1e6, "tokens per second — the plausibility ceiling for models without a catalog entry: a measured delivery rate above it voids the job's credit (0: unjudged). The default is the test tier, generous enough that the mock engine's instant replies pass; a model with a manifest entry is banded at its performance-class tier instead")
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
	if (*catalogPath == "") != (*catalogKeyPath == "") {
		fmt.Fprintln(os.Stderr, "guildhall: -catalog and -catalog-key name the pair (the file the founder curates, the key that signs it) — give both or neither")
		os.Exit(2)
	}
	os.Exit(runServer(serverCfg{
		addr: *addr, tokensPath: *tokensPath, ledgerPath: *ledgerPath,
		catalogPath: *catalogPath, catalogKeyPath: *catalogKeyPath,
		rate: *rate, floor: *floor, maxTokens: int64(*maxTokens), maxTokS: *maxTokS,
		linkBase: *linkBase,
	}))
}

// serverCfg is the resolved command line — the values runServer
// boots from. main validates them; runServer consumes them.
type serverCfg struct {
	addr           string
	tokensPath     string
	ledgerPath     string
	catalogPath    string
	catalogKeyPath string
	linkBase       string
	rate           int64
	floor          int64
	maxTokens      int64
	maxTokS        float64
}

// runServer boots and serves: the tokens store, the catalog, the
// hub, the ledger, the relay, the watch, the listener — in that
// order, so no request can arrive before its writer is ready. It
// returns the process's exit code; boot failures print and exit
// inside it (os.Exit semantics per path, as before the split).
func runServer(cfg serverCfg) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	store, err := identity.OpenFile(cfg.tokensPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return 1
	}
	// The catalog (issue #42): loaded, validated, and signed at
	// boot — a bad file or a loose key mode fails here, before any
	// node trusts what this guildhall would publish. Open before
	// the hub and relay so both can hold it; the file watch starts
	// after the listener is up.
	cat, err := openCatalog(cfg, log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return 1
	}
	base := linkBaseURL(cfg.addr, cfg.linkBase)
	h := hub.New(hub.Config{Store: store, LinkBaseURL: base, Log: log, Catalog: catalogOf(cat)})

	// Bind before logging: "listening" must be a fact, not a hope —
	// a busy port must fail the startup log with its error, not
	// print a line the lane scripts then grep for.
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: listen %s: %v\n", cfg.addr, err)
		return 1
	}

	// The ledger store (issue #32) opens before the relay and the
	// serve loop: the relay writes #33's metering rows, #34's spend
	// entries, and #36's plausibility verdicts through it, and no
	// request may arrive before the store is ready — the journal's
	// phase-0 writers have all landed.
	led, err := openLedger(cfg.ledgerPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return 1
	}

	// New attaches the relay to the hub: node frames route to jobs,
	// node deaths fail the jobs they carried — and every terminal
	// job's metering row lands in the ledger (#33) beside its spend
	// entry (#34): the floor gate before dispatch, the double entry
	// at stream end, the serving node's member credited through
	// the same tokens file the hub authenticates against — and
	// #36's plausibility verdict on the credit leg, measured on
	// the gateway's own count and clock. #42's Book of Rates rides
	// the same billing seam: a model with a manifest entry is
	// priced at the manifest's halves and banded at its tier —
	// the flags serve the models the catalog does not list, so
	// the posting path and the floor rule are the ones #34 built.
	billing := &relay.Billing{
		RateDefault: cfg.rate, FloorDefault: cfg.floor, MaxTokens: cfg.maxTokens,
		BandDefault: cfg.maxTokS,
	}
	if cat != nil {
		billing.Catalog = cat
	}
	r := relay.New(relay.Config{Hub: h, Ledger: led, Identity: store, Log: log,
		Billing: billing})

	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("POST /link/{code}/approve", h.LinkApproveHandler())
	mux.Handle("/v1/chat/completions", r.Handler())
	mux.Handle("/v1/models", r.ModelsHandler())
	srv := &http.Server{Handler: mux}

	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "guildhall %s listening on %s: /node (ws), /v1/chat/completions and /v1/models (http) (tokens: %s); link approvals at POST %s/link/<code>/approve\n",
			version, ln.Addr(), cfg.tokensPath, base)
		errCh <- srv.Serve(ln)
	}()

	// The catalog watch (§4's on-change half): the founder's edit
	// to the catalog file reloads, re-signs, and republishes to
	// every connected node — no restart. The context ends in
	// shutdown, before the hub closes the sessions it would
	// publish to.
	watchCancel := startCatalogWatch(cat, h)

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

	shutdown(watchCancel, srv, h, led)
	if serveErr != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", serveErr)
		return 1
	}
	return 0
}

// openCatalog loads the Book of Rates when the flags name it, and
// returns nil,nil when they name nothing — no catalog is a valid
// guildhall (the flags' seam serves every model). A bad file, a
// bad key, or a loose key mode is the error: no node may trust a
// guildhall that could not sign what it holds. The caller prints
// and exits, like its other boot failures.
func openCatalog(cfg serverCfg, log *slog.Logger) (*catalog.Service, error) {
	if cfg.catalogPath == "" {
		return nil, nil
	}
	cat, err := catalog.Open(catalog.Config{Path: cfg.catalogPath, KeyPath: cfg.catalogKeyPath, Log: log})
	if err != nil {
		return nil, err
	}
	v, body, _ := cat.Snapshot()
	fmt.Fprintf(os.Stderr, "guildhall: catalog open: %s (version %d, %d models; republished to nodes on change)\n",
		cfg.catalogPath, v, len(body.Models))
	return cat, nil
}

// linkBaseURL resolves -link-base: the flag when given, else the
// loopback the guildhall listens on. A bare ":8080" addr names no
// host — the loopback keeps the human-facing URL usable without
// -link-base (review nit).
func linkBaseURL(addr, base string) string {
	if base != "" {
		return base
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	return "http://" + addr
}

// startCatalogWatch runs §4's on-change half: the founder's edit
// to the catalog file reloads, re-signs, and republishes to every
// connected node — no restart. The returned cancel ends the watch
// (shutdown calls it before the hub closes the sessions it would
// publish to).
func startCatalogWatch(cat *catalog.Service, h *hub.Hub) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	if cat != nil {
		cat.OnChange(h.PublishCatalog)
		go cat.Run(ctx)
	}
	return cancel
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

// catalogOf wraps a *catalog.Service as the hub's Catalog without
// the nil-interface trap: a nil *catalog.Service assigned straight
// to the interface field would make a non-nil interface holding a
// nil pointer, and the hub would call into it.
func catalogOf(cat *catalog.Service) hub.Catalog {
	if cat == nil {
		return nil
	}
	return cat
}

// shutdown brings the server down in order: the catalog watch
// stops first (nothing left to publish), the HTTP server stops
// taking requests, the nodes are disconnected (their in-flight jobs
// fail client-side, §1.4), and the ledger store closes cleanly.
// Every exit path after the store opens funnels through here —
// os.Exit skips defers, so the error path calls this before
// exiting, not a deferred close. Boot failures before this point
// have nothing to shut down: openLedger closes its own store.
func shutdown(watchCancel func(), srv *http.Server, h *hub.Hub, led *ledger.Store) {
	watchCancel()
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

// runCatalog implements "guildhall catalog keygen": mints the
// guild's ed25519 signing key — the catalog's trust root and the
// same key discipline the engine-signing script holds (DESIGN:
// one guild key, one trust root). The private key is written
// owner-only and atomically; the public half prints to stdout as
// PEM, for the founder to pin wherever members verify catalogs
// (the beadle reads it with its verify-before-load, the next
// issue). An existing key file is refused: rotating the trust
// root is a deliberate act, not a re-run.
func runCatalog(args []string) int {
	fs := flag.NewFlagSet("guildhall catalog keygen", flag.ContinueOnError)
	out := fs.String("o", "catalog-key.pem", "output path for the private key (PKCS#8 PEM, written 0600)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall catalog keygen [-o key.pem]")
		fs.PrintDefaults()
	}
	if len(args) == 0 || args[0] != "keygen" {
		fs.Usage()
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	pub, err := catalog.GenerateKey(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: keygen: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "guildhall: key written: %s (0600) — the private half never leaves the guildhall\n", *out)
	fmt.Println(string(pub))
	return 0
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
