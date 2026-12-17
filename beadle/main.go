// Command beadle is the node agent a guild member runs on their own
// machine: it offers spare GPU hours to the guild and streams answers
// back over an outbound connection to the guildhall (see README and
// docs/DESIGN.md).
//
// What exists today (issues #12, #16, #17, #20, #21): the guildhall
// link — hello, capacity advertisement on the welcome heartbeat and
// on change, reconnect with backoff — the engine supervisor behind
// the advertisement (an external engine URL in dev, a spawned
// llama-server per model otherwise, health-probed and
// self-benchmarked before the node may say active), job serving: a
// job.start runs against the engine its model resolves to and its
// answer streams back as guild events, with draining on shutdown
// (§1.5) — and node identity: a beadle with no token runs the §2
// device flow (link.request → link.pending → poll → link.granted),
// stores the granted identity under -state, and discards it for
// relinking when the guildhall rejects it. The advertisement is
// the honest §3 frame: GPU label from the engine's own device
// report or a light OS probe, measured bench, loaded models, live
// queue depth.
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
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/creds"
	"github.com/mcdonc/inferguild/beadle/internal/dial"
	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/beadle/internal/gpu"
	"github.com/mcdonc/inferguild/beadle/internal/jobs"
	"github.com/mcdonc/inferguild/protocol"
)

// version is stamped at build time by the Makefile via
// -ldflags "-X main.version=...". "dev" marks an unstamped build.
var version = "dev"

func main() {
	guildhallURL := flag.String("guildhall", "ws://127.0.0.1:8080/node",
		"guildhall /node URL (plain ws:// in dev; TLS is a later subissue)")
	nodeID := flag.String("node", "", "manual mode: this node's id, with -tokens (phase-0 paste, PROTOCOL.md §2)")
	tokensPath := flag.String("tokens", "", "manual mode: path to the phase-0 tokens file (JSON: node_id → token)")
	stateDir := flag.String("state", "", "linking mode: state directory; node.json holds the granted identity (0600)")
	enginePath := flag.String("engine", "dev/engine.json",
		"path to the engine config (JSON: identity, url or command, models)")
	showVersion := flag.Bool("version", false, "print name and version, exit 0")
	flag.Parse()

	if *showVersion {
		fmt.Println("beadle", version)
		return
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
		os.Exit(code)
	}
	engCfg, err := loadEngineConfig(*enginePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "beadle: %v\n", err)
		os.Exit(1)
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	sup := engine.New(engine.Config{
		Identity: engCfg.Identity,
		URL:      engCfg.URL,
		Command:  engCfg.Command,
		Models:   engCfg.Models,
		GPUProbe: gpu.OS, // §3's gpu object: engine device, OS label, honest VRAM
		Log:      log,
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
		Log:         log,
	}
	if linking {
		cfg.OnLinkPending = showLink
	}
	d := dial.New(cfg)
	// §1.3's "and on change": the supervisor's snapshot flips (a
	// health flip, a new benchmark rate) become out-of-band
	// advertisements through the dialer's poke.
	go func() {
		for range sup.Changes() {
			d.Notify()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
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
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "beadle: shut down")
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

// loadToken reads this node's token from the phase-0 tokens file —
// the same JSON object of node_id → token the guildhall reads, so
// one dev fixture serves both sides. An empty node id or token value
// is rejected: an empty secret would authenticate nothing, and a
// beadle that auth-fails forever on a bad file should fail at
// startup instead. The value is a bearer secret: never logged.
func loadToken(path, nodeID string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read tokens file: %w", err)
	}
	var tokens map[string]string
	if err := json.Unmarshal(b, &tokens); err != nil {
		return "", fmt.Errorf("parse tokens file %s: %w", path, err)
	}
	if nodeID == "" {
		return "", fmt.Errorf("empty node id")
	}
	token, ok := tokens[nodeID]
	if !ok || token == "" {
		return "", fmt.Errorf("tokens file %s: no token for node %q", path, nodeID)
	}
	return token, nil
}

// engineFile is the on-disk half of engine.Config: the parts an
// operator writes down — identity, the external engine URL or the
// engine command, and the static phase-0 model list. The runtime
// half — defaults, timings, endpoint derivation — is engine.Config's
// own, at Run: here the goal is a file a member can read and edit
// without learning the Go types.
type engineFile struct {
	Identity string             `json:"identity"`
	URL      string             `json:"url"`
	Command  []string           `json:"command"`
	Models   []engine.ModelSpec `json:"models"`
}

// loadEngineConfig reads and sanity-checks the engine config — the
// misconfigurations an operator should hear about at startup, not
// mid-dial: a missing identity, neither engine mode, both at once,
// no models.
func loadEngineConfig(path string) (engineFile, error) {
	var cfg engineFile
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read engine config: %w", err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("parse engine config %s: %w", path, err)
	}
	switch {
	case cfg.Identity == "":
		return cfg, fmt.Errorf("engine config %s: no identity (hello.daemon.engine must be honest)", path)
	case cfg.URL == "" && len(cfg.Command) == 0:
		return cfg, fmt.Errorf("engine config %s: neither url nor command", path)
	case cfg.URL != "" && len(cfg.Command) > 0:
		return cfg, fmt.Errorf("engine config %s: url and command are mutually exclusive", path)
	case len(cfg.Models) == 0:
		return cfg, fmt.Errorf("engine config %s: no models", path)
	}
	for _, m := range cfg.Models {
		if m.ID == "" {
			return cfg, fmt.Errorf("engine config %s: model without an id", path)
		}
	}
	return cfg, nil
}

// showLink is the member-facing half of the §2 flow: the URL a
// member approves this node at, printed while the beadle polls.
// Codes and URLs are human-facing, not secrets.
func showLink(code, url string) {
	fmt.Fprintf(os.Stderr, "beadle: link this node — a member approves at %s (code %s); waiting\n", url, code)
}
