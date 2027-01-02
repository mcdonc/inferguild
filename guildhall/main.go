// Command guildhall is the guild's server: sign-in, the model
// catalog, request routing, and the ledger (see README and
// DESIGN.md).
//
// What exists today (issues #8, #17, #20): the /node WebSocket
// endpoint — hello/welcome session setup, the node registry, and
// liveness — the OpenAI-facing chat endpoint POST /v1/chat/completions,
// the relay that dispatches jobs to nodes and streams their answers
// back as SSE — and node identity: the member API's POST /nodes
// mints and binds (#242, replacing the §2 device flow), the node
// token in the ledger.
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
// surface authenticates Bearer member tokens (a separate member-tokens file,
// hashes only on disk, minted and revoked by the operator CLI
// "guildhall token"), the /node dial keeps its node tokens (#20), and
// --tls-cert/--tls-key serve https/wss from one listener.
// #54 makes the guildhall the release channel: --release-dir names a
// staged bundle set (guild tarballs per platform, engine bundles per
// backend, SHA256SUMS) that is verified whole at boot — checksum
// coverage, no signature; the set's provenance lives in its source
// (a Nix closure or the operator's staging) — and served at stable
// URLs (/release/<file> and /release/manifest.json), with an index
// page at /release/ listing the set (#464). The agent recipe left
// this route (#596): /guild-recipe is a permanent redirect to the
// docs page now. guild.sh is retired (#242): the
// binary the member runs `guild attach` from is the installer.
// #90 adds the challenge
// rung's guildhall half (PROTOCOL.md §9): --challenges names the
// founder-curated probe file, the scheduler dispatches signed,
// rotating sets to the nodes and judges the answers, and the relay
// routes a model above its ad's declared word only while its node's
// current challenge passes. #115 gives the hall its public front:
// the front door at GET /{$} (the guild's name from --guild-name, the
// house rules, the three pointers, the catalog's live pulse),
// mounting under the link base's path prefix too. The daemon's
// verify-before-load is a later subissue. #133 moves the
// OpenAI surface off the member token: apps authenticate with labeled,
// individually revocable API keys — members mint them through
// the member API, and the founder revokes by name through the same
// API (`guild revoke <member> <label>`, #186) — and the key keeps
// the member acts — attach, address, tokens, the tab — through the
// member API (#157). #191 moves the founder's operator acts off the
// guildhall's own CLI and onto the member token: the catalog queue
// verbs and the founder's token mint and revoke answer the founder
// gate (the --founder name or the founding-cohort mark), the
// invitation verbs are the members' own in the `guild` command, and
// what stays here is the bootstrap root — `catalog keygen`, the
// first member token, offline repair — and `member list` and
// `member disable`, the privilege set's read and the credential
// sweep, which stay local (#580).
// #158 retires the member browser surfaces: the
// confirm page, its capability approve route, and the account page
// come out; the CLI is the only member act. #437 returns one
// authenticated read, the board: the login mints a browser session
// and the cookie reads the board page (guildhall/board.go). See
// issue #1, the phase-0 checklist.
package main

import (
	"context"
	"errors"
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
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/release"
	"github.com/mcdonc/inferguild/internal/reliability"
	"github.com/mcdonc/inferguild/protocol"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func runDaemon(cmd *cobra.Command, o *daemonOpts) int {
	if *o.showVersion {
		fmt.Println("guildhall", version)
		return 0
	}
	// The daemon's logger (#288): one text-handler logger for the boot
	// gates' diagnostics, built here; runServer builds its own for the
	// serve half. Both write the same text shape to stderr.
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	// The config file (#193): when --config names a document, its values
	// fill the slots the command line did not set. The explicit set is what
	// the parse saw on the command line; the overlay respects it, so a flag
	// given here always beats the file, and the file beats the default. With
	// --config unset, resolveConfig is the no-op that keeps the flags-only
	// boot byte-for-byte today's behavior.
	explicit := map[string]bool{}
	cmd.Flags().Visit(func(f *pflag.Flag) { explicit[f.Name] = true })
	if err := resolveConfig(*o.configPath, explicit, cmd.Flags()); err != nil {
		log.Error("the config file could not be applied", "err", err)
		return 2
	}
	if err := validateBootFlags(
		*o.ledgerPath,
		*o.catalogPath, *o.catalogKeyPath,
		*o.tlsCert, *o.tlsKeyPath,
		*o.floor, *o.rate, int64(*o.maxTokens), *o.maxTokS,
		*o.backupDir, *o.backupInterval, *o.backupKeep,
		*o.assuranceFloor, *o.challengesPath, *o.challengeInterval,
		*o.challengeRotate,
	); err != nil {
		log.Error("the boot flags do not agree", "err", err)
		return 2
	}
	if err := o.inv.validate(); err != nil {
		log.Error("the invitation settings are invalid", "err", err)
		return 2
	}
	if err := o.notify.validate(); err != nil {
		log.Error("the notification settings are invalid", "err", err)
		return 2
	}
	if err := o.absence.validate(); err != nil {
		log.Error("the absence settings are invalid", "err", err)
		return 2
	}
	if err := o.sweep.validate(); err != nil {
		log.Error("the sweep settings are invalid", "err", err)
		return 2
	}
	if *o.drawCapDefault < 0 {
		log.Error("the draw cap default must not be negative",
			"cap", *o.drawCapDefault)
		return 2
	}
	return runServer(serverCfg{
		addr: *o.addr, nodeTokensPath: *o.nodeTokensPath,
		ledgerPath:  *o.ledgerPath,
		catalogPath: *o.catalogPath, catalogKeyPath: *o.catalogKeyPath,
		releaseDir: *o.releaseDir,
		rate:       *o.rate, floor: *o.floor,
		drawCapDefault: *o.drawCapDefault,
		maxTokens:      int64(*o.maxTokens), maxTokS: *o.maxTokS,
		linkBase: *o.linkBase, auth: *o.auth,
		memberTokensPath: *o.memberTokensPath,
		apiKeysPath:      *o.apiKeysPath,
		guildName:        *o.guildName,
		tlsCert:          *o.tlsCert, tlsKeyPath: *o.tlsKeyPath,
		backupDir: *o.backupDir, backupInterval: *o.backupInterval,
		backupKeep:        *o.backupKeep,
		assuranceFloor:    *o.assuranceFloor,
		challengesPath:    *o.challengesPath,
		challengeInterval: *o.challengeInterval,
		challengeRotate:   *o.challengeRotate,
		inv:               *o.inv,
		notify:            *o.notify,
		absence:           *o.absence,
		sweep:             *o.sweep,
	})
}

// serverCfg is the resolved command line — the values runServer
// boots from. main validates them; runServer consumes them.
type serverCfg struct {
	addr              string
	nodeTokensPath    string
	ledgerPath        string
	catalogPath       string
	catalogKeyPath    string
	releaseDir        string
	linkBase          string
	auth              bool
	memberTokensPath  string
	apiKeysPath       string
	tlsCert           string
	tlsKeyPath        string
	rate              int64
	floor             int64
	drawCapDefault    int64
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
	sweep             sweepCfg
}

func openNodeStore(
	log *slog.Logger, cfg serverCfg, led *ledger.Store,
) *credstore.NodeTokens {
	ctx := context.Background()
	if n, err := credstore.ImportNodeTokensFile(
		ctx, led, cfg.nodeTokensPath,
	); err != nil {
		log.Error("the node-token seed import failed", "err", err)
		return nil
	} else if n > 0 {
		log.Info("seeded node-token hashes from the file into the "+
			"ledger", "count", n)
	}
	if ids, err := credstore.MigrateNodeTokenFingerprints(ctx, led); err != nil {
		log.Error("the node credential fingerprint migration failed",
			"err", err)
		return nil
	} else if len(ids) > 0 {
		log.Info("hashed plaintext node credentials in the ledger",
			"count", len(ids), "node_ids", strings.Join(ids, ", "))
	}
	return credstore.NewNodeTokens(led)
}

func runServer(cfg serverCfg) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	// The shutdown signal is armed before anything opens and
	// stopped when runServer returns (#529). A SIGTERM that lands
	// mid-boot is held for the serve loop's select: the boot
	// finishes and the shutdown runs cleanly, instead of the
	// default disposition killing the process mid-open (a boot
	// that fails on its own returns with the signal unanswered).
	// The arm also precedes the listener's bind — the shutdown
	// tests signal this PID only after the foyer answers, so
	// serving implies the handler is in place — and the return-
	// time stop keeps a refused boot from leaving a handler
	// registered in the test binary.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)
	// The ledger store (issue #32) opens first: every credential
	// store lives in it (#232), and the relay, the hub, and the
	// invitation surface all write through it — no request may
	// arrive before the store is ready.
	led, err := openLedger(cfg.ledgerPath)
	if err != nil {
		log.Error("the ledger store could not open", "err", err)
		return 1
	}
	if led == nil {
		log.Error("the credential stores live in the ledger — " +
			"--ledger names no store")
		return 1
	}
	// The node store (#20) is ledger-backed too — see openNodeStore.
	// The member-token store (#53) and the api-key store (#133),
	// both opened when auth is on — see openAuthStores.
	store := openNodeStore(log, cfg, led)
	if store == nil {
		return 1
	}
	memberTokens, apiKeys, code := openAuthStores(log, cfg, led)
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
		log.Error("the curated stores could not open", "err", err)
		return 1
	}
	sched := challengeSchedulerOf(chal, challengeProfilesOf(cat), cfg, log)
	base := linkBaseURL(cfg.addr, cfg.linkBase, cfg.tlsCert != "")

	// The mail senders (#453): the tracker for the send
	// goroutines that outlive the request — the invite mail,
	// the founder's doorbell, the verdict mail — so the
	// shutdown cancels and joins them instead of abandoning
	// them mid-retry.
	ms := newMailSenders(log)
	// The model-proposal queue (#119): wired when a ledger and a
	// catalog file are both open — the intake stores the daemon's
	// drafts, the operator routes bless or refuse them. The verdict
	// mail (#126) rides the queue's decisions; it reads the same
	// notify flags the doorbell reads, and nil (no inbox) sends
	// nothing.
	vm := verdictMailOf(cfg.notify, cfg.inv.smtpAddr, cfg.guildName, led, log, ms)
	// The doorbell (#121): built from the notify flags, nil when no
	// inbox is configured — the queue then runs exactly as before.
	// The delist (#473) rides the same doorbell: the catalog file is
	// the founder's, and a member's pull of their own entry mails
	// them once.
	fm := founderMailOf(cfg.notify, cfg.inv.smtpAddr, cfg.guildName, log, ms)
	pq := proposalQueueOf(led, cfg.catalogPath, vm, fm, log)
	warnDoorbellWithoutQueue(fm, pq,
		surfaceMounted(memberTokens, cfg.ledgerPath), log)
	// The commitment tracker (#270): the capacity ad is a commitment,
	// and this is how the guildhall measures it. The hub's ads and
	// session ends and the relay's job paths feed it; the window
	// loads from the ledger before the hub serves, and the flush
	// loop banks the open eras.
	tr := reliability.New(reliability.Config{Store: led, Log: log})
	tr.Start()
	hubCfg := hub.Config{
		Store:       store,
		Log:         log,
		Catalog:     catalogOf(cat),
		OnChallenge: challengeCallbackOf(sched),
		OnCapacity: func(nodeID string, c *protocol.Capacity) {
			tr.Advertised(nodeID, c.State)
		},
	}
	wireProposalIntake(&hubCfg, pq, store, led, log, fm)
	h := hub.New(hubCfg)
	sched.Attach(h)
	wireModelDropNotifier(pq, h)

	// The absence doorbell (#122): the sweep that rings the owner
	// and the founder when quiet spells cross their holds. Nil (no
	// inbox configured) mounts nothing — the doorbell sends nothing
	// without the notify transport it rides.
	abs := absenceSweeperOf(
		cfg.absence, cfg.notify, cfg.inv.smtpAddr, cfg.guildName,
		h, store, led, cat, log,
	)
	// The surplus sweep (#265): the feed of the common box on its
	// interval. It needs nothing but the ledger, and the ledger is
	// open — the sweep runs.
	sw := sweepSweeperOf(led, cfg.sweep, log)

	// Bind before logging: "listening" must be a fact, not a hope —
	// a busy port must fail the startup log with its error, not
	// print a line the lane scripts then grep for.
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		log.Error("the listener could not bind", "addr", cfg.addr, "err", err)
		return 1
	}

	// The backup dir (issue #56) is proven at boot, before the
	// ledger opens: created (0700 — the snapshots are money) and
	// probed writable. A typo'd or unwritable path fails the boot,
	// not the nightly snapshot months later.
	if cfg.backupDir != "" {
		if err := ensureBackupDir(cfg.backupDir); err != nil {
			log.Error("the backup directory could not be prepared",
				"err", err)
			return 1
		}
	}

	inviteLookup := inviteLookupOf(led, log)

	// New attaches the relay to the hub: node frames route to jobs,
	// node deaths fail the jobs they carried — and every terminal
	// job's metering row lands in the ledger (#33) beside its spend
	// entry (#34): the floor gate before dispatch, the double entry
	// at stream end, the serving node's member credited through
	// the same tokens file the hub authenticates against — and
	// #36's plausibility verdict on the credit leg, measured on
	// the gateway's own count and clock. #42's Book of Rates rides
	// the same billing seam: a model with a manifest entry is
	// priced at the manifest's halves and banded at its ceiling —
	// the flags serve the models the catalog does not list, so
	// the posting path and the floor rule are the ones #34 built.
	billing := &relay.Billing{
		RateDefault: cfg.rate, FloorDefault: cfg.floor, MaxTokens: cfg.maxTokens,
		BandDefault:    cfg.maxTokS,
		DrawCycle:      cfg.sweep.interval,
		DrawCapDefault: cfg.drawCapDefault,
	}
	billing.Catalog = relayCatalogOf(cat)
	r := relay.New(relay.Config{Hub: h, Ledger: led, Identity: store, Log: log,
		Billing: billing, Identify: identifyOf(memberTokens, apiKeys, led, log),
		AssuranceFloor: cfg.assuranceFloor, Challenges: challengeVerdictsOf(sched),
		Reliability: tr})

	// The release surface (#54, #596): the staged channel and the
	// derived trust root, opened after the catalog and before the
	// listener mounts its routes. Open proves the set coherent —
	// every artifact against its staged checksum, nothing unlisted
	// in the dir; a set that fails refuses the boot, exactly like a
	// bad catalog file does.
	rel, trustRoot, err := openReleaseSurface(cfg)
	if err != nil {
		log.Error("the release surface could not open", "err", err)
		return 1
	}

	// The invitation surface (#117): mounted when a ledger and a
	// key store are both open — the rows ride the ledger, auth
	// rides the member tokens. The confirm page mounts with the
	// ledger alone (a public page, no auth): the attestation behind
	// the mint's mail. The signup page (#120) mounts with the
	// mint: the form beside the rules, the key shown once.
	isurf := inviteWiringOf(cfg, memberTokens, led, base, log, ms)

	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	prefix := linkMountPrefix(base, log)
	mountFoyerSurface(mux,
		foyerSurfaceOf(h, cat, base, cfg.guildName, inviteLookup,
			signupOf(isurf)),
		prefix)
	mux.Handle("/v1/chat/completions", r.Handler())
	mux.Handle("/v1/models", r.ModelsHandler())
	// The account surface (#55): the ledger's read for the machine
	// the CLI runs on. The member page is retracted (#158) — the
	// member token reads the tab through the member API below — and
	// the status route stands on the node tokens (#20), answering a
	// ledgerless guildhall with its own 503.
	mountAccountSurface(mux, store, led, h, cfg.floor, log)
	if isurf != nil {
		mountInvitationRoutes(mux, isurf)
	}
	// The member API (#157): the routes the `guild` command drives
	// — redemption, the address re-point, the
	// api-key mint, the tab. Mounted when a key store is
	// open; each route refuses on the deeper store it needs. The
	// invitation rulebook (#117) feeds the tab's eligibility badges
	// when the invitation surface is up (#158: the page that
	// rendered them is gone; the tab is the member's read).
	msurf := memberWiringOf(
		memberTokens, apiKeys, led, cfg.inv.founder, cfg.floor,
		invitesOfOf(isurf), cfg.inv.maxMembers,
		onRedeemHookOf(cfg.inv.onRedeemCmd, log, ms), log,
	)
	mountMemberRoutes(mux, msurf)
	mountReleaseChannel(mux, rel)
	mountTrustRoot(mux, trustRoot)
	// #191: the queue verbs answer the founder gate — the founder's
	// member token and the founding-cohort mark — not network locality.
	// A nil surface (the dev loop's --auth=false) keeps the routes
	// unauthenticated, the phase-0 posture the lanes run on.
	mountProposalRoutes(mux, pq, founderGateOf(msurf))
	// The member delist (#473): any member may pull their own entry
	// out of the Book of Rates. The member token gates it; the queue
	// holds the file merge and the decision mutex.
	mountDelistRoute(mux, pq, msurf)
	// The catalog read route (#180): the hall's accepted snapshot for
	// `guild catalog list`, mounted beside the queue verbs — the
	// phase-0 posture, the loopback or the proxy is the gate.
	mux.Handle("GET /catalog", catalogHandler(cat))
	// The public sweep log (#265): the intervals swept, the settings
	// each ran under, the totals, and the exemptions. The books stay
	// open, every day.
	mux.Handle("GET /sweeps", sweepLogHandler(led))
	// The leaderboard (#267): the guild's one board, groats released
	// over the rolling window, the top places in ranking order, and
	// the reliability side column (#270). The board is the members'
	// read — the member-token gate opens it, and the browser half
	// (#437) logs a member in once with the token and reads the
	// page on a session cookie.
	mountTheBoard(mux, msurf, led, store, cfg.guildName, base, prefix)
	// The fleet view (#319): the hall's registry — the connected
	// nodes, their states, and the models they serve — so a member
	// can read why a model is not responding. Guild-wide, distinct
	// from the node-identity route (#245, GET /nodes); the
	// member-token gate opens it, the members' read like the board.
	mountFleetRoute(mux, h, msurf, store, cat)
	srv := &http.Server{Handler: mux}
	errCh := serveHTTP(srv, ln, cfg, memberTokens, rel, prefix, pq != nil)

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
	sweepCancel, sweepDone := startSweepLoop(sw)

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
		log,
		watchCancel,
		challengeCancel,
		backupCancel,
		absenceCancel,
		sweepCancel,
		backupDone,
		absenceDone,
		sweepDone,
		ms,
		srv,
		h,
		tr,
		led,
	)
	if serveErr != nil {
		log.Error("the server failed", "err", serveErr)
		return 1
	}
	return 0
}

func mountReleaseChannel(
	mux *http.ServeMux,
	rel *release.Channel,
) {
	// The agent recipe (#148, #596): the canonical intake
	// walkthrough lives on the docs site now, so the route is a
	// permanent redirect to the docs page — an old invite mail's
	// pointer keeps working, and no second recipe copy drifts. The
	// redirect mounts with or without a release channel: it carries
	// no bytes of the set.
	mux.Handle("/guild-recipe",
		release.OldRouteHandler("/guild-recipe", invite.RecipeURL))
	// The #157 rename's old recipe name: a permanent redirect to
	// the same docs page, so a pre-rename mail link keeps working.
	mux.Handle("/beadle-recipe",
		release.OldRouteHandler("/beadle-recipe", invite.RecipeURL))
	if rel == nil {
		return
	}
	mux.Handle("/release/{file}", rel.Handler())
	// The index (#464): the bare /release redirects to the
	// directory and the directory renders the listing of the
	// served set. The {file} route keeps the whitelist for the
	// artifacts themselves.
	mux.Handle("/release", rel.IndexHandler())
	mux.Handle("/release/", rel.IndexHandler())
}

// trustRootFile is the catalog trust root's name — the public half
// guild attach pins as catalog.pub. The release channel serves the
// same name from a staged set; the derived route below wins for it.
const trustRootFile = "guild-engine-signing.pub"

// mountTrustRoot serves the derived catalog trust root at the exact
// route guild attach pins. It mounts with or without a release
// channel; when both are up, the exact-match route wins over the
// channel's /release/{file} pattern, so the derived half — the one
// matching the signing key — is what members pin.
func mountTrustRoot(mux *http.ServeMux, trustRoot []byte) {
	if trustRoot == nil {
		return
	}
	mux.Handle("/release/"+trustRootFile, trustRootHandler(trustRoot))
}

// trustRootHandler serves the derived PEM, GET and HEAD only, like
// the release channel's artifact route.
func trustRootHandler(pemBody []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "release: GET only", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(pemBody)
	})
}

func mountAccountSurface(
	mux *http.ServeMux,
	nodes identity.Store,
	led *ledger.Store,
	h *hub.Hub,
	floorDefault int64,
	log *slog.Logger,
) {
	acct := &account.Surface{
		Nodes:        nodes,
		Ledger:       led,
		Hub:          h,
		FloorDefault: floorDefault,
		Log:          log,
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

// openReleaseSurface opens the two artifacts the hall serves at
// /release/: the staged release channel (#54) and the derived
// catalog trust root (#596). Either failure refuses the boot, and
// the wrapped error names which one failed.
func openReleaseSurface(
	cfg serverCfg,
) (*release.Channel, []byte, error) {
	rel, err := openRelease(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("release channel: %w", err)
	}
	trustRoot, err := openTrustRoot(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("catalog trust root: %w", err)
	}
	return rel, trustRoot, nil
}

func openRelease(cfg serverCfg) (*release.Channel, error) {
	if cfg.releaseDir == "" {
		return nil, nil
	}
	ch, err := release.Open(release.Config{Dir: cfg.releaseDir})
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(
		os.Stderr,
		"guildhall: release channel open: %s (serving "+
			"/release/ and /release/<file>; the set matched its "+
			"checksums at boot)\n",
		cfg.releaseDir,
	)
	return ch, nil
}

// openTrustRoot derives the catalog trust root — the public half of
// the guild's signing key — for the hall to serve at the route guild
// attach pins. It rides the catalog key the hall already holds, so the
// half members pin is always the half that signs: a staged .pub cannot
// drift from the key. No catalog key, no trust root; the release
// channel's staged copy serves instead, when one is staged.
func openTrustRoot(cfg serverCfg) ([]byte, error) {
	if cfg.catalogKeyPath == "" {
		return nil, nil
	}
	priv, err := catalog.LoadPrivateKey(cfg.catalogKeyPath)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(
		os.Stderr,
		"guildhall: catalog trust root: derived from %s, serving at "+
			"/release/guild-engine-signing.pub\n",
		cfg.catalogKeyPath,
	)
	return catalog.PublicKeyPEM(priv), nil
}

func releaseNote(rel *release.Channel) string {
	if rel == nil {
		return ""
	}
	return "release channel at GET /release/ (index) and /release/<file>"
}

func accountNote(memberTokens membertoken.Store) string {
	if memberTokens != nil {
		return "member API at /nodes, /tokens, /account/{address,tab} " +
			"(member token), CLI numbers at GET /account/status (node token)"
	}
	return "CLI numbers at GET /account/status (node token)"
}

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

// surfaceMounted says whether the invitation surface mounts: the
// ledger open and the member-token store. The invite claim and
// the cosign mail's claim both ride it, and the two must not
// drift apart.
func surfaceMounted(
	memberTokens membertoken.Store, ledgerPath string,
) bool {
	return memberTokens != nil && ledgerPath != ""
}

func bootBlock(
	version string,
	addr net.Addr,
	cfg serverCfg,
	memberTokens membertoken.Store,
	rel *release.Channel,
	prefix string,
	proposals bool,
) []string {
	scheme, ws := "http", " (ws)"
	authMode := "off (--auth=false, dev loop)"
	if cfg.tlsCert != "" {
		scheme, ws = "https", " (wss)"
	}
	if memberTokens != nil {
		authMode = "credential stores: ledger " + cfg.ledgerPath
	}
	nodeTokensNote := ""
	if cfg.nodeTokensPath != "" {
		nodeTokensNote = " (node-token seed: " + cfg.nodeTokensPath + ")"
	}
	// The invitation surface's mount condition, from the one
	// definition both the invite claim and the cosign claim read.
	surface := surfaceMounted(memberTokens, cfg.ledgerPath)
	lines := []string{
		fmt.Sprintf(
			"guildhall %s listening on %s: /node%s, /v1/chat/completions and "+
				"/v1/models (%s)%s (auth: %s)",
			version,
			addr,
			ws,
			scheme,
			nodeTokensNote,
			authMode,
		),
	}
	for _, note := range [...]string{
		releaseNote(rel),
		accountNote(memberTokens),
		inviteNote(cfg.inv, surface),
		foyerNote(prefix, memberTokens != nil, rel != nil,
			cfg.ledgerPath != ""),
		proposalNote(proposals),
		notifyNote(cfg.notify, cfg.inv.smtpAddr, proposals, surface),
		absenceNote(cfg.absence, cfg.notify),
		sweepNote(cfg.sweep),
	} {
		if note != "" {
			lines = append(lines, "guildhall: "+note)
		}
	}
	return lines
}

func serveHTTP(
	srv *http.Server,
	ln net.Listener,
	cfg serverCfg,
	memberTokens membertoken.Store,
	rel *release.Channel,
	prefix string,
	proposals bool,
) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		// One write for the whole block: a script that sees the
		// listening line must find the notes already there.
		fmt.Fprint(os.Stderr, strings.Join(bootBlock(version, ln.Addr(),
			cfg, memberTokens, rel, prefix, proposals), "\n")+"\n")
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

func openLedger(path string) (*ledger.Store, error) {
	if path == "" {
		return nil, nil
	}
	// Boot rides a context of its own: it runs before any request
	// and before the shutdown handle exists, so there is nothing to
	// inherit and nothing that cancels it yet.
	ctx := context.Background()
	s, err := ledger.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	if err := s.EnsureMember(ctx, "dev"); err != nil {
		s.Close()
		return nil, err
	}
	fmt.Fprintf(
		os.Stderr,
		"guildhall: ledger open: %s (metering rows #33, spend entries #34, "+
			"credit rules #35, plausibility flags #36)\n",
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
