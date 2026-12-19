// Command beadle is the node agent a guild member runs on their own
// machine: it offers spare GPU hours to the guild and streams answers
// back over an outbound connection to the guildhall (see README and
// docs/DESIGN.md).
//
// What exists today (issues #12, #16, #17, #20, #21, #22, #43,
// #55): the guildhall link — hello, capacity advertisement on the
// welcome heartbeat and on change, reconnect with backoff — the
// engine supervisor behind the advertisement (attach mode: the
// member's own engine URL — vLLM, Radiance, llama-server, Ollama;
// guild-built mode: a spawned llama-server per model — health-probed
// and self-benchmarked before the node may say active), job serving: a
// job.start runs against the engine its model resolves to and its
// answer streams back as guild events, with draining on shutdown
// (§1.5) — node identity: a beadle with no token runs the §2 device
// flow (link.request → link.pending → poll → link.granted), stores
// the granted identity under -state, and discards it for relinking
// when the guildhall rejects it — local-first pause (#22): a
// pause authority with two ways in (the member's `beadle pause` /
// `beadle resume` CLI over a Unix-domain control socket, sticky; and
// the contention probe — a single-token generation every ~30s whose
// time-to-first-token collapse is foreign load, auto-resuming when
// probes recover), whose effects stop new jobs, finish in-flight
// work bounded, free VRAM, and advertise `paused` out-of-band —
// `beadle status` (#55, the member-facing `guild status`): the
// member's ledger numbers (balance, floor, earnings) fetched from
// the guildhall's account route with the node's own token, beside
// the serving state read from the daemon's control socket — the
// same derivation the capacity frame carries — and
// verify-before-load (#43, §4's MUSTs): every catalog.update is
// signature-checked against the guild key's pinned public half
// (-catalog-key), every configured model gated on the manifest
// (present, build floor met, every shard sha256'd — fetched when
// missing, cached once per download) before it may load, advertise
// (with the manifest digest, §3), or resolve for a job. No code path
// serves guild-routed traffic from an unverified local file. The
// advertisement is the honest §3 frame: GPU label from the engine's
// own device report or a light OS probe, measured bench, loaded
// models, live queue depth.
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

	"github.com/mcdonc/inferguild/beadle/internal/creds"
	"github.com/mcdonc/inferguild/beadle/internal/ctl"
	"github.com/mcdonc/inferguild/beadle/internal/dial"
	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/beadle/internal/gpu"
	"github.com/mcdonc/inferguild/beadle/internal/jobs"
	"github.com/mcdonc/inferguild/beadle/internal/pause"
	"github.com/mcdonc/inferguild/beadle/internal/verify"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/protocol"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func main() {
	// CLI subcommands first (issues #22, #55): `beadle pause`,
	// `beadle resume`, and `beadle status` are one-shot clients, not
	// the daemon — pause/resume speak to the control socket only;
	// status reads the control socket and the guildhall's account
	// route. None of them dial the guildhall as the daemon would or
	// touch the engine.
	if len(os.Args) > 1 {
		if run, ok := controlCommands[os.Args[1]]; ok {
			os.Exit(run(os.Args[2:]))
		}
	}
	os.Exit(runDaemon())
}

// runDaemon is the beadle proper: flags in, identity and engine
// config resolved, the pause authority wired between the dialer
// and the engine supervisor, the control socket opened, both Run
// loops started, and the signal-driven shutdown waited out. It
// returns the process's exit code.
func runDaemon() int {
	guildhallURL := flag.String("guildhall", "ws://127.0.0.1:8080/node",
		"guildhall /node URL (plain ws:// in dev; TLS is a later subissue)")
	nodeID := flag.String("node", "", "manual mode: this node's id, with -tokens (phase-0 paste, PROTOCOL.md §2)")
	tokensPath := flag.String("tokens", "", "manual mode: path to the phase-0 tokens file (JSON: node_id → token)")
	stateDir := flag.String("state", "", "linking mode: state directory; node.json holds the granted identity (0600)")
	enginePath := flag.String("engine", "dev/engine.json",
		"path to the engine config (JSON: identity, url or command, models)")
	catalogKeyPath := flag.String("catalog-key", "",
		"path to the guild catalog key's public half (PKCS#8/PKIX PEM; the founder pins it where members verify — no key, no model loads: §4's verify-before-load)")
	controlPath := flag.String("control", "", "Unix-domain control socket for beadle pause/resume; default <state dir>/beadle.sock")
	showVersion := flag.Bool("version", false, "print name and version, exit 0")
	flag.Parse()

	if *showVersion {
		fmt.Println("beadle", version)
		return 0
	}
	// RAM-only discipline, first thing after the flag check (#23):
	// a core dump is RAM on disk, so disarm it for this process
	// before anything else runs — the engine children inherit the
	// rlimit half; the dumpable half is this process's own (see
	// corelimit_unix.go). Best effort.
	if err := limitCoreDumps(); err != nil {
		fmt.Fprintf(os.Stderr, "beadle: core dumps not disarmed: %v\n", err)
	}
	token, ident, linking, err := resolveIdentity(*nodeID, *tokensPath, *stateDir)
	if err != nil {
		code := 1
		var usage *usageError
		if errors.As(err, &usage) {
			code = 2
		}
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		return code
	}
	engCfg, err := loadEngineConfig(*enginePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		return 1
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	// The trust boundary (#43, §4): every configured model is gated
	// on the signed catalog before it may load, advertise, or serve.
	// Without a pinned key nothing can verify — a beadle that cannot
	// verify serves nothing, so a missing key is a startup refusal,
	// not a degraded boot (DESIGN: "the model-ID-is-a-guarantee rule
	// outranks convenience").
	store, err := verify.New(verify.Config{
		KeyPath:  *catalogKeyPath,
		Build:    verify.ParseEngineBuild(engCfg.Identity),
		Attached: engCfg.URL != "", // #83: engine_build_min floors guild-built nodes only
		Models:   modelLocations(engCfg),
		Log:      log,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		return 1
	}

	auth := pause.New(log)
	sup := engine.New(engine.Config{
		Identity: engCfg.Identity,
		URL:      engCfg.URL,
		Command:  engCfg.Command,
		Models:   engCfg.Models,
		Parallel: engCfg.Parallel, // #82: the attach engine's concurrency, the no-/slots fallback
		GPUProbe: gpu.OS,          // §3's gpu object: engine device, OS label, honest VRAM
		Verifier: store,           // #43: no verified manifest, no load, no advertisement, no job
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
		ReloadInterval:    engCfg.ReloadInterval(),
	})
	// The job half (§5): each job.start resolves its model to the
	// engine endpoint serving it — the supervisor's map — and its
	// answer becomes guild stream events. The advertisement's
	// queue.depth is the session's live job count, stamped per
	// frame where the count lives (dial.session).
	runner := jobs.New(jobs.Config{Resolve: sup.EngineURL, Log: log})
	cfg := dial.Config{
		URL:         *guildhallURL,
		NodeID:      *nodeID,
		Token:       token,
		Credentials: ident,
		Daemon:      daemonReport(engCfg.Identity),
		Capacity:    sup.Capacity,
		Jobs:        runner.Run,
		// The catalog gate (#43): every catalog.update is signature-
		// checked against the pinned guild key, then every model's
		// shards re-verified (cached) — the store's moves drive the
		// engine's gates.
		Catalog: store.SetCatalog,
		// The session consults the authority twice (#22): the
		// advertisement's paused state and the job.start rejection.
		Paused: auth.Paused,
		Log:    log,
	}
	if linking {
		cfg.OnLinkPending = showLink
	}
	d := dial.New(cfg)
	// The pause effects, in the order issue #22 states them: the
	// paused advertisement leaves within moments (the on-change
	// poke, ahead of the effects' own drain), jobs that raced the
	// flip are rejected, in-flight work finishes bounded, then the
	// engine children stop. Resume reverses it: jobs run again, the
	// children reload, and the startup path re-proves the node
	// before it may say active.
	wirePause(auth, d, sup, engCfg.PauseDrain())
	// The control socket: beadle pause/resume/status reach the
	// daemon here. No path means no channel — the log says what is
	// missing.
	ctlSrv := startControl(*controlPath, *stateDir, auth, d, log)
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

	as := *nodeID
	if linking {
		as = "(unlinked — device flow, PROTOCOL.md §2)"
	}
	fmt.Fprintf(os.Stderr, "beadle %s linking to %s as %s (engine %s)\n",
		version, *guildhallURL, as, engCfg.Identity)
	if err := waitShutdown(sig, d, cancel, dialDone, engDone); err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		return 1
	}
	fmt.Fprintln(os.Stderr, "beadle: shut down")
	return 0
}

// waitShutdown owns main's exit. Each Run's outcome is forwarded
// as it lands: a Run that returns on its own is a configuration
// error (both loops otherwise run until cancelled), and it must
// cancel the other side at once — the dialer never returns while
// it is healthy, so waiting for both before acting would hang the
// exit path.
//
// A signal drains (§1.5): the dialer advertises draining, rejects
// new jobs, and finishes its in-flight ones — the engine stays up
// until the dialer is done, because those jobs generate on it; only
// then does cancel() stop the supervisor (which kills its children).
// The bound keeps a wedged drain from hanging the exit.
func waitShutdown(sig <-chan os.Signal, d drainer, cancel context.CancelFunc, dialDone, engDone <-chan error) error {
	results := make(chan error, 2)
	for _, ch := range []<-chan error{engDone} {
		go func(ch <-chan error) { results <- <-ch }(ch)
	}

	remaining := 1 // the engine; the dialer is waited for directly
	var firstErr error
	var timeout <-chan time.Time
	for remaining > 0 {
		select {
		case err := <-dialDone:
			// The dialer is gone — drained after a signal (nil), or
			// failed on its own. Either way the engine has nothing
			// left to serve: stop it.
			if err != nil && !errors.Is(err, context.Canceled) && firstErr == nil {
				firstErr = err
			}
			cancel()
		case err := <-results:
			remaining--
			if err != nil && !errors.Is(err, context.Canceled) && firstErr == nil {
				firstErr = err
				cancel()
				timeout = time.After(10 * time.Second)
			}
		case <-sig:
			// §1.5: drain, don't drop. The bound covers a drain that
			// cannot finish; past it the engine dies with the dialer.
			d.Drain()
			sig = nil // swallow later signals; draining from here
			timeout = time.After(dial.DefaultDrainWait + 5*time.Second)
		case <-timeout:
			if firstErr != nil {
				return firstErr
			}
			return fmt.Errorf("shutdown timed out with %d component(s) still running", remaining+1)
		}
	}
	return firstErr
}

// drainer is what a signal does to the dialer (§1.5): ask it to
// drain. An interface so waitShutdown's test can observe the ask
// without a live guildhall.
type drainer interface {
	Drain()
}

// wirePause installs the pause authority's effects (#22): what a
// transition does to the dialer's job path and the engine
// supervisor. A pause pokes the advertisement first — §1.3's
// on-change half, so `paused` reaches the guildhall within moments
// and any job.start that raced the flip is rejected — then waits
// (bounded by drainWait, the grace period) for in-flight jobs, then
// stops the engine children (VRAM freed). A resume opens the job
// gate, reloads the children, and lets the supervisor's startup
// path re-prove the node before the advertisement may say active
// again. Auto pauses carry the probe's reason and auto flag, so
// the supervisor knows to keep measuring; manual pauses park the
// probe (stickiness).
func wirePause(auth *pause.Authority, d *dial.Dialer, sup *engine.Supervisor, drainWait time.Duration) {
	if drainWait <= 0 {
		drainWait = dial.DefaultDrainWait
	}
	auth.SetEffects(func(k pause.Kind, reason string) {
		if k == pause.KindActive {
			d.ResumeJobs()
			sup.Resume()
			return
		}
		d.Notify()
		d.PauseJobs(drainWait)
		sup.Pause(reason, k == pause.KindAuto)
	})
}

// startControl opens the control socket for `beadle pause`,
// `beadle resume`, and `beadle status` — the member's manual reach
// into the running daemon, over a Unix-domain file in the state dir
// (no listening port; the dial-out rule's spirit, kept local). A
// nil return with no error means no path was configured, which the
// log names: the manual-mode dev shape has no state dir, and a
// member who wants pause there passes -control.
func startControl(controlPath, stateDir string, auth *pause.Authority, d *dial.Dialer, log *slog.Logger) *ctl.Server {
	path, err := socketPath(controlPath, stateDir)
	if err != nil {
		log.Info("no control socket; beadle pause needs -control or -state",
			"err", err)
		return nil
	}
	srv, err := ctl.Listen(path, log, controlHandler(auth, d))
	if err != nil {
		log.Error("control socket failed; beadle pause will not work",
			"path", path, "err", err)
		return nil
	}
	log.Info("control socket listening", "path", path)
	return srv
}

// controlHandler answers the CLI's commands: pause and resume hit
// the authority, and every answer reports the state the authority
// landed on. The effects (the drain, the children) run inside the
// call — the CLI's reply arrives when the transition is done, which
// is what a member typing `beadle pause` wants to know. Status
// (#55) reads the dialer's Serving — the same derivation the next
// capacity frame carries, never a second opinion — and answers at
// once (no drain runs behind it).
func controlHandler(auth *pause.Authority, d *dial.Dialer) func(ctl.Request) ctl.Response {
	return func(req ctl.Request) ctl.Response {
		switch req.Cmd {
		case "pause":
			auth.Pause("beadle pause requested")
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
// flag, else the state dir's beadle.sock. Manual mode (no state
// dir) has no default — the dial-out-only dev shape owns no path
// until an operator picks one.
func socketPath(controlPath, stateDir string) (string, error) {
	if controlPath != "" {
		return controlPath, nil
	}
	if stateDir != "" {
		return filepath.Join(stateDir, "beadle.sock"), nil
	}
	return "", errors.New("no -control and no -state (the default socket is <state dir>/beadle.sock)")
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

// runControl is the CLI half of `beadle pause` / `beadle resume`:
// speak one command to the daemon's control socket, print the
// state it landed on, and exit. No daemon is a clear error, not a
// hang and not a silence — exit 1, the socket's path named.
func runControl(cmd string, args []string) int {
	fs := flag.NewFlagSet("beadle "+cmd, flag.ContinueOnError)
	stateDir := fs.String("state", "", "state directory (its beadle.sock is the default control socket)")
	controlPath := fs.String("control", "", "control socket path, overriding -state's default")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	path, err := socketPath(*controlPath, *stateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		return 2
	}
	resp, err := ctl.Call(path, cmd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		return 1
	}
	if !resp.OK {
		fmt.Fprintf(os.Stderr, "beadle: %s: %s\n", cmd, resp.Error)
		return 1
	}
	if resp.State == protocol.NodeStatePaused {
		fmt.Fprintf(os.Stderr, "beadle: paused (%s — %s)\n", resp.Kind, resp.Reason)
	} else {
		fmt.Fprintln(os.Stderr, "beadle: active — serving")
	}
	return 0
}

// statusAccount is the ledger half's shape, decoded from the
// guildhall's GET /account/status (#55). Nodes are the page's
// business — the CLI's serving block is the beadle's own, read
// locally.
type statusAccount struct {
	Member   string `json:"member"`
	Balance  int64  `json:"balance"`
	Floor    int64  `json:"floor"`
	Earnings int64  `json:"earnings"`
}

// runStatus is the CLI half of `beadle status` (issue #55 — the
// member-facing `guild status`): two halves, one boring report.
// The serving half reads the running daemon's control socket, whose
// answer is the dialer's own Serving — the same derivation the next
// capacity frame carries. The ledger half fetches the member's
// numbers from the guildhall's account route, authenticated with
// this node's token (the credential a linked node holds; the
// member key stays on the machines that call the OpenAI surface).
// Either half may fail alone — the report prints what it got and
// names what it could not; only both failing is a failed command.
func runStatus(args []string) int {
	fs := flag.NewFlagSet("beadle status", flag.ContinueOnError)
	stateDir := fs.String("state", "", "state directory (its beadle.sock is the default control socket; its node.json the ledger half's identity)")
	controlPath := fs.String("control", "", "control socket path, overriding -state's default")
	guildhall := fs.String("guildhall", "http://127.0.0.1:8080", "the guildhall's HTTP base URL (https when it serves TLS)")
	nodeID := fs.String("node", "", "manual mode: this node's id, with -tokens (phase-0 paste, PROTOCOL.md §2)")
	tokensPath := fs.String("tokens", "", "manual mode: path to the phase-0 tokens file")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	servingOK, ledgerOK := false, false
	resp, err := statusServing(*controlPath, *stateDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "beadle: serving: %v\n", err)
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
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		return 2
	case errors.Is(err, errNoIdentity):
		fmt.Fprintf(os.Stderr, "beadle: ledger: no node identity (pass -state, or -node and -tokens) — balance, floor, and earnings unavailable\n")
	default:
		fmt.Fprintf(os.Stderr, "beadle: ledger: %v\n", err)
	}
	if !servingOK && !ledgerOK {
		return 1
	}
	return 0
}

// statusServing asks the daemon for its serving state over the
// control socket — the same channel `beadle pause` speaks, the
// same resolution of -control and -state's default.
func statusServing(controlPath, stateDir string) (ctl.Response, error) {
	path, err := socketPath(controlPath, stateDir)
	if err != nil {
		return ctl.Response{}, err
	}
	resp, err := ctl.Call(path, "status")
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
func statusLedger(guildhall, nodeID, tokensPath, stateDir string) (statusAccount, error) {
	id, tok, ok, err := statusIdentity(nodeID, tokensPath, stateDir)
	if err != nil {
		return statusAccount{}, err
	}
	if !ok {
		return statusAccount{}, errNoIdentity
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(guildhall, "/")+"/account/status", nil)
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
		return statusAccount{}, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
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
// route wants: the manual pair (-node/-tokens) or the state dir's
// granted identity (node.json, PROTOCOL.md §2).
func statusIdentity(nodeID, tokensPath, stateDir string) (id, token string, ok bool, err error) {
	manual := nodeID != "" || tokensPath != ""
	switch {
	case manual && stateDir != "":
		return "", "", false, &usageError{errors.New("-node/-tokens (manual) and -state (linking) are separate modes; pick one")}
	case manual:
		if nodeID == "" || tokensPath == "" {
			return "", "", false, &usageError{errors.New("-node and -tokens go together (phase-0 manual minting, PROTOCOL.md §2)")}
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
			return "", "", false, fmt.Errorf("no linked identity in %s (the node has not completed the §2 flow)", stateDir)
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
// something the beadle could measure honestly at runtime; the
// guildhall routes against engine build numbers, so a made-up value
// would poison future routing.
func daemonReport(engineIdentity string) protocol.DaemonReport {
	return protocol.DaemonReport{
		Name:    "beadle",
		Version: version,
		Engine:  engineIdentity,
		OS:      runtime.GOOS,
	}
}

// usageError marks a command-line mistake (exit 2), against an
// operational failure like an unreadable file (exit 1).
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }

// resolveIdentity picks the credential mode, exactly one: the manual
// pair (-node/-tokens, the phase-0 paste) or the state-dir identity
// (-state, PROTOCOL.md §2's device flow). For the manual pair it
// returns the token and nil Credentials — main hands the pair to
// dial.Config directly, so dial.New builds the exempt Static and the
// auth_failed-clearing branch never sees it (review finding #1). For
// linking mode it returns the stored identity, whose Current()==false
// starts the flow. linking reports whether the identity can run the
// flow (the state-dir kind — the manual pair has nothing to link
// with).
func resolveIdentity(nodeID, tokensPath, stateDir string) (token string, stored dial.Credentials, linking bool, err error) {
	manual := nodeID != "" || tokensPath != ""
	switch {
	case manual && stateDir != "":
		return "", nil, false, &usageError{fmt.Errorf(
			"-node/-tokens (manual) and -state (linking) are separate modes; pick one")}
	case manual:
		if nodeID == "" || tokensPath == "" {
			return "", nil, false, &usageError{fmt.Errorf(
				"-node and -tokens go together (phase-0 manual minting, PROTOCOL.md §2)")}
		}
		token, err := loadToken(tokensPath, nodeID)
		if err != nil {
			return "", nil, false, err
		}
		return token, nil, false, nil
	case stateDir != "":
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return "", nil, false, fmt.Errorf("state dir: %w", err)
		}
		ident, err := creds.Open(filepath.Join(stateDir, "node.json"))
		if err != nil {
			return "", nil, false, err
		}
		return "", ident, true, nil
	default:
		return "", nil, false, &usageError{fmt.Errorf(
			"requires -node and -tokens (manual, phase-0) or -state (linking, PROTOCOL.md §2)")}
	}
}

// loadToken reads this node's token from the phase-0 tokens file
// through identity's loader, so one fixture serves both sides of
// the dial: flat node_id → token values and the entry-object
// shape with member bindings — the guildhall's reads accept both,
// and a beadle must not choke on a file its guildhall rewrote
// rich. An empty node id or token value is rejected: an empty
// secret would authenticate nothing, and a beadle that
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
		return "", fmt.Errorf("tokens file %s: no token for node %q", path, nodeID)
	}
	return token, nil
}

// engineFile is the on-disk half of engine.Config: the parts an
// operator writes down — identity, the external engine URLs or the
// engine command, the static phase-0 model list, and the
// local-first knobs (issue #22's config task: probe cadence,
// thresholds, grace period — every value optional, zero or absent
// meaning the honest default). The URL half is a map (#81): a
// shared top-level url that attached models resolve to, a per-model
// url for engines that serve one model per process, either or both. The runtime half — defaults,
// timings, endpoint derivation — is engine.Config's own, at Run:
// here the goal is a file a member can read and edit without
// learning the Go types.
type engineFile struct {
	Identity string             `json:"identity"`
	URL      string             `json:"url"`
	Command  []string           `json:"command"`
	Models   []engine.ModelSpec `json:"models"`

	// Parallel is attach mode's engine-level concurrency (#82): the
	// slots_free the advertisement carries when the engine speaks no
	// /slots (vLLM has no such endpoint). Optional; the default is
	// one slot. A command-mode config must not set it — there each
	// child sizes itself with its model's parallel.
	Parallel int `json:"parallel"`

	// Local-first knobs (issue #22), all optional. Durations are
	// seconds because an operator writes "30", not "30000000000".
	ProbeIntervalS    float64 `json:"probe_interval_s"`    // probe cadence; default 30
	ProbeCollapse     float64 `json:"probe_collapse"`      // N× baseline; default 4
	ProbeFloorMS      int     `json:"probe_floor_ms"`      // absolute floor; default 250
	ProbeRecoverCount int     `json:"probe_recover_count"` // K clean probes; default 2
	ReloadIntervalS   float64 `json:"reload_interval_s"`   // spawn-mode reload attempts; default 30
	PauseDrainS       float64 `json:"pause_drain_s"`       // in-flight grace period; default 10
}

// ProbeInterval is the probe cadence as a duration (0 = default).
func (f engineFile) ProbeInterval() time.Duration {
	return time.Duration(f.ProbeIntervalS * float64(time.Second))
}

// ProbeFloor is the collapse floor as a duration (0 = default).
func (f engineFile) ProbeFloor() time.Duration {
	return time.Duration(f.ProbeFloorMS) * time.Millisecond
}

// ReloadInterval is the reload-attempt cadence (0 = default).
func (f engineFile) ReloadInterval() time.Duration {
	return time.Duration(f.ReloadIntervalS * float64(time.Second))
}

// PauseDrain is the pause effects' in-flight grace period (0 =
// the dialer's default).
func (f engineFile) PauseDrain() time.Duration {
	return time.Duration(f.PauseDrainS * float64(time.Second))
}

// loadEngineConfig reads and sanity-checks the engine config — the
// misconfigurations an operator should hear about at startup, not
// mid-dial: a missing identity, neither engine mode, both at once,
// no models (url mode; the installer's fresh spawn-mode config may
// carry none until models are provisioned, #54).
func loadEngineConfig(path string) (engineFile, error) {
	var cfg engineFile
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read engine config: %w", err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("parse engine config %s: %w", path, err)
	}
	if err := cfg.checkModes(path); err != nil {
		return cfg, err
	}
	if err := cfg.validateModels(path); err != nil {
		return cfg, err
	}
	if err := cfg.validateLocalFirst(path); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// checkModes refuses the engine-mode misconfigurations: the shapes
// that can never boot, plus attach mode's own knob rules (#82).
// The modes read the map (#81): a shared url or any model naming
// its own is attach mode.
func (f engineFile) checkModes(path string) error {
	switch {
	case f.Identity == "":
		return fmt.Errorf("engine config %s: no identity (hello.daemon.engine must be honest)", path)
	case !f.urlMode() && len(f.Command) == 0:
		return fmt.Errorf("engine config %s: neither url nor command", path)
	case f.urlMode() && len(f.Command) > 0:
		return fmt.Errorf("engine config %s: url and command are mutually exclusive", path)
	case f.urlMode() && len(f.Models) == 0:
		return fmt.Errorf("engine config %s: no models", path)
	case f.Parallel < 0:
		return fmt.Errorf("engine config %s: parallel %d is negative", path, f.Parallel)
	case !f.urlMode() && f.Parallel != 0:
		return fmt.Errorf("engine config %s: parallel is attach mode's knob (the engine's slots, #82) — command mode sizes each child with its model's parallel", path)
	}
	if f.urlMode() {
		for i, m := range f.Models {
			if m.Parallel != 0 {
				return fmt.Errorf("engine config %s: model %d (%q) sets parallel — attach slots are the engine's (#82): set parallel at the config's top level, not on the model", path, i, m.ID)
			}
		}
	}
	return nil
}

// validateModels checks the file's model list: every model has a
// unique id, a URL in attach mode (its own or the shared one, #81's
// map — an id that resolves to neither is unprovable), and a
// coherent verification lane (checkLanes).
func (f engineFile) validateModels(path string) error {
	attach := f.urlMode()
	seen := map[string]bool{}
	for i, m := range f.Models {
		if m.ID == "" {
			return fmt.Errorf("engine config %s: model %d without an id", path, i)
		}
		if seen[m.ID] {
			return fmt.Errorf("engine config %s: duplicate model id %q", path, m.ID)
		}
		seen[m.ID] = true
		if attach && m.URL == "" && f.URL == "" {
			return fmt.Errorf("engine config %s: model %q names no url and the config has no shared one — the map needs one or the other (#81)", path, m.ID)
		}
		if err := f.checkLanes(m, path); err != nil {
			return err
		}
	}
	return nil
}

// urlMode reports attach mode at file level: a shared top-level
// url or any model naming its own (#81's map). Spawn mode is the
// complement, and checkModes refuses the mixes.
func (f engineFile) urlMode() bool {
	if f.URL != "" {
		return true
	}
	for _, m := range f.Models {
		if m.URL != "" {
			return true
		}
	}
	return false
}

// checkLanes refuses the verification lanes' mix-ups (#43): spawn
// mode anchors its shards at the weights path; the external-engine
// lane hashes a local source file in place of a manifest-URL
// download. A source beside a path is the mix-up — the real fetch
// would be silently ignored. Spawn mode's neither-nor still refuses
// here: with no base and no source the verifier would fetch every
// pass into whatever the empty destination resolves to, so the
// refusal is loud at startup. URL mode's neither-nor is attach mode
// (the engine holds the weights) and boots; its models verify at the
// declared rung (#84), never fetched.
func (f engineFile) checkLanes(m engine.ModelSpec, path string) error {
	if m.Source != "" && m.Path != "" {
		return fmt.Errorf("engine config %s: model %q names source %q beside a weights path — the local source stub is the external-engine lane's; spawn mode fetches from the manifest url", path, m.ID, m.Source)
	}
	if m.Source == "" && m.Path == "" {
		if !f.urlMode() {
			return fmt.Errorf("engine config %s: model %q names neither path nor source — there is nothing on disk to verify against", path, m.ID)
		}
		// Attach mode: the engine holds the weights, so no local
		// artifact exists. Nothing is fetched or hashed for such a
		// model — the catalog's word is the whole claim, the model
		// advertises at the declared rung (#84), and the guildhall's
		// policy floor decides whether it routes.
	}
	return nil
}

// modelLocations translates the engine config's model list into
// the verifier's on-disk locations (#43): the weights path anchors
// the shard directory (spawn mode), the local source stands in for
// the manifest URL (the external-engine lane — the mock serves no
// weights, so dev hashes a real local file instead), and a
// path-less model in URL mode is attached — the engine holds the
// weights, the verifier holds nothing. Attached reads the map
// (#81): the model's own url makes it attached as surely as the
// shared one.
func modelLocations(f engineFile) []verify.ModelLoc {
	locs := make([]verify.ModelLoc, 0, len(f.Models))
	for _, m := range f.Models {
		locs = append(locs, verify.ModelLoc{
			ID:       m.ID,
			Base:     m.Path,
			Source:   m.Source,
			Attached: f.urlMode() && m.Path == "" && m.Source == "",
		})
	}
	return locs
}

// validateLocalFirst refuses the nonsensical local-first knobs at
// startup, not mid-pause: negative anything, a collapse factor at
// or below 1 (every probe would read as collapsed), a recovery
// count below 1 (recovery would fire on a probe that never
// happened).
func (f engineFile) validateLocalFirst(path string) error {
	switch {
	case f.ProbeIntervalS < 0 || f.ReloadIntervalS < 0 || f.PauseDrainS < 0 || f.ProbeFloorMS < 0:
		return fmt.Errorf("engine config %s: local-first timings must be zero (default) or positive", path)
	case f.ProbeCollapse < 0 || (f.ProbeCollapse > 0 && f.ProbeCollapse <= 1):
		return fmt.Errorf("engine config %s: probe_collapse must exceed 1 (zero = the default)", path)
	case f.ProbeRecoverCount < 0 || (f.ProbeRecoverCount > 0 && f.ProbeRecoverCount < 1):
		return fmt.Errorf("engine config %s: probe_recover_count must be at least 1 (zero = the default)", path)
	case f.PauseDrainS > maxPauseDrainS:
		return fmt.Errorf("engine config %s: pause_drain_s must be at most %ds — the CLI's reply budget (ctl.ResponseTimeout) is 30s, and a grace period past it answers `beadle pause` with a timeout while the daemon does exactly what it was configured to do", path, maxPauseDrainS)
	}
	return nil
}

// maxPauseDrainS bounds pause_drain_s against the control channel's
// reply budget: the CLI waits for the transition's effects (the
// drain included), so the two must stay related.
const maxPauseDrainS = 25

// showLink is the member-facing half of the §2 flow: the URL a
// member approves this node at, printed while the beadle polls.
// Codes and URLs are human-facing, not secrets.
func showLink(code, url string) {
	fmt.Fprintf(os.Stderr, "beadle: link this node — a member approves at %s (code %s); waiting\n", url, code)
}
