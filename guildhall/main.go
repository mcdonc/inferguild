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
// tokens file. #158 retires the capability approval surface
// (POST /link/{code}/approve): approval is the member key's act
// through the member API.
// The ledger's store landed with #32 — SQLite via modernc.org/sqlite
// (pure Go, no cgo): members, floors, and the append-only double-entry
// journal, opened at boot when --ledger names a path — and #33's
// metering rows flow into it from the relay. The Book of Rates landed
// with #42: the founder-curated catalog file (--catalog) signed with
// the guild's ed25519 key (--catalog-key, "guildhall catalog keygen"
// mints one) and published to nodes as §4's catalog.update — full
// snapshot on connect, republished on change — with the relay's
// prices and plausibility bands flowing from the manifest entries.
// #45 opens the Book of Rates to clients: GET /v1/models lists the
// served set (#179) — the catalog entries live nodes are
// advertising right now, with labels leaking live state (nodes
// hot, queue depth), rank, and the price at groat face value in
// x-guild fields. #53 closes the loop the other side: the OpenAI
// surface authenticates Bearer member keys (a separate keys file,
// hashes only on disk, minted and revoked by the operator CLI
// "guildhall key"), the /node dial keeps its node tokens (#20), and
// --tls-cert/--tls-key serve https/wss from one listener.
// #54 makes the guildhall the release channel: --release-dir names a
// staged bundle set (guild tarballs per platform, engine bundles per
// backend, SHA256SUMS) that is verified whole at boot — checksum
// coverage, no signature; the set's provenance lives in its source
// (a Nix closure or the operator's staging) — and served at stable
// URLs (/release/<file> and /release/manifest.json), with the
// guild.sh installer served at /guild.sh carrying the hall's own
// URL. #90 adds the challenge
// rung's guildhall half (PROTOCOL.md §9): --challenges names the
// founder-curated probe file, the scheduler dispatches signed,
// rotating sets to the nodes and judges the answers, and the relay
// routes a model above its ad's declared word only while its node's
// current challenge passes. #115 gives the hall its public front:
// the front door at GET /{$} (the guild's name from --guild-name, the
// house rules, the three pointers, the catalog's live pulse),
// mounting under the link base's path prefix too. The confirm page
// (GET /link/{code}, #116) is #158's retraction. The
// daemon's verify-before-load is a later subissue. #133 moves the
// OpenAI surface off the member key: apps authenticate with labeled,
// individually revocable serving tokens — members mint them through
// the member API, and the founder revokes by name through the same
// API (`guild token revoke <member> <label>`, #186) — and the key keeps
// the member acts — links, address, tokens, the tab — through the
// member API (#157). #191 moves the founder's operator acts off the
// guildhall's own CLI and onto the member key: the catalog queue
// verbs and the founder's token mint and revoke answer the founder
// gate (the --founder name or the founding-cohort mark), the
// invitation verbs are the members' own in the `guild` command, and
// what stays here is the bootstrap root — `catalog keygen`, the
// first member key, offline repair — and `member elevate/list`, the
// ledger acts that define the privilege set from outside it.
// #158 retires the member browser surfaces: the
// confirm page, its capability approve route, and the account page
// come out; the CLI is the only member act and the hall keeps no
// authenticated HTML. See issue #1, the phase-0 checklist.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mcdonc/inferguild/internal/account"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/halladdr"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberkey"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/release"
	"github.com/mcdonc/inferguild/internal/servingtoken"
	"github.com/mcdonc/inferguild/internal/usage"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

// subcommandExit dispatches the CLI subcommands — the one-shot
// clients and local operators that run instead of becoming the
// server. ran false means no subcommand matched and main parses
// flags as the daemon. A bare first word that is not a subcommand
// is a refused unknown (#189): the daemon takes flags only, so a
// word that is neither flag nor subcommand is a typo or a
// nonexistent command, and the refusal names the set — the
// alternative was a silent fall-through to the daemon that ended
// in the confusing "--tokens is required" boot gate. Each
// branch's story lives with its runner:
// catalog (keygen local, the signing key's mint), key (#53, the
// bootstrap and repair mint), member (#117's elevation, kept
// local by #191's decision — the act that defines the privilege
// set stays outside the privilege set's API). The founder's queue
// verbs, the invitation client, and the founder's token mint and
// revoke moved to the `guild` command's scopes (#191): their
// authority is the founder's member key over the hall's HTTP
// surface, not this machine's disk. Link approval is not here
// either: it is the member key's act, driven by the `guild` CLI
// against the member API (#157, #158).
func subcommandExit() (code int, ran bool) {
	if len(os.Args) <= 1 {
		return 0, false
	}
	switch os.Args[1] {
	case "catalog":
		return runCatalog(os.Args[2:]), true
	case "key":
		return runKey(os.Args[2:]), true
	case "member":
		return runMember(os.Args[2:]), true
	}
	if !strings.HasPrefix(os.Args[1], "-") {
		fmt.Fprintf(os.Stderr,
			"guildhall: unknown subcommand %q — the subcommands are "+
				"catalog, key, member; 'guildhall --help' lists them\n",
			os.Args[1])
		return 2, true
	}
	return 0, false
}

func main() {
	if code, ran := subcommandExit(); ran {
		os.Exit(code)
	}

	addr := flag.String("addr", halladdr.Listen(), "listen address")
	tokensPath := flag.String(
		"tokens",
		"",
		"path to the tokens file (JSON: node_id → token or {token, member}; "+
			"link.granted mints into it — 0600)",
	)
	auth := flag.Bool(
		"auth",
		true,
		"auth on the OpenAI surface (Bearer serving tokens from --api-tokens; a "+
			"request without a valid token — a member key included — gets 401). "+
			"The dev loop passes --auth=false explicitly — auth is the default, "+
			"not the silent mode",
	)
	memberKeysPath := flag.String(
		"member-keys",
		"",
		"path to the member-keys file (JSON of key-hash → {member, issued}, 0600 "+
			"— hashes only, never the keys; mint with 'guildhall key issue --member "+
			"<name>')",
	)
	apiTokensPath := flag.String(
		"api-tokens",
		"",
		"path to the serving-tokens file (JSON of token-hash → {member, label, "+
			"issued}, 0600 — hashes only, never the tokens): the OpenAI surface's "+
			"credential, one labeled token per app; the member mints with "+
			"'guild token issue --label <app>', the founder mints for a member "+
			"with 'guild token issue --member <name> --label <app>' and revokes "+
			"with 'guild token revoke <member> <label>'",
	)
	tlsCert := flag.String(
		"tls-cert",
		"",
		"path to the TLS certificate chain (PEM) — with --tls-key, one listener "+
			"serves https/wss; operator-provided certs (ACME stays out: a fronting "+
			"proxy is the other road)",
	)
	tlsKeyPath := flag.String(
		"tls-key",
		"",
		"path to the TLS private key (PEM)",
	)
	ledgerPath := flag.String(
		"ledger",
		"",
		"path to the ledger store (SQLite: members, floors, the append-only "+
			"journal; the dev member is seeded at boot; the relay writes metering "+
			"rows (#33), spend entries (#34), and plausibility verdicts (#36))",
	)
	backupDir := flag.String(
		"backup-dir",
		"",
		"directory for nightly ledger snapshots (VACUUM INTO — a consistent copy "+
			"even under live writes; the guildhall snapshots itself, one less moving "+
			"part; empty: no backups)",
	)
	backupInterval := flag.Duration(
		"backup-interval",
		24*time.Hour,
		"time between ledger snapshots when --backup-dir is set (the nightly "+
			"cadence; the first snapshot runs at boot)",
	)
	backupKeep := flag.Int(
		"backup-keep",
		14,
		"snapshots kept in --backup-dir; older ones are pruned after each "+
			"snapshot (the newest always survives — retention never deletes the only "+
			"copy)",
	)
	catalogPath := flag.String(
		"catalog",
		"",
		"path to the founder-curated catalog file (JSON: version + model "+
			"manifests, PROTOCOL.md §4; loaded, signed, and published to nodes as "+
			"catalog.update — a model with a manifest entry is priced and banded by it)",
	)
	catalogKeyPath := flag.String(
		"catalog-key",
		"",
		"path to the guild's ed25519 signing key (PKCS#8 PEM, owner-only 0600; "+
			"signs the catalog — mint one with 'guildhall catalog keygen')",
	)
	releaseDir := flag.String(
		"release-dir",
		"",
		"path to the staged release dir (guild tarballs per platform, "+
			"SHA256SUMS, the pinned public key, guild.version; enables the "+
			"release channel: /guild.sh and /release/<file> at stable URLs). "+
			"Integrity is checksum coverage at boot — the set's provenance "+
			"lives in wherever it came from (a Nix closure, or your staging)",
	)
	rate := flag.Int64(
		"rate",
		1,
		"groats per 1,000 tokens — the default rate for every model (0: the "+
			"guild is free, rows but no entries; per-model rates arrive with the "+
			"Book of Rates)",
	)
	floor := flag.Int64(
		"floor",
		-100,
		"groats — the floor for members without a floors row: the assembly's "+
			"number, curated by the founder in phase 0; ≤ 0",
	)
	maxTokens := flag.Int(
		"max-tokens",
		2048,
		"worst-case tokens a request that omits max_tokens is priced at in the "+
			"floor check",
	)
	assuranceFloor := flag.String(
		"assurance-floor",
		"declared",
		"the moot's dispatch floor (#84): the assurance rung — declared, "+
			"challenge-verified, hash-verified — a node's advertised model must meet "+
			"before the relay sends it a job; declared routes every rung the ads "+
			"carry, and a requester may tighten it per request with the "+
			"X-Guild-Assurance-Min header, never loosen it",
	)
	challengesPath := flag.String(
		"challenges",
		"",
		"path to the challenge probe file (#90, PROTOCOL.md §9: JSON — per model,"+
			" the pool of probe variants the signed sets are built from; the "+
			"scheduler dispatches them, judges the answers, and mints the "+
			"challenge-verified rung) — needs --catalog-key, the same guild key that "+
			"signs every set",
	)
	challengeInterval := flag.Duration(
		"challenge-interval",
		time.Hour,
		"spot-check cadence (#90): how long one challenge answer keeps a "+
			"node+model fresh, and the scheduler's tick — a node that never answers "+
			"hears its set again at every tick; the first tick runs at boot",
	)
	challengeRotate := flag.Duration(
		"challenge-rotate",
		24*time.Hour,
		"how often the live challenge set id rotates (#90): a fresh id re-signs "+
			"the set, lapses every verdict earned under the old one, and the nodes "+
			"earn the rung again",
	)
	maxTokS := flag.Float64(
		"max-tok-s",
		1e6,
		"tokens per second — the plausibility ceiling for models without a "+
			"catalog entry: a measured delivery rate above it voids the job's credit "+
			"(0: unjudged). The default is the test tier, generous enough that the "+
			"mock engine's instant replies pass; a model with a manifest entry is "+
			"banded at its performance-class tier instead",
	)
	linkBase := flag.String(
		"link-base",
		"",
		"the hall's public base URL (default: http://<addr>) — the origin the "+
			"front door stamps into the installer one-liner; a reverse-proxy path "+
			"prefix here (https://host/guildhall) mounts the public pages under "+
			"it too; the proxy must still forward the hall's own routes (/node, "+
			"/v1, /guild.sh, /release)",
	)
	name := flag.String(
		"guild-name",
		"inferguild",
		"the guild's name — the front door's headline (#115); each deployment "+
			"is an inferguild of its own, so the founder names theirs",
	)
	showVersion := flag.Bool("version", false, "print name and version, exit 0")
	// The invitation flags (#117): the four limits, the founder's
	// name, and the mail relay. Declared and resolved in one place
	// (addInviteFlags); main validates and hands them to the
	// server unchanged.
	inv := addInviteFlags()
	// The founder-notice flags (#121): the inbox that turns the
	// doorbell on, and its From override.
	ntfy := addNotifyFlags()
	// The absence doorbell's flags (#122): the two quiet holds and
	// the tick. They ride the notify transport — no inbox, no
	// doorbell.
	absc := addAbsenceFlags()
	// The summary carries the subcommand section (#189): see
	// daemonUsage in cli.go.
	usage.SetCommandLine(daemonUsage)
	flag.Parse()

	if *showVersion {
		fmt.Println("guildhall", version)
		return
	}
	if err := validateBootFlags(
		*tokensPath, *auth, *memberKeysPath, *apiTokensPath, *catalogPath,
		*catalogKeyPath, *releaseDir, *tlsCert, *tlsKeyPath,
		*floor, *rate, int64(*maxTokens), *maxTokS, *backupDir,
		*backupInterval, *backupKeep, *assuranceFloor,
		*challengesPath, *challengeInterval, *challengeRotate,
	); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(2)
	}
	if err := inv.validate(); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(2)
	}
	if err := ntfy.validate(); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(2)
	}
	if err := absc.validate(); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		os.Exit(2)
	}
	os.Exit(runServer(serverCfg{
		addr: *addr, tokensPath: *tokensPath, ledgerPath: *ledgerPath,
		catalogPath: *catalogPath, catalogKeyPath: *catalogKeyPath,
		releaseDir: *releaseDir,
		rate:       *rate, floor: *floor,
		maxTokens: int64(*maxTokens), maxTokS: *maxTokS,
		linkBase: *linkBase, auth: *auth,
		memberKeysPath: *memberKeysPath, apiTokensPath: *apiTokensPath,
		guildName: *name,
		tlsCert:   *tlsCert, tlsKeyPath: *tlsKeyPath,
		backupDir: *backupDir, backupInterval: *backupInterval,
		backupKeep:     *backupKeep,
		assuranceFloor: *assuranceFloor,
		challengesPath: *challengesPath, challengeInterval: *challengeInterval,
		challengeRotate: *challengeRotate,
		inv:             *inv,
		notify:          *ntfy,
		absence:         *absc,
	}))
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
	apiTokensPath     string
	tlsCert           string
	tlsKeyPath        string
	rate              int64
	floor             int64
	maxTokens         int64
	maxTokS           float64
	assuranceFloor    string
	guildName         string
	backupDir         string
	backupInterval    time.Duration
	backupKeep        int
	challengesPath    string
	challengeInterval time.Duration
	challengeRotate   time.Duration
	inv               inviteCfg
	notify            notifyCfg
	absence           absenceCfg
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
	// The member-key store (#53) and the serving-token store (#133),
	// both opened when auth is on — see openAuthStores.
	keys, toks, code := openAuthStores(cfg)
	if code != 0 {
		return code
	}
	// The founder-curated files open before the hub and relay so
	// both can hold them: the catalog (issue #42) loaded, signed,
	// and validated, the challenge store (#90) loaded and judged —
	// a bad file or a loose key mode fails here, before any node
	// trusts what this guildhall would publish or dispatch.
	cat, chal, err := openCuratedStores(cfg, log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return 1
	}
	sched := challengeSchedulerOf(chal, challengeProfilesOf(cat), cfg, log)
	base := linkBaseURL(cfg.addr, cfg.linkBase, cfg.tlsCert != "")

	// The ledger store (issue #32) opens before the hub and the
	// relay: the relay writes #33's metering rows, #34's spend
	// entries, and #36's plausibility verdicts through it, and the
	// hub's proposal intake (#119) writes its queue — no request may
	// arrive before the store is ready, and the hub cannot be built
	// before the intake's store exists. The invitation surface
	// (#117) mounts from the same store below.
	led, err := openLedger(cfg.ledgerPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return 1
	}

	// The model-proposal queue (#119): wired when a ledger and a
	// catalog file are both open — the intake stores the daemon's
	// drafts, the operator routes bless or refuse them. The verdict
	// mail (#126) rides the queue's decisions; it reads the same
	// notify flags the doorbell reads, and nil (no inbox) sends
	// nothing.
	vm := verdictMailOf(cfg.notify, cfg.inv.smtpAddr, cfg.guildName, led, log)
	pq := proposalQueueOf(led, cfg.catalogPath, vm, log)
	// The doorbell (#121): built from the notify flags, nil when no
	// inbox is configured — the queue then runs exactly as before.
	fm := founderMailOf(cfg.notify, cfg.inv.smtpAddr, cfg.guildName, log)
	warnDoorbellWithoutQueue(fm, pq, log)
	hubCfg := hub.Config{
		Store:       store,
		Log:         log,
		Catalog:     catalogOf(cat),
		OnChallenge: challengeCallbackOf(sched),
		// The deprecated link.pending url (#158) mints for daemons
		// from before the retraction; see hub.Config.URLBase.
		URLBase: base,
	}
	wireProposalIntake(&hubCfg, pq, store, led, log, fm)
	h := hub.New(hubCfg)
	sched.Attach(h)

	// The absence doorbell (#122): the sweep that rings the owner
	// and the founder when quiet spells cross their holds. Nil (no
	// inbox configured) mounts nothing — the doorbell sends nothing
	// without the notify transport it rides.
	abs := absenceSweeperOf(
		cfg.absence, cfg.notify, cfg.inv.smtpAddr, cfg.guildName,
		h, store, led, cat, log,
	)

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

	// The ledger store (issue #32) opened above, before the hub: the
	// relay's writers (#33, #34, #36) and the proposal intake (#119)
	// all write through it.

	// The invitation surface (#117): mounted when a ledger and a
	// key store are both open — the rows ride the ledger, auth
	// rides the member keys. The confirm page mounts with the
	// ledger alone (a public page, no auth): the attestation behind
	// the mint's mail. The signup page (#120) mounts with the
	// mint: the form beside the rules, the key shown once.
	isurf := inviteWiringOf(cfg, keys, led, base, log)
	inviteLookup := inviteLookupOf(led)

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
		Billing: billing, Identify: identifyOf(keys, toks, led, log),
		AssuranceFloor: cfg.assuranceFloor, Challenges: challengeVerdictsOf(sched)})
	warnFreeGuildhall(cfg.auth, led)

	// The release channel (#54): opened after the catalog and before
	// the listener mounts its routes. Open proves the set coherent —
	// every artifact against its staged checksum, nothing unlisted
	// in the dir; a set that fails refuses the boot, exactly like a
	// bad catalog file does.
	rel, err := openRelease(cfg, log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return 1
	}

	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	prefix := linkMountPrefix(base, log)
	mountFoyerSurface(mux,
		foyerSurfaceOf(h, cat, base, cfg.guildName, rel, inviteLookup,
			signupOf(isurf)),
		prefix)
	mux.Handle("/v1/chat/completions", r.Handler())
	mux.Handle("/v1/models", r.ModelsHandler())
	// The account surface (#55): the ledger's read for the machine
	// the CLI runs on. The member page is retracted (#158) — the
	// member key reads the tab through the member API below — and
	// the status route stands on the node tokens (#20), answering a
	// ledgerless guildhall with its own 503.
	mountAccountSurface(mux, store, led, h, cfg.floor)
	if isurf != nil {
		mountInvitationRoutes(mux, isurf)
	}
	// The member API (#157): the routes the `guild` command drives
	// — redemption, link management, the address re-point, the
	// serving-token mint, the tab. Mounted when a key store is
	// open; each route refuses on the deeper store it needs. The
	// invitation rulebook (#117) feeds the tab's eligibility badges
	// when the invitation surface is up (#158: the page that
	// rendered them is gone; the tab is the member's read).
	msurf := memberWiringOf(
		keys, toks, led, h, cfg.inv.founder, cfg.floor,
		invitesOfOf(isurf), log,
	)
	mountMemberRoutes(mux, msurf)
	mountReleaseChannel(mux, rel, base, log)
	// #191: the queue verbs answer the founder gate — the founder's
	// member key and the founding-cohort mark — not network locality.
	// A nil surface (the dev loop's --auth=false) keeps the routes
	// unauthenticated, the phase-0 posture the lanes run on.
	mountProposalRoutes(mux, pq, founderGateOf(msurf))
	// The catalog read route (#180): the hall's accepted snapshot for
	// `guild catalog list`, mounted beside the queue verbs — the
	// phase-0 posture, the loopback or the proxy is the gate.
	mux.Handle("GET /catalog", catalogHandler(cat))
	srv := &http.Server{Handler: mux}
	errCh := serveHTTP(srv, ln, cfg, keys, rel, prefix, pq != nil)

	// The catalog watch (§4's on-change half): the founder's edit
	// to the catalog file reloads, re-signs, and republishes to
	// every connected node — no restart. The context ends in
	// shutdown, before the hub closes the sessions it would
	// publish to. The challenge scheduler (#90) stops the same way:
	// its dispatches die with the sessions they would target.
	watchCancel := startCatalogWatch(cat, h)
	challengeCancel := startChallenges(sched)
	backupCancel, backupDone := startBackupLoop(led, cfg, log)
	absenceCancel, absenceDone := startAbsenceSweep(abs)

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

	shutdown(
		watchCancel,
		challengeCancel,
		backupCancel,
		absenceCancel,
		backupDone,
		absenceDone,
		srv,
		h,
		led,
	)
	if serveErr != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", serveErr)
		return 1
	}
	return 0
}

// mountReleaseChannel registers #54's stable URLs on the
// guildhall's mux: the installer at /guild.sh — stamped with the
// hall's own base, so the piped install needs no argument — and the
// verified set under /release/. The old names (/guild.sh,
// /guild-recipe) redirect, so an invite mail minted before the
// #157 rename still lands. rel nil (no --release-dir) registers
// nothing: the channel's absence is the valid dev shape. A base
// that fails the stamp guard is never injected: the operator hears
// a boot warning, and the served script demands an explicit URL
// instead.
func mountReleaseChannel(
	mux *http.ServeMux,
	rel *release.Channel,
	base string,
	log *slog.Logger,
) {
	if rel == nil {
		return
	}
	origin := base
	if !release.SafeOrigin(origin) {
		log.Warn(
			"release channel: the base URL is not stampable — /guild.sh will "+
				"demand an explicit URL",
			"base",
			origin,
		)
		origin = ""
	}
	mux.Handle("/release/{file}", rel.Handler())
	mux.Handle("/guild.sh", rel.InstallerHandler(origin))
	// The agent recipe (#148): the canonical intake walkthrough,
	// versioned with the guild this channel serves — the invite
	// mail carries the pointer, never the recipe.
	mux.Handle("/guild-recipe", rel.RecipeHandler())
	// The #157 rename's old names: permanent redirects, so a
	// pre-rename mail link keeps working. These literals are the
	// old names on purpose — the from-path keeps the retired word
	// so old links land on the new artifact.
	mux.Handle("/beadle.sh",
		release.OldRouteHandler("/beadle.sh", "/guild.sh"))
	mux.Handle("/beadle-recipe",
		release.OldRouteHandler("/beadle-recipe", "/guild-recipe"))
}

// mountAccountSurface registers #55's route on the guildhall's
// mux: the node-token JSON the guild status CLI reads at
// GET /account/status. The member page (GET /account) is
// retracted (#158) — the member key's read is the member API's tab,
// GET /account/tab, mounted with the member routes below.
func mountAccountSurface(
	mux *http.ServeMux,
	nodes identity.Store,
	led *ledger.Store,
	h *hub.Hub,
	floorDefault int64,
) {
	acct := &account.Surface{
		Nodes:        nodes,
		Ledger:       led,
		Hub:          h,
		FloorDefault: floorDefault,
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

// openRelease opens the release channel (#54) when --release-dir
// names one, and returns nil,nil when it does not — a guildhall
// without a release dir serves no /guild.sh and no /release/, and
// that is the valid shape for a dev or memberless deployment. Open
// proves the set coherent — every artifact against its staged
// checksum — before a byte is served; a mismatched set fails the
// boot here.
func openRelease(cfg serverCfg, log *slog.Logger) (*release.Channel, error) {
	if cfg.releaseDir == "" {
		return nil, nil
	}
	ch, err := release.Open(release.Config{Dir: cfg.releaseDir})
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(
		os.Stderr,
		"guildhall: release channel open: %s (serving /guild.sh and "+
			"/release/<file>; the set matched its checksums at boot)\n",
		cfg.releaseDir,
	)
	return ch, nil
}

// releaseNote is the boot line's release-channel segment: the
// installer's URL when the channel is open, nothing when not.
func releaseNote(rel *release.Channel) string {
	if rel == nil {
		return ""
	}
	return "; release channel at GET /guild.sh and /release/<file>"
}

// accountNote is the boot line's account-surface segment: the
// status route (the CLI's numbers, node token) and, with a key
// store, the member API (#157) — links, tokens, address, tab, all
// under the member key. Nothing member-facing is claimed that is
// not mounted — "listening" is a fact, not a hope.
func accountNote(keys *memberkey.File) string {
	if keys != nil {
		return "; member API at /links, /tokens, /account/{address,tab} " +
			"(member key), CLI numbers at GET /account/status (node token)"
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
		fmt.Fprintln(
			os.Stderr,
			"guildhall: auth is on but --ledger names no store — requests "+
				"authenticate yet meter and bill nothing (every request is free); pass "+
				"--ledger to bill",
		)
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
	cat, err := catalog.Open(
		catalog.Config{
			Path:    cfg.catalogPath,
			KeyPath: cfg.catalogKeyPath,
			Log:     log,
		},
	)
	if err != nil {
		return nil, err
	}
	v, body, _ := cat.Snapshot()
	fmt.Fprintf(
		os.Stderr,
		"guildhall: catalog open: %s (version %d, %d models; republished to "+
			"nodes on change)\n",
		cfg.catalogPath,
		v,
		len(body.Models),
	)
	return cat, nil
}

// linkBaseURL resolves --link-base: the flag when given, else the
// listener the guildhall serves. A bare ":8093" addr names no host
// — the loopback keeps the human-facing URL usable without
// --link-base (review nit). The scheme follows the listener: a
// guildhall serving TLS advertises https links. The base stamps the
// installer one-liner and derives the public pages' mount prefix —
// and, until the next protocol version, the deprecated url field
// link.pending still mints for daemons from before #158.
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

// identifyOf builds the relay's Identify seam (#53, #133): the
// serving-token store's word on the presented Bearer token, plus the
// ledger member it names — a first request from a fresh member
// EnsureMembers the account before any row or entry can carry the
// name. The prefix routes the credential: a serving token (st_) is
// looked up and its label rides out beside the member; a member key
// (mk_) and everything else refuse — the key is the account root,
// and the OpenAI surface stopped taking it with #133. When the
// ensure fails (a broken store), the member keeps full service and
// nothing bills: the floor gate reads an absent balance, the row
// and the entry die on the members foreign key, and the error logs
// a request leaves behind are the loudness — the post never refuses
// (#34's rule). The stricter road, a 503 on ensure failure, stays
// out: it would let a ledger outage take the guild's whole surface
// down. keys or toks nil (the dev loop's --auth=false) returns nil:
// relay.New's default answers ("dev", "", true), and the seam stays
// as #17 and #33 built it.
func identifyOf(
	keys *memberkey.File,
	toks *servingtoken.File,
	led *ledger.Store,
	log *slog.Logger,
) func(*http.Request) (string, string, bool) {
	if keys == nil || toks == nil {
		return nil
	}
	return func(req *http.Request) (string, string, bool) {
		tok, ok := memberkey.Bearer(req)
		if !ok {
			return "", "", false
		}
		// The prefix is the routing word: st_ is a serving token,
		// anything else — a member key's mk_ above all — is not one,
		// and every refusal is the same refusal (the relay's fixed
		// 401; no oracle).
		if !strings.HasPrefix(tok, servingtoken.Prefix) {
			return "", "", false
		}
		member, label, ok := toks.Lookup(tok)
		if !ok {
			return "", "", false
		}
		if led != nil {
			// Loud, not fatal: the metering insert and the floor
			// gate surface a broken store at their own seams; the
			// request still gets its member name.
			if err := led.EnsureMember(member); err != nil {
				log.Error(
					"ledger member not ensured",
					"member",
					member,
					"err",
					err,
				)
			}
		}
		return member, label, true
	}
}

// serveHTTP announces the listener (the boot line is the lane
// scripts' sync point, so it prints only after net.Listen bound —
// "listening" is a fact, not a hope) and serves until the server
// stops. The returned channel carries Serve's outcome: a listener
// that fails mid-run funnels through shutdown like a signal does.
func serveHTTP(
	srv *http.Server,
	ln net.Listener,
	cfg serverCfg,
	keys *memberkey.File,
	rel *release.Channel,
	prefix string,
	proposals bool,
) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		scheme, ws := "http", " (ws)"
		authMode := "off (--auth=false, dev loop)"
		if cfg.tlsCert != "" {
			scheme, ws = "https", " (wss)"
		}
		if keys != nil {
			authMode = "serving tokens: " + cfg.apiTokensPath +
				", member keys: " + cfg.memberKeysPath
		}
		fmt.Fprintf(
			os.Stderr,
			"guildhall %s listening on %s: /node%s, /v1/chat/completions and "+
				"/v1/models (%s) (tokens: %s, auth: %s)%s%s%s%s%s%s%s\n",
			version,
			ln.Addr(),
			ws,
			scheme,
			cfg.tokensPath,
			authMode,
			releaseNote(rel),
			accountNote(keys),
			inviteNote(cfg.inv, keys != nil && cfg.ledgerPath != ""),
			foyerNote(prefix, keys != nil, rel != nil,
				cfg.ledgerPath != ""),
			proposalNote(proposals),
			notifyNote(cfg.notify, cfg.inv.smtpAddr, proposals),
			absenceNote(cfg.absence, cfg.notify),
		)
		if cfg.tlsCert != "" {
			errCh <- srv.ServeTLS(ln, cfg.tlsCert, cfg.tlsKeyPath)
			return
		}
		errCh <- srv.Serve(ln)
	}()
	return errCh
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
	fmt.Fprintf(
		os.Stderr,
		"guildhall: ledger open: %s (metering rows #33, spend entries #34, "+
			"credit rules #35, plausibility voids #36)\n",
		path,
	)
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
