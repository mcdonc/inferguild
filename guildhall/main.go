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
// x-guild fields. #53 closes the loop the other side: the OpenAI
// surface authenticates Bearer member keys (a separate keys file,
// hashes only on disk, minted and revoked by the operator CLI
// "guildhall key"), the /node dial keeps its node tokens (#20), and
// -tls-cert/-tls-key serve https/wss from one listener.
// #54 makes the guildhall the release channel: -release-dir names a
// CI-staged, guild-key-signed bundle set (beadle tarballs per
// platform, engine bundles per backend, signed SHA256SUMS) that is
// verified whole at boot and served at stable URLs (/release/<file>
// and /release/manifest.json), with the beadle.sh installer served
// at /beadle.sh carrying the hall's own URL. #90 adds the challenge
// rung's guildhall half (PROTOCOL.md §9): -challenges names the
// founder-curated probe file, the scheduler dispatches signed,
// rotating sets to the nodes and judges the answers, and the relay
// routes a model above its ad's declared word only while its node's
// current challenge passes. The
// beadle's verify-before-load is a later subissue. See issue #1, the
// phase-0 checklist.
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
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mcdonc/inferguild/internal/account"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberkey"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/release"
	"github.com/mcdonc/inferguild/protocol"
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
	if len(os.Args) > 1 && os.Args[1] == "key" {
		// "guildhall key issue|revoke …" — the operator's member-key
		// mint (#53), a local file operation against the keys file,
		// not a server. See runKey.
		os.Exit(runKey(os.Args[2:]))
	}

	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	tokensPath := flag.String("tokens", "", "path to the tokens file (JSON: node_id → token or {token, member}; link.granted mints into it — 0600)")
	auth := flag.Bool("auth", true, "member-key auth on the OpenAI surface (Bearer keys from -member-keys; a request without a valid key gets 401). The dev loop passes -auth=false explicitly — auth is the default, not the silent mode")
	memberKeysPath := flag.String("member-keys", "", "path to the member-keys file (JSON of key-hash → {member, issued}, 0600 — hashes only, never the keys; mint with 'guildhall key issue --member <name>')")
	tlsCert := flag.String("tls-cert", "", "path to the TLS certificate chain (PEM) — with -tls-key, one listener serves https/wss; operator-provided certs (ACME stays out: a fronting proxy is the other road)")
	tlsKeyPath := flag.String("tls-key", "", "path to the TLS private key (PEM)")
	ledgerPath := flag.String("ledger", "", "path to the ledger store (SQLite: members, floors, the append-only journal; the dev member is seeded at boot; the relay writes metering rows (#33), spend entries (#34), and plausibility verdicts (#36))")
	backupDir := flag.String("backup-dir", "", "directory for nightly ledger snapshots (VACUUM INTO — a consistent copy even under live writes; the guildhall snapshots itself, one less moving part; empty: no backups)")
	backupInterval := flag.Duration("backup-interval", 24*time.Hour, "time between ledger snapshots when -backup-dir is set (the nightly cadence; the first snapshot runs at boot)")
	backupKeep := flag.Int("backup-keep", 14, "snapshots kept in -backup-dir; older ones are pruned after each snapshot (the newest always survives — retention never deletes the only copy)")
	catalogPath := flag.String("catalog", "", "path to the founder-curated catalog file (JSON: version + model manifests, PROTOCOL.md §4; loaded, signed, and published to nodes as catalog.update — a model with a manifest entry is priced and banded by it)")
	catalogKeyPath := flag.String("catalog-key", "", "path to the guild's ed25519 signing key (PKCS#8 PEM, owner-only 0600; signs the catalog — mint one with 'guildhall catalog keygen'; with -release-dir, the same key also verifies the release set — one guild key, one trust root)")
	releaseDir := flag.String("release-dir", "", "path to the CI-staged release dir (beadle + engine bundles, signed SHA256SUMS, staged public key; enables the release channel: /beadle.sh and /release/<file> at stable URLs) — needs -catalog-key, the key whose signature the set must carry")
	rate := flag.Int64("rate", 1, "groats per 1,000 tokens — the default rate for every model (0: the guild is free, rows but no entries; per-model rates arrive with the Book of Rates)")
	floor := flag.Int64("floor", -100, "groats — the floor for members without a floors row: the assembly's number, curated by the founder in phase 0; ≤ 0")
	maxTokens := flag.Int("max-tokens", 2048, "worst-case tokens a request that omits max_tokens is priced at in the floor check")
	assuranceFloor := flag.String("assurance-floor", "declared", "the moot's dispatch floor (#84): the assurance rung — declared, challenge-verified, hash-verified — a node's advertised model must meet before the relay sends it a job; declared routes every rung the ads carry, and a requester may tighten it per request with the X-Guild-Assurance-Min header, never loosen it")
	challengesPath := flag.String("challenges", "", "path to the challenge probe file (#90, PROTOCOL.md §9: JSON — per model, the pool of probe variants the signed sets are built from; the scheduler dispatches them, judges the answers, and mints the challenge-verified rung) — needs -catalog-key, the same guild key that signs every set")
	challengeInterval := flag.Duration("challenge-interval", time.Hour, "spot-check cadence (#90): how long one challenge answer keeps a node+model fresh, and the scheduler's tick — a node that never answers hears its set again at every tick; the first tick runs at boot")
	challengeRotate := flag.Duration("challenge-rotate", 24*time.Hour, "how often the live challenge set id rotates (#90): a fresh id re-signs the set, lapses every verdict earned under the old one, and the nodes earn the rung again")
	maxTokS := flag.Float64("max-tok-s", 1e6, "tokens per second — the plausibility ceiling for models without a catalog entry: a measured delivery rate above it voids the job's credit (0: unjudged). The default is the test tier, generous enough that the mock engine's instant replies pass; a model with a manifest entry is banded at its performance-class tier instead")
	linkBase := flag.String("link-base", "", "base URL for link approvals (default: http://<addr>); what link.pending carries")
	showVersion := flag.Bool("version", false, "print name and version, exit 0")
	flag.Parse()

	if *showVersion {
		fmt.Println("guildhall", version)
		return
	}
	if err := validateBootFlags(*tokensPath, *auth, *memberKeysPath, *catalogPath, *catalogKeyPath, *releaseDir, *tlsCert, *tlsKeyPath,
		*floor, *rate, int64(*maxTokens), *maxTokS, *backupDir, *backupInterval, *backupKeep, *assuranceFloor,
		*challengesPath, *challengeInterval, *challengeRotate); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(2)
	}
	os.Exit(runServer(serverCfg{
		addr: *addr, tokensPath: *tokensPath, ledgerPath: *ledgerPath,
		catalogPath: *catalogPath, catalogKeyPath: *catalogKeyPath,
		releaseDir: *releaseDir,
		rate:       *rate, floor: *floor, maxTokens: int64(*maxTokens), maxTokS: *maxTokS,
		linkBase: *linkBase, auth: *auth, memberKeysPath: *memberKeysPath,
		tlsCert: *tlsCert, tlsKeyPath: *tlsKeyPath,
		backupDir: *backupDir, backupInterval: *backupInterval, backupKeep: *backupKeep,
		assuranceFloor: *assuranceFloor,
		challengesPath: *challengesPath, challengeInterval: *challengeInterval, challengeRotate: *challengeRotate,
	}))
}

// validateBootFlags refuses the boot misconfigurations no flag
// combination can mean: the billing gates (validateBillingFlags),
// the stores a mode needs, and the pairs a feature needs — a catalog
// without its key, a TLS listener without its key, and a release dir
// without the guild key that must have signed what it serves. The
// key alone (no catalog) is valid: the release channel and the
// challenge sets need it too. A probe file without its key is
// refused the same way, and a challenge cadence must be positive.
func validateBootFlags(tokensPath string, auth bool, memberKeysPath, catalogPath, catalogKeyPath, releaseDir, tlsCert, tlsKeyPath string,
	floor, rate, maxTokens int64, maxTokS float64, backupDir string, backupInterval time.Duration, backupKeep int, assuranceFloor string,
	challengesPath string, challengeInterval, challengeRotate time.Duration) error {
	if err := validateBillingFlags(floor, rate, maxTokens, maxTokS); err != nil {
		return err
	}
	if protocol.AssuranceRank(assuranceFloor) < 0 {
		return fmt.Errorf("-assurance-floor is %q — one of declared, challenge-verified, hash-verified (the rungs §3's models[].assurance carries)", assuranceFloor)
	}
	if tokensPath == "" {
		return fmt.Errorf("-tokens is required (phase-0 manual minting or linking target, PROTOCOL.md §2)")
	}
	if auth && memberKeysPath == "" {
		return fmt.Errorf("-auth is on but -member-keys names no store — mint a key ('guildhall key issue --member <name>') or pass -auth=false for the dev loop")
	}
	if catalogPath != "" && catalogKeyPath == "" {
		return fmt.Errorf("-catalog needs -catalog-key (the founder curates the file, the key signs it)")
	}
	if (tlsCert == "") != (tlsKeyPath == "") {
		return fmt.Errorf("-tls-cert and -tls-key name the pair (the chain the listener serves, the key that unlocks it) — give both or neither")
	}
	if releaseDir != "" && catalogKeyPath == "" {
		return fmt.Errorf("-release-dir needs -catalog-key — the same guild key that signs the catalog must have signed the release set (one guild key, one trust root)")
	}
	if err := validateChallengeFlags(challengesPath, catalogKeyPath, challengeInterval, challengeRotate); err != nil {
		return err
	}
	if err := validateBackupFlags(backupDir, backupInterval, backupKeep); err != nil {
		return err
	}
	return nil
}

// validateChallengeFlags refuses the probe file's boot
// misconfigurations (#90): a file without its signing key, and a
// named file with a non-positive cadence.
func validateChallengeFlags(challengesPath, catalogKeyPath string, challengeInterval, challengeRotate time.Duration) error {
	if challengesPath == "" {
		return nil
	}
	if catalogKeyPath == "" {
		return fmt.Errorf("-challenges needs -catalog-key — the same guild key that signs the catalog signs every challenge set (#90)")
	}
	if challengeInterval <= 0 {
		return fmt.Errorf("-challenge-interval is %s; a spot-check cadence must be positive", challengeInterval)
	}
	if challengeRotate <= 0 {
		return fmt.Errorf("-challenge-rotate is %s; a rotation cadence must be positive", challengeRotate)
	}
	return nil
}

// validateBackupFlags refuses the snapshot cadence's boot
// misconfigurations (#56): a non-positive or sub-minute interval,
// and a retention that would delete the only copy.
func validateBackupFlags(backupDir string, backupInterval time.Duration, backupKeep int) error {
	if backupDir == "" {
		return nil
	}
	if backupInterval <= 0 {
		return fmt.Errorf("-backup-interval is %s; a snapshot cadence must be positive", backupInterval)
	}
	if backupInterval < time.Minute {
		return fmt.Errorf("-backup-interval is %s; the floor is one minute — anything smaller is a snapshot storm", backupInterval)
	}
	if backupKeep < 1 {
		return fmt.Errorf("-backup-keep is %d; retention never deletes the only copy, so at least one snapshot is kept", backupKeep)
	}
	return nil
}

// serverCfg is the resolved command line — the values runServer
// boots from. main validates them; runServer consumes them.
type serverCfg struct {
	addr              string
	tokensPath        string
	ledgerPath        string
	catalogPath       string
	catalogKeyPath    string
	releaseDir        string
	linkBase          string
	auth              bool
	memberKeysPath    string
	tlsCert           string
	tlsKeyPath        string
	rate              int64
	floor             int64
	maxTokens         int64
	maxTokS           float64
	assuranceFloor    string
	backupDir         string
	backupInterval    time.Duration
	backupKeep        int
	challengesPath    string
	challengeInterval time.Duration
	challengeRotate   time.Duration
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
	// The member-key store (#53): opened when auth is on — an authed
	// guildhall without its keys file is a boot failure, not an
	// open door. The file lives beside the tokens file by the same
	// rule: two credential kinds, two stores, no cross-use.
	var keys *memberkey.File
	if cfg.auth {
		keys, err = memberkey.OpenFile(cfg.memberKeysPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
			return 1
		}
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
	// The challenge store (#90): loaded and validated at boot — a
	// bad probe file or a wrong key fails here, before any set could
	// be dispatched. Open before the hub so the hub can hold the
	// result callback; the scheduler starts after the listener.
	chal, err := openChallenges(cfg, log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return 1
	}
	sched := challengeSchedulerOf(chal, challengeProfilesOf(cat), cfg, log)
	base := linkBaseURL(cfg.addr, cfg.linkBase, cfg.tlsCert != "")
	h := hub.New(hub.Config{Store: store, LinkBaseURL: base, Log: log, Catalog: catalogOf(cat), OnChallenge: challengeCallbackOf(sched)})
	sched.Attach(h)

	// Bind before logging: "listening" must be a fact, not a hope —
	// a busy port must fail the startup log with its error, not
	// print a line the lane scripts then grep for.
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: listen %s: %v\n", cfg.addr, err)
		return 1
	}

	// The backup dir (issue #56) is proven at boot, before the
	// ledger opens: created (0700 — the snapshots are money) and
	// probed writable. A typo'd or unwritable path fails the boot,
	// not the nightly snapshot months later.
	if cfg.backupDir != "" {
		if err := ensureBackupDir(cfg.backupDir); err != nil {
			fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
			return 1
		}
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
	billing.Catalog = relayCatalogOf(cat)
	r := relay.New(relay.Config{Hub: h, Ledger: led, Identity: store, Log: log,
		Billing: billing, Identify: identifyOf(keys, led, log),
		AssuranceFloor: cfg.assuranceFloor, Challenges: challengeVerdictsOf(sched)})
	warnFreeGuildhall(cfg.auth, led)

	// The release channel (#54): opened after the catalog — the same
	// guild key verifies both — and before the listener mounts its
	// routes. Open verifies the whole set (signature, hashes, the
	// staged public half); a set that cannot prove itself refuses the
	// boot, exactly like a bad catalog file does.
	rel, err := openRelease(cfg, log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return 1
	}

	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("POST /link/{code}/approve", h.LinkApproveHandler())
	mux.Handle("/v1/chat/completions", r.Handler())
	mux.Handle("/v1/models", r.ModelsHandler())
	// The account surface (#55): the ledger's read skins. The page
	// is mounted only when a key store exists — no keys, no skin for
	// member keys; the status route stands on the node tokens (#20)
	// and answers a ledgerless guildhall with its own 503.
	mountAccountSurface(mux, keys, store, led, h, cfg.floor)
	mountReleaseChannel(mux, rel, base, log)
	srv := &http.Server{Handler: mux}
	errCh := serveHTTP(srv, ln, cfg, keys, base, rel)

	// The catalog watch (§4's on-change half): the founder's edit
	// to the catalog file reloads, re-signs, and republishes to
	// every connected node — no restart. The context ends in
	// shutdown, before the hub closes the sessions it would
	// publish to. The challenge scheduler (#90) stops the same way:
	// its dispatches die with the sessions they would target.
	watchCancel := startCatalogWatch(cat, h)
	challengeCancel := startChallenges(sched)
	backupCancel, backupDone := startBackupLoop(led, cfg, log)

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

	shutdown(watchCancel, challengeCancel, backupCancel, backupDone, srv, h, led)
	if serveErr != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", serveErr)
		return 1
	}
	return 0
}

// mountReleaseChannel registers #54's stable URLs on the
// guildhall's mux: the installer at /beadle.sh — stamped with the
// hall's own base, so the piped install needs no argument — and the
// verified set under /release/. rel nil (no -release-dir) registers
// nothing: the channel's absence is the valid dev shape. A base that
// fails the stamp guard is never injected: the operator hears a boot
// warning, and the served script demands an explicit URL instead.
func mountReleaseChannel(mux *http.ServeMux, rel *release.Channel, base string, log *slog.Logger) {
	if rel == nil {
		return
	}
	origin := base
	if !release.SafeOrigin(origin) {
		log.Warn("release channel: the base URL is not stampable — /beadle.sh will demand an explicit URL",
			"base", origin)
		origin = ""
	}
	mux.Handle("/release/{file}", rel.Handler())
	mux.Handle("/beadle.sh", rel.InstallerHandler(origin))
}

// mountAccountSurface registers #55's routes on the guildhall's
// mux: the member-key page at GET /account and the node-token JSON
// the beadle's status CLI reads at GET /account/status. keys nil
// (the dev loop's -auth=false) mounts the status route alone — no
// key store, no skin for member keys.
func mountAccountSurface(mux *http.ServeMux, keys *memberkey.File, nodes identity.Store, led *ledger.Store, h *hub.Hub, floorDefault int64) {
	acct := &account.Surface{Keys: keys, Nodes: nodes, Ledger: led, Hub: h, FloorDefault: floorDefault}
	if keys != nil {
		mux.Handle("GET /account", acct.PageHandler())
	}
	mux.Handle("GET /account/status", acct.StatusHandler())
}

// relayCatalogOf wraps a *catalog.Service as the relay's Catalog
// without the nil-interface trap (catalogOf's hub-side twin): a nil
// pointer in a non-nil interface would have the relay pricing
// against a dead service.
func relayCatalogOf(cat *catalog.Service) relay.Catalog {
	if cat == nil {
		return nil
	}
	return cat
}

// openRelease opens the release channel (#54) when -release-dir
// names one, and returns nil,nil when it does not — a guildhall
// without a release dir serves no /beadle.sh and no /release/, and
// that is the valid shape for a dev or memberless deployment. The
// key is the catalog key: the same guild key that signs the catalog
// must have signed the release set, so a mismatched or missing key
// fails the boot here, before the channel could serve a byte.
func openRelease(cfg serverCfg, log *slog.Logger) (*release.Channel, error) {
	if cfg.releaseDir == "" {
		return nil, nil
	}
	ch, err := release.Open(release.Config{Dir: cfg.releaseDir, KeyPath: cfg.catalogKeyPath})
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "guildhall: release channel open: %s (serving /beadle.sh and /release/<file>; the set is verified against the guild key at boot)\n", cfg.releaseDir)
	return ch, nil
}

// releaseNote is the boot line's release-channel segment: the
// installer's URL when the channel is open, nothing when not.
func releaseNote(rel *release.Channel) string {
	if rel == nil {
		return ""
	}
	return "; release channel at GET /beadle.sh and /release/<file>"
}

// accountNote is the boot line's account-surface segment: the
// routes that are actually mounted, named. With a key store both
// routes serve; without one the page is not mounted and is not
// claimed — "listening" is a fact, not a hope.
func accountNote(keys *memberkey.File) string {
	if keys != nil {
		return "; account page at GET /account (member key), CLI numbers at GET /account/status (node token)"
	}
	return "; CLI numbers at GET /account/status (node token)"
}

// warnFreeGuildhall says the one line an authed ledgerless guildhall
// needs heard (#53 review): the surface is gated but the service is
// free — every request authenticates and meters nothing. The ledger
// is optional by design (the free guild is a valid shape), so this
// is a warning at boot, not a refusal.
func warnFreeGuildhall(auth bool, led *ledger.Store) {
	if auth && led == nil {
		fmt.Fprintln(os.Stderr, "guildhall: auth is on but -ledger names no store — requests authenticate yet meter and bill nothing (every request is free); pass -ledger to bill")
	}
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
// listener the guildhall serves. A bare ":8080" addr names no host
// — the loopback keeps the human-facing URL usable without
// -link-base (review nit). The scheme follows the listener: a
// guildhall serving TLS advertises https links (link.pending rides
// the same URL, so the scheme must be the one a browser can open).
func linkBaseURL(addr, base string, tlsOn bool) string {
	if base != "" {
		return base
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	scheme := "http"
	if tlsOn {
		scheme = "https"
	}
	return scheme + "://" + addr
}

// identifyOf builds the relay's Identify seam (#53): the member-key
// store's word on the presented Bearer key, plus the ledger member
// it names — a first request from a fresh key EnsureMembers the
// account before any row or entry can carry the name. When the
// ensure fails (a broken store), the member keeps full service and
// nothing bills: the floor gate reads an absent balance, the row
// and the entry die on the members foreign key, and the error logs
// a request leaves behind are the loudness — the post never refuses
// (#34's rule). The stricter road, a 503 on ensure failure, stays
// out: it would let a ledger outage take the guild's whole surface
// down. keys nil (the dev loop's -auth=false) returns nil:
// relay.New's default answers ("dev", true), and the seam stays as
// #17 and #33 built it.
func identifyOf(keys *memberkey.File, led *ledger.Store, log *slog.Logger) func(*http.Request) (string, bool) {
	if keys == nil {
		return nil
	}
	return func(req *http.Request) (string, bool) {
		tok, ok := memberkey.Bearer(req)
		if !ok {
			return "", false
		}
		member, ok := keys.Lookup(tok)
		if !ok {
			return "", false
		}
		if led != nil {
			// Loud, not fatal: the metering insert and the floor
			// gate surface a broken store at their own seams; the
			// request still gets its member name.
			if err := led.EnsureMember(member); err != nil {
				log.Error("ledger member not ensured", "member", member, "err", err)
			}
		}
		return member, true
	}
}

// serveHTTP announces the listener (the boot line is the lane
// scripts' sync point, so it prints only after net.Listen bound —
// "listening" is a fact, not a hope) and serves until the server
// stops. The returned channel carries Serve's outcome: a listener
// that fails mid-run funnels through shutdown like a signal does.
func serveHTTP(srv *http.Server, ln net.Listener, cfg serverCfg, keys *memberkey.File, base string, rel *release.Channel) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		scheme, ws := "http", " (ws)"
		authMode := "off (-auth=false, dev loop)"
		if cfg.tlsCert != "" {
			scheme, ws = "https", " (wss)"
		}
		if keys != nil {
			authMode = "member keys: " + cfg.memberKeysPath
		}
		fmt.Fprintf(os.Stderr, "guildhall %s listening on %s: /node%s, /v1/chat/completions and /v1/models (%s) (tokens: %s, auth: %s); link approvals at POST %s/link/<code>/approve%s%s\n",
			version, ln.Addr(), ws, scheme, cfg.tokensPath, authMode, base, releaseNote(rel), accountNote(keys))
		if cfg.tlsCert != "" {
			errCh <- srv.ServeTLS(ln, cfg.tlsCert, cfg.tlsKeyPath)
			return
		}
		errCh <- srv.Serve(ln)
	}()
	return errCh
}

// startBackupLoop runs issue #56's nightly snapshot: VACUUM INTO a
// timestamped file in the backup dir, then retention prunes to the
// newest -backup-keep. The loop takes the issue's "one less moving
// part" option: the guildhall snapshots itself, no systemd timer.
// The first snapshot runs immediately — a guildhall that has been
// up for a minute has a backup for that minute — and the interval
// ticks after. A failed snapshot or prune is logged, never fatal:
// a backup problem must not take the serving guildhall down, and
// the previous snapshots stand. The returned cancel ends the loop
// and the done channel closes when it has fully stopped (an
// in-flight snapshot included) — shutdown cancels, then joins, so
// the ledger never closes under a live snapshot.
func startBackupLoop(led *ledger.Store, cfg serverCfg, log *slog.Logger) (context.CancelFunc, <-chan struct{}) {
	if cfg.backupDir == "" {
		return func() {}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		snapshot := func() {
			path, err := led.Snapshot(cfg.backupDir)
			if err != nil {
				log.Error("ledger snapshot failed; the previous snapshots stand", "err", err)
				return
			}
			log.Info("ledger snapshot written", "path", path)
			if err := ledger.PruneSnapshots(cfg.backupDir, cfg.backupKeep); err != nil {
				log.Error("ledger snapshot prune failed", "dir", cfg.backupDir, "keep", cfg.backupKeep, "err", err)
			}
		}
		snapshot()
		ticker := time.NewTicker(cfg.backupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				snapshot()
			}
		}
	}()
	return cancel, done
}

// ensureBackupDir creates the backup dir when missing (0700 — the
// snapshots are money) and proves it writable with a probe file,
// removed again. A dir that passes boot is one the nightly loop can
// write.
func ensureBackupDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("backup dir %s: %w", dir, err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("backup dir %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("backup dir %s is not a directory", dir)
	}
	probe, err := os.CreateTemp(dir, ".backup-probe-*")
	if err != nil {
		return fmt.Errorf("backup dir %s is not writable: %w", dir, err)
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("backup dir %s is not writable: %w", dir, err)
	}
	os.Remove(name)
	return nil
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

// shutdown brings the server down in order: the catalog watch and
// the challenge scheduler stop first (nothing left to publish or
// dispatch), the backup loop is cancelled and joined next (an
// in-flight snapshot finishes, or the join gives up after 5s — past
// that cap, the ledger's close itself waits out a still-running
// VACUUM, which is what actually keeps the ledger from closing under
// a live snapshot), the HTTP server stops taking requests, the
// nodes are disconnected (their in-flight jobs fail client-side,
// §1.4), and the ledger store closes cleanly.
// Every exit path after the store opens funnels through here —
// os.Exit skips defers, so the error path calls this before
// exiting, not a deferred close. Boot failures before this point
// have nothing to shut down: openLedger closes its own store.
func shutdown(watchCancel, challengeCancel, backupCancel func(), backupDone <-chan struct{}, srv *http.Server, h *hub.Hub, led *ledger.Store) {
	watchCancel()
	challengeCancel()
	backupCancel()
	if backupDone != nil {
		select {
		case <-backupDone:
		case <-time.After(5 * time.Second):
			fmt.Fprintf(os.Stderr, "guildhall: shutdown: the backup loop did not stop in 5s; continuing\n")
		}
	}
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

// runKey implements "guildhall key issue" and "guildhall key
// revoke": the operator's member-key surface (#53), a local file
// operation against the keys file — never the running server. The
// server only reads the file, and every lookup re-reads it, so a
// mint or revocation here takes effect at the next request with no
// restart and no race.
func runKey(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: guildhall key issue --member <name> [--keys keys.json]\n       guildhall key revoke <key> [--keys keys.json]")
		return 2
	}
	switch args[0] {
	case "issue":
		return runKeyIssue(args[1:])
	case "revoke":
		return runKeyRevoke(args[1:])
	default:
		fmt.Fprintln(os.Stderr, "usage: guildhall key issue --member <name> [--keys keys.json]\n       guildhall key revoke <key> [--keys keys.json]")
		return 2
	}
}

// runKeyIssue mints one member key and prints it to stdout — the
// only time the plaintext exists outside the member's client
// config; the keys file holds its hash alone.
func runKeyIssue(args []string) int {
	fs := flag.NewFlagSet("guildhall key issue", flag.ContinueOnError)
	member := fs.String("member", "", "member name to bind the key to (required)")
	keys := fs.String("keys", "dev/keys.json", "path to the member-keys file (0600, created when missing)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall key issue --member <name> [--keys keys.json]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *member == "" {
		fs.Usage()
		return 2
	}
	store, err := memberkey.CreateFile(*keys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: key issue: %v\n", err)
		return 1
	}
	key, err := store.Issue(*member)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: key issue: %v\n", err)
		return 1
	}
	// The resolved path rides the message: a mint from the wrong
	// directory creates a store the running server is not reading,
	// and every request 401s with no hint why — unless the operator
	// can see which file holds the hash (review finding).
	path, _ := filepath.Abs(*keys)
	fmt.Fprintf(os.Stderr, "guildhall: key issued for %s in %s — printed once, never stored; the file holds only its hash\n", *member, path)
	fmt.Println(key)
	return 0
}

// runKeyRevoke deletes one key by its plaintext: the same string
// the issue printed. The next request carrying it gets 401 — the
// store keeps no cache, so the revocation cannot go stale.
func runKeyRevoke(args []string) int {
	fs := flag.NewFlagSet("guildhall key revoke", flag.ContinueOnError)
	keys := fs.String("keys", "dev/keys.json", "path to the member-keys file")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall key revoke <key> [--keys keys.json]")
		fs.PrintDefaults()
	}
	// The key is positional and reads naturally first ("key revoke
	// mk_…"), but Go's flag parsing stops at the first positional —
	// pull it out before parsing, as runLink does.
	rest := args
	var key string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		key, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if key == "" && fs.NArg() == 1 {
		key = fs.Arg(0)
	}
	if key == "" {
		fs.Usage()
		return 2
	}
	store, err := memberkey.OpenFile(*keys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: key revoke: %v\n", err)
		return 1
	}
	if err := store.Revoke(key); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: key revoke: %v\n", err)
		return 1
	}
	path, _ := filepath.Abs(*keys)
	fmt.Fprintf(os.Stderr, "guildhall: revoked one key from %s\n", path)
	fmt.Println("revoked — the key stops answering at the next request")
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
	scheme := fs.String("scheme", "http", "the guildhall's scheme (https when it serves TLS)")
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
	endpoint := fmt.Sprintf("%s://%s/link/%s/approve", *scheme, *addr, code)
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
