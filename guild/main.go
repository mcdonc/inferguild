// Command guild is the member-side binary (issue #157): one
// command carries the member verbs and the serving daemon. A
// member who only uses AI installs this one binary and has a way
// to act; a member who serves runs the same command as the daemon.
// One command per side of the wire: guildhall runs the hall, guild
// runs the member. The member verbs (join, attach, address,
// issue, revoke, tab, leaderboard, invite) are ordinary client
// calls to the hall's Bearer API;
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
// (§1.5) — node identity: the identity `guild attach` mints and
// stores under --state (#242; a rejected token is discarded and
// named) — local-first pause (#22): a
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
//
// The command tree lives in cli.go (issue #290): one cobra command
// per verb, the help generated from the declared tree.
package main

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/mcdonc/inferguild/protocol"
	"github.com/spf13/cobra"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

// runDaemon is the daemon proper (`guild serve`): flags in,
// identity and engine config resolved, the pause authority wired
// between the dialer and the engine supervisor, the control socket
// opened, both Run loops started, and the signal-driven shutdown
// waited out. It returns the process's exit code.

// daemonOpts is `guild serve`'s parsed flag line.
type daemonOpts struct {
	guildhallURL   string
	stateDir       string
	enginePath     string
	catalogKeyPath string
	allowedHosts   string
}

// resolveDaemonOpts reads `guild serve`'s flags off the command
// (cli.go declares them) and resolves the state dir's defaults.
func resolveDaemonOpts(cmd *cobra.Command) *daemonOpts {
	guildhallURL, _ := cmd.Flags().GetString("guildhall")
	stateDir, _ := cmd.Flags().GetString("state")
	enginePath, _ := cmd.Flags().GetString("engine")
	catalogKeyPath, _ := cmd.Flags().GetString("catalog-key")
	allowedHosts, _ := cmd.Flags().GetString("allowed-hosts")
	opts := &daemonOpts{
		guildhallURL:   guildhallURL,
		stateDir:       stateDir,
		enginePath:     enginePath,
		catalogKeyPath: catalogKeyPath,
		allowedHosts:   allowedHosts,
	}
	// The state dir is the daemon's whole configuration (#252): an
	// unset engine or catalog-key flag resolves to the state dir's
	// own file — the engine config attach writes and the trust root
	// attach pins. Both stay as overrides: the NixOS module and a
	// hand-run daemon can point anywhere.
	if opts.enginePath == "" {
		opts.enginePath = filepath.Join(opts.stateDir, "engine.json")
	}
	if opts.catalogKeyPath == "" {
		opts.catalogKeyPath = filepath.Join(opts.stateDir, "catalog.pub")
	}
	return opts
}

// daemonBoot resolves what the daemon runs on before any loop
// starts: the RAM-only discipline's core-dump half, the identity
// mode, the engine config, and the verify store — the trust
// boundary (#43, §4) every configured model is gated on. A missing
// pinned key is a startup refusal, not a degraded boot. Code is
// the exit code when a step refuses; the rest of the shape is
// zero then.
type daemonBootBits struct {
	ident  dial.Credentials
	engCfg engineFile
	store  *verify.Store
	code   int
}

func daemonBoot(log *slog.Logger, opts *daemonOpts) daemonBootBits {
	// RAM-only discipline, first thing after the flag check (#23):
	// a core dump is RAM on disk, so disarm it for this process
	// before anything else runs — the engine children inherit the
	// rlimit half; the dumpable half is this process's own (see
	// corelimit_unix.go). Best effort.
	if err := limitCoreDumps(); err != nil {
		log.Warn("guild: core dumps not disarmed", "err", err)
	}
	ident, err := resolveIdentity(opts.stateDir)
	if err != nil {
		log.Error("guild: the node identity", "err", err)
		return daemonBootBits{code: 1}
	}
	engCfg, err := loadEngineConfig(opts.enginePath, opts.allowedHosts)
	if err != nil {
		log.Error("guild: the engine config", "err", err)
		return daemonBootBits{code: 1}
	}
	// The trust boundary (#43, §4): every configured model is gated
	// on the signed catalog before it may load, advertise, or serve.
	// Without a pinned key nothing can verify — a node that cannot
	// verify serves nothing, so a missing key is a startup refusal,
	// not a degraded boot (DESIGN: "the model-ID-is-a-guarantee rule
	// outranks convenience").
	store, err := verify.New(verifierConfig(
		engCfg,
		opts.catalogKeyPath,
		filepath.Join(opts.stateDir, "verify-stamps.json"),
		log,
	))
	if err != nil {
		log.Error("guild: the verify store", "err", err)
		return daemonBootBits{code: 1}
	}
	return daemonBootBits{
		ident:  ident,
		engCfg: engCfg, store: store,
	}
}

func runDaemon(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if showVersion, _ := cmd.Flags().GetBool("version"); showVersion {
		fmt.Println("guild", version)
		return 0
	}
	opts := resolveDaemonOpts(cmd)
	boot := daemonBoot(log, opts)
	if boot.code != 0 {
		return boot.code
	}
	engCfg, store, ident :=
		boot.engCfg, boot.store, boot.ident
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
		// The hold on re-entry (#268): a preemption's auto pause
		// ends on its own only once the machine has been idle for
		// the cooldown, so a reclaim costs a cooldown's worth of
		// advertising.
		PauseCooldown: engCfg.PauseCooldown(),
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
	ctlSrv := startControl(opts.stateDir, auth, d, log)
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

	nodeLabel := "(unidentified — run `guild attach`)"
	if id, _, ok := ident.Current(); ok {
		nodeLabel = id
	}
	log.Info("guild dialing the hall",
		"version", version, "guildhall", opts.guildhallURL,
		"node", nodeLabel, "engine", engCfg.Identity)
	if err := waitShutdown(sig, d, cancel, dialDone, engDone); err != nil {
		log.Error("guild: the daemon stopped with an error", "err", err)
		return 1
	}
	log.Info("guild: shut down")
	return 0
}

// startControl opens the control socket for `guild pause`,
// `guild resume`, and `guild status` — the member's manual reach
// into the running daemon, over a Unix-domain file in the state dir
// (no listening port; the dial-out rule's spirit, kept local). The
// socket is always <state dir>/guild.sock: the one address every
// verb agrees on (#250).
func startControl(
	stateDir string,
	auth *pause.Authority,
	d *dial.Dialer,
	log *slog.Logger,
) *ctl.Server {
	path := socketPath(stateDir)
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

// socketPath resolves the control socket's location: always the
// state dir's guild.sock — the one address every verb agrees on
// (#250).
func socketPath(stateDir string) string {
	return filepath.Join(stateDir, "guild.sock")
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
	if resolved != filepath.Join(stateDir, "guild.sock") {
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

// runControl is the CLI half of `guild pause` / `guild resume`:
// speak one command to the daemon's control socket, print the
// state it landed on, and exit. No daemon is a clear error, not a
// hang and not a silence — exit 1, the socket's path named.
func runControl(
	log *slog.Logger, cmdName string, cmd *cobra.Command, args []string,
) int {
	stateDir, _ := cmd.Flags().GetString("state")
	path := socketPath(stateDir)
	resp, err := ctl.Call(dialPath(path, stateDir), cmdName)
	if err != nil {
		log.Error("guild: the control call failed", "cmd", cmdName, "err", err)
		return 1
	}
	if !resp.OK {
		log.Error("guild: the control call was refused",
			"cmd", cmdName, "error", resp.Error)
		return 1
	}
	if resp.State == protocol.NodeStatePaused {
		log.Info("guild: paused", "kind", resp.Kind, "reason", resp.Reason)
	} else {
		log.Info("guild: active — serving")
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
func runStatus(cmd *cobra.Command, log *slog.Logger, args []string) int {
	// The config file's hall fills --guildhall when the command line
	// left it alone (#226); the daemon-local flags stay per invocation.
	// Read the flags after the overlay so the file's hall is the one
	// that reaches the ledger half.
	_, code := overlayMemberConfig(log, cmd, explicitFlags(cmd), "guildhall")
	if code != 0 {
		return code
	}
	stateDir, _ := cmd.Flags().GetString("state")
	guildhall, _ := cmd.Flags().GetString("guildhall")

	servingOK, ledgerOK := false, false
	resp, err := statusServing(stateDir)
	if err != nil {
		log.Warn("guild: the serving half failed", "err", err)
	} else {
		printServing(resp)
		servingOK = true
	}
	acct, err := statusLedger(guildhall, stateDir)
	var usage *usageError
	switch {
	case err == nil:
		printAccount(acct)
		ledgerOK = true
	case errors.As(err, &usage):
		// A miscombination of modes is a command-line mistake, like
		// the daemon's own resolveIdentity: exit 2.
		log.Error("guild: status", "err", err)
		return 2
	case errors.Is(err, errNoIdentity):
		log.Warn("guild: the ledger half has no node identity — run " +
			"`guild attach`, or pass --state; balance, floor, and " +
			"earnings are unavailable")
	default:
		log.Warn("guild: the ledger half failed", "err", err)
	}
	if !servingOK && !ledgerOK {
		return 1
	}
	return 0
}

// statusServing asks the daemon for its serving state over the
// control socket — the same channel `guild pause` speaks, the same
// state dir's guild.sock.
func statusServing(stateDir string) (ctl.Response, error) {
	path := socketPath(stateDir)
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
// An identity present but unusable (a corrupt node.json) is an
// error; no identity at all is errNoIdentity — the half is
// skipped, not failed.
func statusLedger(
	guildhall, stateDir string,
) (statusAccount, error) {
	id, tok, ok, err := statusIdentity(stateDir)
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
// authenticates with — the state dir's node.json (#250's one
// credential home), flattened to the id-and-token pair the HTTP
// route wants. An empty dir is ok=false: errNoIdentity upstream
// skips the half, it does not fail it.
func statusIdentity(
	stateDir string,
) (id, token string, ok bool, err error) {
	f, err := creds.Open(filepath.Join(stateDir, "node.json"))
	if err != nil {
		return "", "", false, err
	}
	id, token, ok = f.Current()
	if !ok {
		return "", "", false, nil
	}
	return id, token, true, nil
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
