// Command guild is the member-side binary (issue #157): one
// command carries the member verbs and the serving daemon. A
// member who only uses AI installs this one binary and has a way
// to act; a member who serves runs the same command as the daemon.
// One command per side of the wire: guildhall runs the hall, guild
// runs the member. The member verbs (join, link, address, token,
// tab, status) are ordinary client calls to the hall's Bearer API;
// `guild serve` boots the daemon — the node agent that offers
// spare GPU hours to the guild and streams answers back over an
// outbound connection (see README and docs/DESIGN.md).
//
// What exists today (issues #12, #16, #17, #20, #21, #22, #43,
// #55): the guildhall link — hello, capacity advertisement on the
// welcome heartbeat and on change, reconnect with backoff — the
// engine supervisor behind the advertisement (the member's own
// engine URL — vLLM, Radiance, llama-server, Ollama, oMLX —
// self-benchmarked before the node may say active), job serving: a
// job.start runs against the engine its model resolves to and its
// answer streams back as guild events, with draining on shutdown
// (§1.5) — node identity: a node with no token runs the §2 device
// flow (link.request → link.pending → poll → link.granted), stores
// the granted identity under --state, and discards it for relinking
// when the guildhall rejects it — local-first pause (#22): a
// pause authority with two ways in (the member's `guild pause` /
// `guild resume` CLI over a Unix-domain control socket, sticky; and
// the contention probe — a single-token generation every ~30s whose
// time-to-first-token collapse is foreign load, auto-resuming when
// probes recover), whose effects stop new jobs, finish in-flight
// work bounded, free VRAM, and advertise `paused` out-of-band —
// `guild status` (#55, the member-facing `guild status`): the
// member's ledger numbers (balance, floor, earnings) fetched from
// the guildhall's account route with the node's own token, beside
// the serving state read from the daemon's control socket — the
// same derivation the capacity frame carries — and
// verify-before-load (#43, §4's MUSTs): every catalog.update is
// signature-checked against the guild key's pinned public half
// (--catalog-key), every configured model gated on the manifest
// (present, build floor met, every shard sha256'd — fetched when
// missing, cached once per download) before it may load, advertise
// (with the manifest digest, §3), or resolve for a job. No code path
// serves guild-routed traffic from an unverified local file. The
// advertisement is the honest §3 frame: GPU label from the engine's
// own device report or a light OS probe, measured bench, loaded
// models, live queue depth. The challenge runner (#91, §9) answers
// the guildhall's signed probe sets — logprob captures and canary
// completions through the engine's OpenAI surface — over the same
// dispatch path, gated on the same pause authority. The proposal
// lane (#119, §11) drafts what the Book of Rates lacks: a
// configured container lane whose id the accepted catalog does not
// carry is measured (files enumerated and hashed in place, claimed
// quant and context from the config) and sent as model.propose —
// the founder blesses it hall-side, and the model serves after the
// next signed catalog.update.
//
// The RAM-only discipline (#23) makes the privacy claim structural:
// content-handling packages carry no file-writing code (a test scans
// them), the engine child launches with its logging silenced, core
// dumps are disarmed, and a canary test runs a marked job end to
// end — the markers must reach the client and appear nowhere else.
// Manifest digests, attestation cross-examination, and TLS are
// later subissues; see issue #1, the phase-0 checklist.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/challenge"
	"github.com/mcdonc/inferguild/guild/internal/creds"
	"github.com/mcdonc/inferguild/guild/internal/ctl"
	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/jobs"
	"github.com/mcdonc/inferguild/guild/internal/pause"
	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/halladdr"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/usage"
	"github.com/mcdonc/inferguild/protocol"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func main() {
	// The verb dispatch (issue #157): one binary, three scopes.
	// Serving: `guild serve` (the systemd unit's daemon), `guild
	// setup` (the guided intake), `guild catalog` (#180), and the
	// `guild pause`/`resume`/`status` control clients. Member: `guild
	// join`, `link`, `address`, `issue`, `revoke`, `tab`, `invite`
	// (#117, moved from the guildhall by #191) — the hall's Bearer
	// API from the member's own machine, the member token typed,
	// piped, or read from the config's tokenfile, never argv.
	// Founder (#191): `guild catalog proposals|approve|deny` and the
	// founder's halves of the token verbs, under the founder gate
	// (the --founder name or the founding-cohort mark, checked
	// hall-side). No verb: usage, exit 2.
	if len(os.Args) > 1 {
		dispatch(os.Args[1], os.Args[2:])
	}
	fmt.Fprintf(os.Stderr, usageText, halladdr.Base())
	os.Exit(2)
}

// dispatch routes one verb to its runner and exits with the
// runner's code. A verb nothing claims returns here, and main
// answers with the usage.
func dispatch(verb string, args []string) {
	switch verb {
	case "serve":
		os.Exit(runDaemon(args))
	case "setup":
		os.Exit(runSetup(args))
	case "pause", "resume", "status":
		if run, ok := controlCommands[verb]; ok {
			os.Exit(run(args))
		}
	case "catalog":
		// The founder's queue verbs (#191) take sub-verbs;
		// anything else — the offline view's own flags — stays
		// #180's read.
		if len(args) > 0 {
			switch args[0] {
			case "proposals", "approve", "deny", "list":
				os.Exit(runCatalogQueue(args))
			}
		}
		os.Exit(runCatalogView(args))
	case "join":
		os.Exit(runJoin(args))
	case "link":
		os.Exit(runLink(args))
	case "address":
		os.Exit(runAddress(args))
	case "issue":
		os.Exit(runIssue(args))
	case "revoke":
		os.Exit(runRevoke(args))
	case "tab":
		os.Exit(runTab(args))
	case "invite":
		os.Exit(runInvite(args))
	}
}

// usageText is the bare `guild` answer: the verbs, three scopes,
// one screen. An unknown verb lands here too.
const usageText = `usage: guild <verb> [flags]

member verbs (the hall's Bearer API; the member token is typed,
piped, or read from the config's tokenfile — never argv):
  guild join <invite-code>        redeem an invite; the member token prints once
  guild link list|approve|deny    manage machines asking to be linked
  guild address set <address>     re-point the account's address
  guild issue|revoke          mint and revoke API keys for your apps
  guild tab                       the pull-record view: the numbers, the records
  guild invite draft|cosign|show|list
                                  the two-member attestation flow (#117)

founder verbs (the same Bearer API, the founding cohort alone —
the founder's member token from $GUILD_TOKEN, the config's
  tokenfile, stdin, or the prompt):
  guild catalog proposals|approve|deny
                                  read and decide the model-proposal queue
  guild catalog list              the hall's accepted Book of Rates
  guild issue --member <name> --label <app>
                                  mint an API key for a member
  guild revoke <member> <label>
                                  kill a member's app token by name

serving verbs (the daemon under the same roof):
  guild serve                     run the daemon (the systemd unit's ExecStart)
  guild setup probe|locate|check|write|schema
                                  the guided intake's local verbs
  guild catalog                   the accepted Book of Rates (offline, from
                                  the daemon's verified snapshot)
  guild pause | resume | status   the running daemon's control clients

flags every member and founder verb takes: --hall URL (default
$GUILD_HALL or %s); the member token comes from $GUILD_TOKEN, the
config file's tokenfile, stdin when piped, or the terminal prompt.

the member config file (#226) carries the stable settings once:
$XDG_CONFIG_HOME/guild/config.yaml (default ~/.config/guild/
config.yaml) holds two lowercase keys — hall, the hall's URL, and
tokenfile, the path to the file holding the member token, never
  the token itself. An explicitly set flag wins over the file. --config <path>
names another one.
`

// runDaemon is the daemon proper (`guild serve`): flags in,
// identity and engine config resolved, the pause authority wired
// between the dialer and the engine supervisor, the control socket
// opened, both Run loops started, and the signal-driven shutdown
// waited out. It returns the process's exit code.

// daemonOpts is `guild serve`'s parsed flag line.
type daemonOpts struct {
	guildhallURL   string
	nodeID         string
	tokensPath     string
	stateDir       string
	enginePath     string
	catalogKeyPath string
	controlPath    string
	allowedHosts   string
}

// daemonFlags parses `guild serve`'s flags. The second return is
// the exit code for the shapes that stop before the daemon runs:
// a parse error (2) and --version (0).
func daemonFlags(args []string) (*daemonOpts, int) {
	fs := flag.NewFlagSet("guild serve", flag.ContinueOnError)
	usage.Set(fs, "guild serve --guildhall <url> --node <id>"+
		" --tokens <path> --state <dir>")
	fs.SetOutput(os.Stderr)
	opts := &daemonOpts{}
	fs.StringVar(&opts.guildhallURL, "guildhall", halladdr.Node(),
		"guildhall /node URL (plain ws:// in dev; TLS is a later subissue)")
	fs.StringVar(&opts.nodeID, "node", "",
		"manual mode: this node's id, with --tokens (phase-0 paste, PROTOCOL.md §2)")
	fs.StringVar(&opts.tokensPath, "tokens", "",
		"manual mode: path to the phase-0 tokens file (JSON: node_id → token)")
	fs.StringVar(&opts.stateDir, "state", "",
		"linking mode: state directory; node.json holds the granted identity (0600)")
	fs.StringVar(&opts.enginePath, "engine", "dev/engine.json",
		"path to the engine config (JSON: identity, url or command, models)")
	fs.StringVar(&opts.catalogKeyPath, "catalog-key", "",
		"path to the guild catalog key's public half (PKCS#8/PKIX PEM; the "+
			"founder pins it where members verify — no key, no model loads: §4's "+
			"verify-before-load)")
	fs.StringVar(&opts.controlPath, "control", "",
		"Unix-domain control socket for guild pause/resume; default <state "+
			"dir>/guild.sock")
	fs.StringVar(&opts.allowedHosts, "allowed-hosts", "",
		"path to the tripwire overlay file (#123): engine hosts the founder "+
			"excepted from the local-address rule — JSON with an "+
			`"engine_host_exceptions"`+" array, e.g. [\"10.0.0.5\"]; the rule "+
			"itself is built in (engine urls must point at this machine)")
	showVersion := fs.Bool("version", false, "print name and version, exit 0")
	if err := fs.Parse(args); err != nil {
		return nil, 2
	}
	if *showVersion {
		fmt.Println("guild", version)
		return nil, 0
	}
	return opts, 0
}

// daemonBoot resolves what the daemon runs on before any loop
// starts: the RAM-only discipline's core-dump half, the identity
// mode, the engine config, and the verify store — the trust
// boundary (#43, §4) every configured model is gated on. A missing
// pinned key is a startup refusal, not a degraded boot. Code is
// the exit code when a step refuses; the rest of the shape is
// zero then.
type daemonBootBits struct {
	token   string
	ident   dial.Credentials
	linking bool
	engCfg  engineFile
	store   *verify.Store
	code    int
}

func daemonBoot(opts *daemonOpts) daemonBootBits {
	// RAM-only discipline, first thing after the flag check (#23):
	// a core dump is RAM on disk, so disarm it for this process
	// before anything else runs — the engine children inherit the
	// rlimit half; the dumpable half is this process's own (see
	// corelimit_unix.go). Best effort.
	if err := limitCoreDumps(); err != nil {
		fmt.Fprintf(os.Stderr, "guild: core dumps not disarmed: %v\n", err)
	}
	token, ident, linking, err := resolveIdentity(
		opts.nodeID, opts.tokensPath, opts.stateDir,
	)
	if err != nil {
		exit := 1
		var usage *usageError
		if errors.As(err, &usage) {
			exit = 2
		}
		fmt.Fprintf(os.Stderr, "guild: %v\n", err)
		return daemonBootBits{code: exit}
	}
	engCfg, err := loadEngineConfig(opts.enginePath, opts.allowedHosts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: %v\n", err)
		return daemonBootBits{code: 1}
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	// The trust boundary (#43, §4): every configured model is gated
	// on the signed catalog before it may load, advertise, or serve.
	// Without a pinned key nothing can verify — a node that cannot
	// verify serves nothing, so a missing key is a startup refusal,
	// not a degraded boot (DESIGN: "the model-ID-is-a-guarantee rule
	// outranks convenience").
	store, err := verify.New(verifierConfig(engCfg, opts.catalogKeyPath, log))
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: %v\n", err)
		return daemonBootBits{code: 1}
	}
	return daemonBootBits{
		token: token, ident: ident, linking: linking,
		engCfg: engCfg, store: store,
	}
}

func runDaemon(args []string) int {
	opts, code := daemonFlags(args)
	if code != 0 || opts == nil {
		return code
	}
	boot := daemonBoot(opts)
	if boot.code != 0 {
		return boot.code
	}
	engCfg, store, token, ident, linking :=
		boot.engCfg, boot.store, boot.token, boot.ident, boot.linking
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	// The proposal lane's handle, declared before the dialer's config
	// (the catalog gate closes over it) and built after the dialer
	// (its Send is the dialer's Propose). Run starts below, after the
	// build — no accepted catalog can race the assignment.
	var proposer *propose.Proposer

	auth := pause.New(log)
	sup := engine.New(engine.Config{
		Identity: engCfg.Identity,
		URL:      engCfg.URL,
		Models:   engCfg.Models,
		// #82: the attach engine's concurrency, the no-/slots fallback
		Parallel: engCfg.Parallel,
		// §3's gpu object: engine device, OS label, honest VRAM
		GPUProbe: gpu.OS,
		// #43: no verified manifest, no load, no advertisement, no job
		Verifier: store,
		Log:      log,
		// The contention probe's two reports (#22): collapse is the
		// authority's auto pause, recovery its auto resume. The
		// authority runs the effects; the supervisor is one of them.
		OnContention:      func(reason string) { auth.AutoPause(reason) },
		OnRecovery:        func() { auth.AutoResume() },
		ProbeInterval:     engCfg.ProbeInterval(),
		ProbeCollapse:     engCfg.ProbeCollapse,
		ProbeFloor:        engCfg.ProbeFloor(),
		ProbeRecoverCount: engCfg.ProbeRecoverCount,
	})
	// The job half (§5): each job.start resolves its model to the
	// engine endpoint serving it — the supervisor's map — and its
	// answer becomes guild stream events. The advertisement's
	// queue.depth is the session's live job count, stamped per
	// frame where the count lives (dial.session).
	runner := jobs.New(jobs.Config{Resolve: sup.EngineURL, Log: log})
	// The challenge runner (#91, §9): the guildhall's signed probe
	// sets — logprob captures and canary completions — answered
	// through the engine's OpenAI surface, over the same model→URL
	// resolver the job path uses. Dispatch signatures verify under
	// the same pinned key the catalogs verify under; the verdict is
	// the guildhall's to mint, never this side's to claim.
	challenger := challenge.New(challenge.Config{
		Resolve: sup.EngineURL,
		Verify: func(d *protocol.ChallengeDispatch) error {
			return catalog.VerifyChallenge(d, store.PublicKey())
		},
		Log: log,
	})
	cfg := dial.Config{
		URL:         opts.guildhallURL,
		NodeID:      opts.nodeID,
		Token:       token,
		Credentials: ident,
		Daemon:      daemonReport(engCfg.Identity),
		Capacity:    sup.Capacity,
		Jobs:        runner.Run,
		Challenges:  challenger.Run,
		// The catalog gate (#43): every catalog.update is signature-
		// checked against the pinned guild key, then every model's
		// shards re-verified (cached) — the store's moves drive the
		// engine's gates. An accepted snapshot also pokes the
		// proposer (#119): every configured container lane whose id
		// the catalog does not carry is measured and proposed — and
		// is persisted into the state dir (#148), the setup verbs'
		// comparison source.
		Catalog: catalogGateOf(store, &proposer, opts.stateDir),
		// The session consults the authority twice (#22): the
		// advertisement's paused state and the job.start rejection.
		Paused: auth.Paused,
		Log:    log,
	}
	if linking {
		cfg.OnLinkPending = func(code string) {
			showLink(code, memberHallBase(opts.guildhallURL))
		}
	}
	d := dial.New(cfg)
	// The proposal lane (#119, §11): the member's machine drafts the
	// catalog entries its engine serves but the Book of Rates does
	// not carry — container files enumerated and hashed in place,
	// claimed quant and context from the config — and sends one
	// model.propose per lane after every accepted catalog. The
	// founder's queue renders the draft; nothing serves until the
	// blessing comes back as a signed catalog.update.
	proposer = propose.New(propose.Config{
		Lanes:     proposalLanes(engCfg),
		Engine:    proposalEngineFamily(engCfg.Identity),
		Cataloged: store.Cataloged,
		Send:      d.Propose,
		Log:       log,
	})
	// The pause effects, in the order issue #22 states them: the
	// paused advertisement leaves within moments (the on-change
	// poke, ahead of the effects' own drain), jobs that raced the
	// flip are rejected, in-flight work finishes bounded, then the
	// serving stops. Resume reverses it: jobs run again, and the
	// startup path re-proves the node
	// before it may say active.
	wirePause(auth, d, sup, engCfg.PauseDrain())
	// The control socket: guild pause/resume/status reach the
	// daemon here. No path means no channel — the log says what is
	// missing.
	ctlSrv := startControl(opts.controlPath, opts.stateDir, auth, d, log)
	if ctlSrv != nil {
		defer ctlSrv.Close()
	}
	// §1.3's "and on change": the supervisor's snapshot flips (a
	// health flip, a new benchmark rate) and the authority's
	// transitions become out-of-band advertisements through the
	// dialer's poke.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sup.Changes():
				d.Notify()
			case <-auth.Changes():
				d.Notify()
			}
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	dialDone := make(chan error, 1)
	engDone := make(chan error, 1)
	go func() { dialDone <- d.Run(ctx) }()
	go func() { engDone <- sup.Run(ctx) }()

	as := opts.nodeID
	if linking {
		as = "(unlinked — device flow, PROTOCOL.md §2)"
	}
	fmt.Fprintf(os.Stderr, "guild %s linking to %s as %s (engine %s)\n",
		version, opts.guildhallURL, as, engCfg.Identity)
	if err := waitShutdown(sig, d, cancel, dialDone, engDone); err != nil {
		fmt.Fprintf(os.Stderr, "guild: %v\n", err)
		return 1
	}
	fmt.Fprintln(os.Stderr, "guild: shut down")
	return 0
}

// startControl opens the control socket for `guild pause`,
// `guild resume`, and `guild status` — the member's manual reach
// into the running daemon, over a Unix-domain file in the state dir
// (no listening port; the dial-out rule's spirit, kept local). A
// nil return with no error means no path was configured, which the
// log names: the manual-mode dev shape has no state dir, and a
// member who wants pause there passes --control.
func startControl(
	controlPath, stateDir string,
	auth *pause.Authority,
	d *dial.Dialer,
	log *slog.Logger,
) *ctl.Server {
	path, err := socketPath(controlPath, stateDir)
	if err != nil {
		log.Info("no control socket; guild pause needs --control or --state",
			"err", err)
		return nil
	}
	srv, err := ctl.Listen(path, log, controlHandler(auth, d))
	if err != nil {
		log.Error("control socket failed; guild pause will not work",
			"path", path, "err", err)
		return nil
	}
	log.Info("control socket listening", "path", path)
	return srv
}

// controlHandler answers the CLI's commands: pause and resume hit
// the authority, and every answer reports the state the authority
// landed on. The effects (the drain) run inside the
// call — the CLI's reply arrives when the transition is done, which
// is what a member typing `guild pause` wants to know. Status
// (#55) reads the dialer's Serving — the same derivation the next
// capacity frame carries, never a second opinion — and answers at
// once (no drain runs behind it).
func controlHandler(
	auth *pause.Authority,
	d *dial.Dialer,
) func(ctl.Request) ctl.Response {
	return func(req ctl.Request) ctl.Response {
		switch req.Cmd {
		case "pause":
			auth.Pause("guild pause requested")
			return controlState(auth)
		case "resume":
			auth.Resume()
			return controlState(auth)
		case "status":
			sv := d.Serving()
			return ctl.Response{
				OK:         true,
				State:      sv.State,
				NodeID:     sv.NodeID,
				Connected:  sv.Connected,
				Models:     sv.Models,
				QueueDepth: sv.Depth,
			}
		}
		return ctl.Response{OK: false, Error: "unknown command " + req.Cmd}
	}
}

// controlState reports where the authority stands after a command.
func controlState(auth *pause.Authority) ctl.Response {
	if auth.Paused() {
		return ctl.Response{
			OK:     true,
			State:  protocol.NodeStatePaused,
			Kind:   auth.Kind().String(),
			Reason: auth.Reason(),
		}
	}
	return ctl.Response{OK: true, State: protocol.NodeStateActive}
}

// socketPath resolves the control socket's location: the explicit
// flag, else the state dir's guild.sock. Manual mode (no state
// dir) has no default — the dial-out-only dev shape owns no path
// until an operator picks one.
func socketPath(controlPath, stateDir string) (string, error) {
	if controlPath != "" {
		return controlPath, nil
	}
	if stateDir != "" {
		return filepath.Join(stateDir, "guild.sock"), nil
	}
	return "", errors.New(
		"no --control and no --state (the default socket is <state dir>/guild.sock)",
	)
}

// legacySocket is the control socket's pre-rename name. The rename
// to guild.sock is #157's; the installer swaps the daemon and the
// CLI together, so this fallback exists for one upgrade cycle only:
// a CLI newer than the daemon it talks to. The state dir and the
// config format are otherwise unchanged.
const legacySocket = "beadle.sock"

// dialPath picks the socket a control client calls: the resolved
// path, or the state dir's legacy name when only that exists — the
// running daemon predates the CLI and still listens there.
func dialPath(resolved, stateDir string) string {
	if stateDir == "" || resolved != filepath.Join(stateDir, "guild.sock") {
		return resolved
	}
	if _, err := os.Stat(resolved); err == nil {
		return resolved
	}
	legacy := filepath.Join(stateDir, legacySocket)
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return resolved
}

// controlCommands are the CLI subcommands that talk to a running
// daemon instead of becoming one: verb → the flags-then-run pair.
// pause/resume are control-socket clients; status is that plus the
// guildhall's account route (#55).
var controlCommands = map[string]func(args []string) int{
	"pause":  func(args []string) int { return runControl("pause", args) },
	"resume": func(args []string) int { return runControl("resume", args) },
	"status": runStatus,
}

// runControl is the CLI half of `guild pause` / `guild resume`:
// speak one command to the daemon's control socket, print the
// state it landed on, and exit. No daemon is a clear error, not a
// hang and not a silence — exit 1, the socket's path named.
func runControl(cmd string, args []string) int {
	fs := flag.NewFlagSet("guild "+cmd, flag.ContinueOnError)
	usage.Set(fs, "guild "+cmd+" --control <socket> --state <dir>")
	stateDir := fs.String(
		"state",
		"",
		"state directory (its guild.sock is the default control socket)",
	)
	controlPath := fs.String(
		"control",
		"",
		"control socket path, overriding --state's default",
	)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	path, err := socketPath(*controlPath, *stateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: %v\n", err)
		return 2
	}
	resp, err := ctl.Call(dialPath(path, *stateDir), cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: %v\n", err)
		return 1
	}
	if !resp.OK {
		fmt.Fprintf(os.Stderr, "guild: %s: %s\n", cmd, resp.Error)
		return 1
	}
	if resp.State == protocol.NodeStatePaused {
		fmt.Fprintf(
			os.Stderr,
			"guild: paused (%s — %s)\n",
			resp.Kind,
			resp.Reason,
		)
	} else {
		fmt.Fprintln(os.Stderr, "guild: active — serving")
	}
	return 0
}

// statusAccount is the ledger half's shape, decoded from the
// guildhall's GET /account/status (#55). Nodes are the page's
// business — the CLI's serving block is the daemon's own, read
// locally.
type statusAccount struct {
	Member   string `json:"member"`
	Balance  int64  `json:"balance"`
	Floor    int64  `json:"floor"`
	Earnings int64  `json:"earnings"`
}

// runStatus is the CLI half of `guild status` (issue #55 — the
// member-facing `guild status`): two halves, one boring report.
// The serving half reads the running daemon's control socket, whose
// answer is the dialer's own Serving — the same derivation the next
// capacity frame carries. The ledger half fetches the member's
// numbers from the guildhall's account route, authenticated with
// this node's token (the credential a linked node holds; the
// member token stays with the member, and #133 keeps the serving
// tokens on the machines that call the OpenAI surface).
// Either half may fail alone — the report prints what it got and
// names what it could not; only both failing is a failed command.
func runStatus(args []string) int {
	fs := flag.NewFlagSet("guild status", flag.ContinueOnError)
	usage.Set(fs, "guild status --guildhall <url> --tokens <path>")
	stateDir := fs.String(
		"state",
		"",
		"state directory (its guild.sock is the default control socket; its "+
			"node.json the ledger half's identity)",
	)
	controlPath := fs.String(
		"control",
		"",
		"control socket path, overriding --state's default",
	)
	guildhall := fs.String(
		"guildhall",
		halladdr.Base(),
		"the guildhall's HTTP base URL (https when it serves TLS)",
	)
	nodeID := fs.String(
		"node",
		"",
		"manual mode: this node's id, with --tokens (phase-0 paste, PROTOCOL.md §2)",
	)
	tokensPath := fs.String(
		"tokens",
		"",
		"manual mode: path to the phase-0 tokens file",
	)
	fs.String("config", "",
		"path to the member config file (#226): its hall fills --guildhall "+
			"when the command line left it alone; default "+
			"$XDG_CONFIG_HOME/guild/config.yaml")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// The config file's hall fills --guildhall when the command line
	// left it alone (#226); the daemon-local flags stay per invocation.
	_, code := overlayMemberConfig(fs, explicitFlags(fs), "guildhall")
	if code != 0 {
		return code
	}

	servingOK, ledgerOK := false, false
	resp, err := statusServing(*controlPath, *stateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: serving: %v\n", err)
	} else {
		printServing(resp)
		servingOK = true
	}
	acct, err := statusLedger(*guildhall, *nodeID, *tokensPath, *stateDir)
	var usage *usageError
	switch {
	case err == nil:
		printAccount(acct)
		ledgerOK = true
	case errors.As(err, &usage):
		// A miscombination of modes is a command-line mistake, like
		// the daemon's own resolveIdentity: exit 2.
		fmt.Fprintf(os.Stderr, "guild: %v\n", err)
		return 2
	case errors.Is(err, errNoIdentity):
		fmt.Fprintf(
			os.Stderr,
			"guild: ledger: no node identity (pass --state, or --node and --tokens) — "+
				"balance, floor, and earnings unavailable\n",
		)
	default:
		fmt.Fprintf(os.Stderr, "guild: ledger: %v\n", err)
	}
	if !servingOK && !ledgerOK {
		return 1
	}
	return 0
}

// statusServing asks the daemon for its serving state over the
// control socket — the same channel `guild pause` speaks, the
// same resolution of --control and --state's default.
func statusServing(controlPath, stateDir string) (ctl.Response, error) {
	path, err := socketPath(controlPath, stateDir)
	if err != nil {
		return ctl.Response{}, err
	}
	resp, err := ctl.Call(dialPath(path, stateDir), "status")
	if err != nil {
		return ctl.Response{}, err
	}
	if !resp.OK {
		return ctl.Response{}, errors.New(resp.Error)
	}
	return resp, nil
}

// statusLedger fetches the member's numbers from the guildhall.
// An identity configured but unusable (a bad tokens file, an
// unlinked state dir) is an error; no identity configured at all
// is errNoIdentity — the half is skipped, not failed.
func statusLedger(
	guildhall, nodeID, tokensPath, stateDir string,
) (statusAccount, error) {
	id, tok, ok, err := statusIdentity(nodeID, tokensPath, stateDir)
	if err != nil {
		return statusAccount{}, err
	}
	if !ok {
		return statusAccount{}, errNoIdentity
	}
	req, err := http.NewRequest(
		http.MethodGet,
		strings.TrimRight(guildhall, "/")+"/account/status",
		nil,
	)
	if err != nil {
		return statusAccount{}, err
	}
	req.Header.Set("X-Guild-Node", id)
	req.Header.Set("Authorization", "GuildNode "+tok)
	// Bounded: a wedged guildhall fails the CLI in 10s, not never
	// (runLink's budget, kept).
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return statusAccount{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return statusAccount{}, fmt.Errorf(
			"%s: %s",
			resp.Status,
			strings.TrimSpace(string(body)),
		)
	}
	var acct statusAccount
	if err := json.Unmarshal(body, &acct); err != nil {
		return statusAccount{}, fmt.Errorf("reply is not account JSON: %w", err)
	}
	return acct, nil
}

// errNoIdentity marks "no identity configured": the ledger half has
// nothing to authenticate with and is skipped with a note, not a
// failure — the serving half stands on its own.
var errNoIdentity = errors.New("no node identity configured")

// statusIdentity resolves the node credential the ledger half
// authenticates with — the same two modes the daemon accepts
// (resolveIdentity), flattened to the id-and-token pair the HTTP
// route wants: the manual pair (--node/--tokens) or the state dir's
// granted identity (node.json, PROTOCOL.md §2).
func statusIdentity(
	nodeID, tokensPath, stateDir string,
) (id, token string, ok bool, err error) {
	manual := nodeID != "" || tokensPath != ""
	switch {
	case manual && stateDir != "":
		return "", "", false, &usageError{
			errors.New(
				"--node/--tokens (manual) and --state (linking) are separate " +
					"modes; pick one",
			),
		}
	case manual:
		if nodeID == "" || tokensPath == "" {
			return "", "", false, &usageError{
				errors.New(
					"--node and --tokens go together (phase-0 manual minting, PROTOCOL.md §2)",
				),
			}
		}
		tok, err := loadToken(tokensPath, nodeID)
		if err != nil {
			return "", "", false, err
		}
		return nodeID, tok, true, nil
	case stateDir != "":
		f, err := creds.Open(filepath.Join(stateDir, "node.json"))
		if err != nil {
			return "", "", false, err
		}
		id, tok, ok := f.Current()
		if !ok {
			return "", "", false, fmt.Errorf(
				"no linked identity in %s (the node has not completed the §2 flow)",
				stateDir,
			)
		}
		return id, tok, true, nil
	default:
		return "", "", false, nil
	}
}

// printServing draws the serving half of the report. Connected
// false means the guildhall cannot hear this node right now — the
// state is still the node's own truth, printed with the fact named.
func printServing(resp ctl.Response) {
	if resp.NodeID != "" {
		fmt.Fprintf(statusOut, "\nnode:     %s\n", resp.NodeID)
	}
	state := resp.State
	if state == "" {
		state = "unknown"
	}
	if !resp.Connected {
		state += " (not connected to the guildhall)"
	}
	fmt.Fprintf(statusOut, "serving:  %s\n", state)
	fmt.Fprintf(statusOut, "models:   %s\n", strings.Join(resp.Models, ", "))
	fmt.Fprintf(statusOut, "queue:    %d jobs\n", resp.QueueDepth)
}

// printAccount draws the ledger half: the member's numbers, the
// balance the journal replays to and the floor the dispatch gate
// enforces — a member below its floor sees both numbers, not an
// error (#55's acceptance).
func printAccount(acct statusAccount) {
	fmt.Fprintf(statusOut, "\nmember:   %s\n", acct.Member)
	fmt.Fprintf(statusOut, "balance:  %d groats\n", acct.Balance)
	fmt.Fprintf(statusOut, "floor:    %d groats\n", acct.Floor)
	fmt.Fprintf(statusOut, "earnings: %d groats\n", acct.Earnings)
}

// statusOut is the status report's writer; a var so tests capture
// the report without a subprocess.
var statusOut io.Writer = os.Stdout

// daemonReport is hello's inventory (PROTOCOL.md §1): the daemon's
// own name and version, the engine build string, and the OS. The
// engine identity is a config fact (engine.Config.Identity —
// "llama.cpp b1234" in production, "mock-engine b0" in dev), not
// something the daemon could measure honestly at runtime; the
// guildhall routes against engine build numbers, so a made-up value
// would poison future routing.
func daemonReport(engineIdentity string) protocol.DaemonReport {
	return protocol.DaemonReport{
		Name:    "guild",
		Version: version,
		Engine:  engineIdentity,
		OS:      runtime.GOOS,
	}
}

// usageError marks a command-line mistake (exit 2), against an
// operational failure like an unreadable file (exit 1).
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }

// loadToken reads this node's token from the phase-0 tokens file
// through identity's loader, so one fixture serves both sides of
// the dial: flat node_id → token values and the entry-object
// shape with member bindings — the guildhall's reads accept both,
// and a node must not choke on a file its guildhall rewrote
// rich. An empty node id or token value is rejected: an empty
// secret would authenticate nothing, and a node that
// auth-fails forever on a bad file should fail at startup
// instead. The value is a bearer secret: never logged.
func loadToken(path, nodeID string) (string, error) {
	if nodeID == "" {
		return "", fmt.Errorf("empty node id")
	}
	store, err := identity.OpenFile(path)
	if err != nil {
		return "", fmt.Errorf("read tokens file: %w", err)
	}
	token, _, ok := store.Lookup(nodeID)
	if !ok || token == "" {
		return "", fmt.Errorf(
			"tokens file %s: no token for node %q",
			path,
			nodeID,
		)
	}
	return token, nil
}

// memberHallBase derives the member CLI's --hall base from the
// daemon's dial URL: the scheme swaps to http/https and the path
// drops whole — the node endpoint may carry a reverse-proxy prefix
// (`wss://host/guildhall/node`), and the member API mounts at the
// host root. A string with no scheme comes back whole; the CLI's
// own refusal is the honest answer to a flag that was never a base.
func memberHallBase(dialURL string) string {
	scheme, rest, ok := strings.Cut(dialURL, "://")
	if !ok {
		return dialURL
	}
	host := rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		host = rest[:i]
	}
	switch scheme {
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	}
	return scheme + "://" + host
}

// showLink is the member-facing half of the §2 flow: the code a
// member approves from the CLI, under their key (#158 — no browser
// opens anywhere in this flow). Printed while the daemon polls, so
// an installer or a human can read the claim id from the log, with
// the hall base the member CLI dials. Codes are human-facing, not
// secrets.
func showLink(code, hall string) {
	fmt.Fprintf(
		os.Stderr,
		"guild: this machine asks to join — approve code %s from a "+
			"machine holding your member token (`guild link approve %s --hall %s`, "+
			"`guild link list` shows every machine asking); waiting\n",
		code,
		code,
		hall,
	)
}
