// Package engine supervises the beadle's inference engine: a local
// OpenAI-compatible inference server — llama.cpp's llama-server in
// production, the mock engine in development. The beadle wraps the
// class, not the instance (DESIGN: node anatomy), so the supervisor
// runs in one of two shapes, selected by config:
//
//   - URL: attach mode — the member's own engine, already running
//     (vLLM, Radiance, llama-server, Ollama; the mock engine in
//     development). Health is probed; the process is someone else's.
//     The model→URL map (#81) covers both attached shapes: a model
//     per engine process (vLLM — several base URLs) and several ids
//     behind one port (Radiance's swap-on-demand fleet).
//   - Command: an engine the beadle spawns and owns — one child
//     process per loaded model on 127.0.0.1 (node anatomy: N engine
//     processes, M slots each), restarted on exit with capped
//     backoff, reaped on shutdown.
//
// One advertisement comes out of either shape. The supervisor's
// word is health, in two depths: the shallow probe (GET /health,
// GET /slots — the engine's own slot reporting is the admission
// signal §3 names; an engine that speaks no /slots advertises its
// configured concurrency, #82) and the self-benchmark — a timed short
// generation through the engine, DESIGN's "gates on a
// self-benchmark, not the nameplate". Both must pass before the
// node may advertise active; a broken engine flips the node to
// unhealthy and alerts the member instead of failing mid-job. The
// advertisement's GPU label is assembled the same way — the
// engine's own device report where it offers one, a probe over OS
// facts otherwise — never a nameplate guess (#21); queue.depth is
// stamped by the dialer's session per frame, from its own job
// book. The engine never links in: no cgo, the beadle stays a
// static binary (DESIGN: engine distribution).
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/gpu"
	"github.com/mcdonc/inferguild/protocol"
)

// Defaults. Health every 5s; the self-benchmark every 10 minutes (a
// benchmark is real work on the member's GPU, not something to
// repeat per heartbeat); child restart on the dial's own house
// schedule (1s → 30s, PROTOCOL.md Conventions); each HTTP request
// bounded by RequestTimeout. Every one is injectable through
// Config so tests run in milliseconds.
const (
	DefaultHealthInterval    = 5 * time.Second
	DefaultBenchInterval     = 10 * time.Minute
	DefaultRestartMinBackoff = 1 * time.Second
	DefaultRestartMaxBackoff = 30 * time.Second
	DefaultRequestTimeout    = 10 * time.Second
	DefaultBenchTimeout      = 60 * time.Second
	DefaultStableUptime      = time.Minute

	// Contention-probe defaults (issue #22): a single-token
	// generation every 30s while serving, a collapse judged at 4×
	// the learned time-to-first-token baseline (with an absolute
	// floor, so a sub-millisecond baseline cannot make noise read
	// as collapse), recovery after 2 consecutive clean probes, and
	// a reload attempt every 30s while auto-paused — the "reload in
	// 30–120s" shape DESIGN states.
	DefaultProbeInterval     = 30 * time.Second
	DefaultProbeCollapse     = 4.0
	DefaultProbeFloor        = 250 * time.Millisecond
	DefaultProbeRecoverCount = 2
	DefaultProbeTimeout      = 10 * time.Second
	DefaultReloadInterval    = 30 * time.Second
)

// Verifier is the catalog-verification gate (#43, PROTOCOL.md §4):
// the beadle's half of the trust boundary. Every path that would
// load, advertise, or serve a model consults it, and every answer
// is fail-closed — an unverified model is never advertised, never
// spawned, never resolvable for a job, whatever the engine's own
// health says. verify.Store implements it; the interface is local
// so this package keeps no import of the verifier (the same shape
// as hub.Catalog).
type Verifier interface {
	// Verified reports model's verification: the manifest digest the
	// advertisement carries (§3's models[].digest) and the weights
	// path the child loads. Pure cache read — the heartbeat calls it
	// every few seconds, and hashing is once per download.
	Verified(model string) (digest, artifact string, ok bool)

	// Generation is the current verification generation; Wait blocks
	// until it passes gen or ctx ends. The probe loop and the parked
	// children wait here, so a catalog arriving mid-run flips the
	// advertisement and the spawn set without a restart.
	Generation() uint64
	Wait(ctx context.Context, gen uint64) bool
}

// ModelSpec is one model the beadle is configured to serve. Phase 0
// is static: the list comes from config, chosen at install (DESIGN:
// "Who decides what loads"). Config is where the model is allowed
// to live — not what loads: the verifier's manifest names the exact
// artifact, and the child loads the verified shard beside Path,
// never Path blind (#43). In URL mode only ID and URL are used:
// the slots are the engine's (#82), so the concurrency is
// Config.Parallel, never the model's. Path, Port, Parallel, and
// Args belong to spawn mode, where one child process serves
// exactly this model.
type ModelSpec struct {
	ID       string   `json:"id"`       // capacity models[].id
	URL      string   `json:"url"`      // attach mode: this model's engine base URL; empty resolves to the shared Config.URL (#81)
	Path     string   `json:"path"`     // spawn mode: anchors the weights dir; the verified shard beside it is what -m loads
	Port     int      `json:"port"`     // the child's 127.0.0.1 listen port
	Parallel int      `json:"parallel"` // spawn mode: the child's --parallel (its /slots size, and the slots_free fallback)
	Args     []string `json:"args"`     // extra engine flags (context size, …)

	// Source is the external-engine lane's local weights file — the
	// fetch stub (#43): the mock engine serves no weights, so dev
	// hands the verifier a real local file to hash in place of a
	// manifest-URL download. The hash binds that file, not whatever
	// weights the external engine actually holds in memory — a
	// dev-lane convenience, not a production guarantee. Ignored in
	// spawn mode (which fetches from the manifest url); main refuses
	// the mix-up at config load.
	Source string `json:"source"`
}

// Config tunes a Supervisor. Every timing is injectable so tests
// run in milliseconds instead of the defaults' seconds.
type Config struct {
	// Identity is hello.daemon.engine's value — "llama.cpp b1234" in
	// production, "mock-engine b0" in dev. Supplied by config on
	// purpose: the build number that anchors engine_build_min is the
	// pinned bundle's fact (the CI engine-build subissue), not
	// something the beadle could measure honestly at runtime. It is
	// also the advertisement's declared family (#83): the identity's
	// first field ("llama.cpp", "vllm", "radiance"). In attach mode
	// the version half of the identity is only a fallback — the
	// advertisement prefers the engine's own answer to /version.
	Identity string

	// URL is attach mode's shared engine base URL — the member's own
	// engine, already running (the mock in dev). It is the map's
	// default (#81): a model that names no URL of its own resolves
	// to it, so one entry covers several ids behind one port (the
	// Radiance shape). A model may name its own URL instead — one
	// process per model (the vLLM shape) — and the shared URL may be
	// empty when every model does. The engine is not ours to spawn:
	// health, benchmark, contention, and pause all measure through
	// it. Each URL's slots are that engine's own (#82): one /slots
	// answer, or Parallel below, covers every model behind it.
	URL string

	// Parallel is attach mode's engine-level concurrency (#82): the
	// slots_free every model of the engine advertises when it speaks
	// no /slots — vLLM has no such endpoint, and a swap-on-demand
	// engine's slots belong to the engine, not to a model process.
	// Zero or absent reads as one slot, never zero. Spawn mode leaves
	// it unset: there each child sizes itself with its model's
	// Parallel, and its /slots is per process. A library caller that
	// sets it in spawn mode gets silence, on purpose: deriveEndpoints
	// takes the fallback from each model there, and validate cannot
	// refuse the combination because setDefaults has already coerced
	// the field by the time it runs. The file layer (main's
	// checkModes) is where the refusal lives.
	Parallel int

	// Command is the engine binary and its leading arguments —
	// ["/path/llama-server", "--host", "127.0.0.1"]. The supervisor
	// appends each model's flags (-m, --port, --parallel, Args):
	// llama-server's own interface. One child per Models entry.
	Command []string

	// Models is the static phase-0 model list. Attach mode takes the
	// map's ids (#81) — several, each with its own URL or the shared
	// one; spawn mode may carry none (the installer's fresh shape,
	// #54), and its models need a path and a port each.
	Models []ModelSpec

	// GPUProbe labels the node's GPU for the advertisement (§3's gpu
	// object): name, backend, memory model, VRAM fields. Called from
	// the dialer's capacity goroutine whenever a frame is built,
	// with the device the engine reported about itself (the mock
	// reports a cpu device; real llama-server reports none yet).
	// Injected per the house pattern: main installs gpu.OS, tests
	// install fixed reports. Required (Run's validate rejects its
	// absence): without a probe the memory model is absent, which
	// reads as discrete through §3's N−1 rule — wrong on a unified
	// node, and §3 says a unified node MUST send the field. The
	// same rule the dialer applies to a missing Capacity source.
	GPUProbe gpu.Probe

	// Verifier is the catalog gate (#43): no model loads, advertises,
	// or resolves for a job without a passing check against the
	// signed manifest. Required (Run's validate rejects its absence)
	// for the same fail-closed reason the probe is: a supervisor
	// wired without its trust boundary would advertise whatever
	// config named — the exact unverified-local-file path §4
	// refuses. main installs verify.Store; tests install a stub.
	Verifier Verifier

	HealthInterval    time.Duration // between health probes; default 5s
	BenchInterval     time.Duration // between self-benchmarks; default 10m
	RestartMinBackoff time.Duration // first child-restart delay; default 1s
	RestartMaxBackoff time.Duration // child-restart cap; default 30s
	StableUptime      time.Duration // uptime that resets restart backoff; default 1m
	RequestTimeout    time.Duration // per probe request; default 10s
	// BenchTimeout bounds one self-benchmark request, separately
	// from RequestTimeout: probes want to fail fast, while a
	// slow-but-healthy CPU engine generating benchTokens can take
	// tens of seconds. A timeout there must not read as "broken"
	// when the honest verdict is "slow" — the rate feeds routing,
	// and judging throughput is the guildhall's job (§6), not this
	// loop's.
	BenchTimeout time.Duration // per self-benchmark request; default 60s

	// Contention-probe wiring (issue #22). OnContention is the
	// probe's collapse report — the pause authority's AutoPause.
	// OnRecovery is its recovery report — AutoResume. Either may
	// be nil: the unwired case. Both are called on the
	// probe's goroutine; main wires them to the authority, whose
	// effects run the pause (this supervisor's Pause) — see the
	// effects note in contention.go.
	OnContention func(reason string)
	OnRecovery   func()

	// Probe timings, every one injectable so tests run in
	// milliseconds. ProbeInterval is the cadence (~30s); ProbeCollapse
	// is the N× baseline threshold; ProbeFloor is the absolute time
	// under which a collapse never triggers; ProbeRecoverCount is the
	// K consecutive clean probes that end an auto pause; ProbeTimeout
	// bounds one probe request; ReloadInterval is the spawn-mode
	// reload-attempt cadence while auto-paused.
	ProbeInterval     time.Duration // default 30s
	ProbeCollapse     float64       // default 4 (×baseline)
	ProbeFloor        time.Duration // default 250ms
	ProbeRecoverCount int           // default 2
	ProbeTimeout      time.Duration // default 10s
	ReloadInterval    time.Duration // default 30s

	Log *slog.Logger // default: discard (main installs one)
}

// setDefaults completes the zero fields, including each model's
// Parallel (a missing slots count reads as one slot, never zero).
func (c *Config) setDefaults() {
	if c.HealthInterval <= 0 {
		c.HealthInterval = DefaultHealthInterval
	}
	if c.BenchInterval <= 0 {
		c.BenchInterval = DefaultBenchInterval
	}
	if c.RestartMinBackoff <= 0 {
		c.RestartMinBackoff = DefaultRestartMinBackoff
	}
	if c.RestartMaxBackoff <= 0 {
		c.RestartMaxBackoff = DefaultRestartMaxBackoff
	}
	if c.StableUptime <= 0 {
		c.StableUptime = DefaultStableUptime
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = DefaultRequestTimeout
	}
	if c.BenchTimeout <= 0 {
		c.BenchTimeout = DefaultBenchTimeout
	}
	c.setProbeDefaults()
	if c.Parallel < 1 {
		c.Parallel = 1 // a missing slots count reads as one slot, never zero (#82)
	}
	for i := range c.Models {
		if c.Models[i].Parallel < 1 {
			c.Models[i].Parallel = 1
		}
	}
}

// setProbeDefaults completes the contention probe's knobs (issue
// #22) — split from setDefaults so both stay under the complexity
// gate: cadence, collapse factor and floor, recovery count, the
// probe request's timeout, and the reload-attempt cadence.
func (c *Config) setProbeDefaults() {
	if c.ProbeInterval <= 0 {
		c.ProbeInterval = DefaultProbeInterval
	}
	if c.ProbeCollapse <= 1 {
		c.ProbeCollapse = DefaultProbeCollapse
	}
	if c.ProbeFloor <= 0 {
		c.ProbeFloor = DefaultProbeFloor
	}
	if c.ProbeRecoverCount < 1 {
		c.ProbeRecoverCount = DefaultProbeRecoverCount
	}
	if c.ProbeTimeout <= 0 {
		c.ProbeTimeout = DefaultProbeTimeout
	}
	if c.ReloadInterval <= 0 {
		c.ReloadInterval = DefaultReloadInterval
	}
}

// validate fails fast on a config that can never succeed — the
// dial's policy: retrying a misconfiguration only hides it.
func (c *Config) validate() error {
	if c.Identity == "" {
		return errors.New("engine: no identity configured (hello.daemon.engine must be honest, not empty)")
	}
	if c.GPUProbe == nil {
		return errors.New("engine: no GPU probe configured (§3: the gpu object is required, and only the probe knows the memory model)")
	}
	if c.Verifier == nil {
		return errors.New("engine: no verifier configured (§4: a model without catalog verification never loads, advertises, or serves)")
	}
	attach := c.attach()
	if !attach && len(c.Command) == 0 {
		return errors.New("engine: neither url nor command configured")
	}
	if attach && len(c.Command) > 0 {
		return errors.New("engine: url and command are mutually exclusive — point at an engine or spawn one, not both")
	}
	// Spawn mode may carry no models — the installer's fresh shape
	// (#54): online with an engine, nothing to serve, until models
	// are provisioned. Attach mode serves the map's ids (#81).
	if attach && len(c.Models) == 0 {
		return errors.New("engine: no models configured")
	}
	if !attach {
		if err := c.validateNoDiskWrites(); err != nil {
			return err
		}
	}
	return c.validateModels()
}

// attach reports attach mode: a shared URL or any model naming its
// own (#81's map). Spawn mode is the complement — a command and no
// URL anywhere; validate refuses the mixes, so the two shapes stay
// disjoint.
func (c *Config) attach() bool {
	if c.URL != "" {
		return true
	}
	for _, m := range c.Models {
		if m.URL != "" {
			return true
		}
	}
	return false
}

// diskWriteFlags are the engine's known disk-writing switches — the
// argv shapes the RAM-only discipline refuses (#23). --log-file
// points the engine's own logging at a file. --slot-save-path
// persists the slots' KV cache, which is prompt-derived content, to
// disk. The list is the switches verified against llama.cpp's server
// options today; a switch that lands later is a bug report against
// this list, not a design change. Bare and =value forms both count.
var diskWriteFlags = []string{"--log-file", "--slot-save-path"}

// validateNoDiskWrites refuses disk-writing engine flags wherever an
// operator could add them: the configured leading arguments and any
// model's own Args. The beadle's on-disk state is config, the token,
// engines, and models — an engine log file or a slot cache is none
// of those, and both are content code paths to disk. The beadle
// cannot control what the engine binary does; it can decline to
// launch one aimed at disk.
func (c *Config) validateNoDiskWrites() error {
	argv := append([]string(nil), c.Command[1:]...)
	for _, m := range c.Models {
		argv = append(argv, m.Args...)
	}
	for _, a := range argv {
		for _, flag := range diskWriteFlags {
			if a == flag || strings.HasPrefix(a, flag+"=") {
				return fmt.Errorf("engine: %s writes to disk — the beadle's on-disk state is config, the token, engines, and models (RAM-only, #23)", a)
			}
		}
	}
	return nil
}

// validateModels checks the model list itself: unique non-empty ids;
// — spawn mode only — a weights path and a port for every model;
// and — attach mode only — a URL for every model, its own or the
// shared one (#81's map: an id that resolves to neither is
// unprovable and unprovable ids must die at startup).
func (c *Config) validateModels() error {
	seenIDs := map[string]bool{}
	seenPorts := map[int]bool{}
	attach := c.attach()
	for i, m := range c.Models {
		if m.ID == "" {
			return fmt.Errorf("engine: model %d has no id", i)
		}
		if seenIDs[m.ID] {
			return fmt.Errorf("engine: duplicate model id %q", m.ID)
		}
		seenIDs[m.ID] = true
		if attach {
			if m.URL == "" && c.URL == "" {
				return fmt.Errorf("engine: model %q names no url and the config has no shared one — the map needs one or the other (#81)", m.ID)
			}
		}
		if !attach {
			if m.Path == "" {
				return fmt.Errorf("engine: model %q has no path (spawn mode passes it as -m)", m.ID)
			}
			if m.Port <= 0 || m.Port > 65535 {
				return fmt.Errorf("engine: model %q has no usable port (spawn mode)", m.ID)
			}
			// Two models on one port would share one engine: both would
			// advertise its slots and the second child would crash-loop
			// on the bind — the overclaim this package exists to refuse,
			// hiding as a restart policy. Ports are identity in spawn mode.
			if seenPorts[m.Port] {
				return fmt.Errorf("engine: models share port %d — each spawn-mode model needs its own", m.Port)
			}
			seenPorts[m.Port] = true
		}
	}
	return nil
}

// Supervisor runs the engine and owns the beadle's half of the
// capacity advertisement: state, models, slots, and the benchmark
// rate. Create with New, run with Run, hand Capacity to the dialer,
// and forward Changes to the dialer's out-of-band advertisement.
type Supervisor struct {
	cfg  Config
	log  *slog.Logger
	http *http.Client

	endpoints []endpoint
	children  []*child

	mu             sync.Mutex // guards the fields below
	state          string     // protocol.NodeStateUnhealthy or NodeStateActive
	problems       []string   // the state's reasons, in log order
	healthProblems []string
	models         []protocol.ModelSlot
	bench          map[string]float64
	benchOK        bool
	benchErr       string
	device         gpu.Device // the first reported engine device; zero when none reports
	engineVersion  string     // the advertisement's engine.version (#83): probed in attach mode, config in spawn mode

	// The advertisement's engine.family and engine.mode (#83) —
	// config-derived and immutable for the process's life: the family
	// is Identity's first field, the mode the config shape (URL set
	// is attached). The version is the mu-held field above because
	// attach mode re-reads it from the engine on every probe.
	identityFamily string
	identityMode   string

	// Pause state (issue #22): the supervisor is the effects half
	// of the pause authority — it stops and restarts serving on
	// command. paused with auto=false is the member's manual pause
	// (the probe parks); auto=true is the probe's own (the probe
	// keeps measuring and ends it on recovery). childrenWanted is
	// the spawn-mode park gate: a child that exits while it is
	// false parks instead of restarting, and wake is the channel an
	// unpark closes to bring them back. reloadTried spaces the
	// auto-pause reload attempts. probeEpoch counts the
	// engine-lifetime boundaries (pause, unpark, park-again): the
	// contention probe uses it to re-warm its baselines after each —
	// a freshly (re)loaded engine's first generation is warm-up
	// cost, not evidence about load. runCtx is Run's context, stored
	// so Pause/Resume — called from the authority's transition
	// goroutine, not Run's loop — can run a probe at once.
	paused         bool
	pauseAuto      bool
	pauseReason    string
	childrenWanted bool
	wake           chan struct{}
	reloadTried    time.Time
	probeEpoch     int
	runCtx         context.Context

	// Contention-probe state (contention.go): one probe at a time
	// (probeMu), the learned TTFT baselines, the round-robin cursor,
	// the recovery streak, and the epoch the probe last saw — all
	// probeMu-held, touched by no other goroutine. (The epoch
	// itself, probeEpoch above, is mu-held: Pause, Resume, and the
	// reload-attempt boundaries bump it from the effects goroutine.)
	probeMu    sync.Mutex
	ttft       map[ttftKey]*ttft
	probeIdx   int
	recoverRun int
	probeSeen  int

	changes chan struct{}
	benchMu sync.Mutex // one benchmark attempt at a time

	wg sync.WaitGroup // children (spawn mode), waited on Run's exit
}

// endpoint is one probed engine URL. Attach mode groups the map's
// models by resolved URL (#81): ids sharing a URL share its probe
// and its slot counts, and a process-per-model engine (vLLM) is one
// endpoint per URL. Spawn mode is one 127.0.0.1 port per child
// (validate keeps the ports unique, so one endpoint is one process
// and per-model slots_free stays honest). parallel is the endpoint's
// slots_free fallback (#82): attach mode's configured engine
// concurrency, spawn mode's per-child --parallel.
type endpoint struct {
	baseURL  string
	parallel int
	models   []ModelSpec
}

// New builds a Supervisor. It starts nothing — Run does.
func New(cfg Config) *Supervisor {
	cfg.setDefaults()
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	family, version := protocol.ParseEngineIdentity(cfg.Identity)
	mode := protocol.EngineModeGuildBuilt
	if cfg.attach() {
		mode = protocol.EngineModeAttached
	}
	return &Supervisor{
		cfg:     cfg,
		log:     cfg.Log,
		http:    &http.Client{},
		state:   protocol.NodeStateUnhealthy,
		changes: make(chan struct{}, 1),

		childrenWanted: true,
		ttft:           map[ttftKey]*ttft{},

		identityFamily: family,
		identityMode:   mode,
		engineVersion:  version,
	}
}

// Run supervises until ctx is done: children in spawn mode, the
// health probe, the self-benchmark. A configuration error returns
// before anything starts; after that Run returns only ctx.Err().
func (s *Supervisor) Run(ctx context.Context) error {
	if err := s.cfg.validate(); err != nil {
		return err
	}
	// attach is read once below; validate has already refused the
	// mixed shapes, so the two modes stay disjoint from here on.
	attach := s.cfg.attach()
	// runCtx is Resume's reach for an immediate probe (the effects
	// goroutine has no ctx of its own); endpoints derive under the
	// lock for the race detector's benefit, as below.
	s.mu.Lock()
	s.runCtx = ctx
	s.endpoints = s.deriveEndpoints()
	s.mu.Unlock()
	if !attach {
		s.startChildren(ctx)
	}
	// The verifier's watch (#43): children spawn only when their
	// model verifies, and the first verified catalog usually arrives
	// after Run started — the watch re-probes on every verification
	// move so the advertisement flips within moments of the catalog,
	// not on the next health tick.
	go s.watchVerify(ctx)

	s.probe(ctx) // immediate first probe; the startup benchmark rides it
	healthT := time.NewTicker(s.cfg.HealthInterval)
	defer healthT.Stop()
	benchT := time.NewTicker(s.cfg.BenchInterval)
	defer benchT.Stop()
	probeT := time.NewTicker(s.cfg.ProbeInterval)
	defer probeT.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stopChildren()
			s.wg.Wait()
			return ctx.Err()
		case <-healthT.C:
			s.probe(ctx)
		case <-benchT.C:
			go s.benchmark(ctx)
		case <-probeT.C:
			go s.probeContention(ctx)
		}
	}
}

// watchVerify re-probes on every verification move (#43): a catalog
// landing (or a model losing verification) changes the verified
// set, and the next probe is what turns that into advertisement
// content. Parked children hold their own Wait — the verifier's
// broadcast wakes them directly; nothing here pokes them.
func (s *Supervisor) watchVerify(ctx context.Context) {
	gen := s.cfg.Verifier.Generation()
	for s.cfg.Verifier.Wait(ctx, gen) {
		gen = s.cfg.Verifier.Generation()
		s.probe(ctx)
	}
}

// deriveEndpoints builds the probe list: attach mode's models
// grouped by resolved URL — the model's own, else the shared one
// (#81's map; first-seen order preserved) — and one 127.0.0.1 port
// per child in spawn mode, the node anatomy's N engine processes.
func (s *Supervisor) deriveEndpoints() []endpoint {
	if !s.cfg.attach() {
		eps := make([]endpoint, 0, len(s.cfg.Models))
		for _, m := range s.cfg.Models {
			eps = append(eps, endpoint{
				baseURL:  fmt.Sprintf("http://127.0.0.1:%d", m.Port),
				parallel: m.Parallel,
				models:   []ModelSpec{m},
			})
		}
		return eps
	}
	// Attach mode's map (#81): models grouped by resolved URL — the
	// model's own, else the shared one (first-seen order preserved).
	// parallel is the endpoint's engine-level concurrency fallback
	// (#82): the config's Parallel covers an engine that speaks no
	// /slots, whatever ids it serves.
	eps := make([]endpoint, 0, len(s.cfg.Models))
	idx := map[string]int{}
	for _, m := range s.cfg.Models {
		u := m.URL
		if u == "" {
			u = s.cfg.URL
		}
		// All trailing slashes go, not just one: http://x:8000// must
		// group with http://x:8000 (one engine, one probe), and the
		// scheme's // is safe — TrimRight only eats from the end.
		u = strings.TrimRight(u, "/")
		if i, ok := idx[u]; ok {
			eps[i].models = append(eps[i].models, m)
			continue
		}
		idx[u] = len(eps)
		eps = append(eps, endpoint{baseURL: u, parallel: s.cfg.Parallel, models: []ModelSpec{m}})
	}
	return eps
}

// probe is the shallow half of health, every HealthInterval: GET
// /health and GET /slots per endpoint (an engine that speaks no
// /slots falls back to its configured concurrency, #82). A failed
// probe drops the endpoint's models from the advertisement and
// invalidates the benchmark — the rate measured an engine that is
// now gone. A recovered probe re-runs the deep check before the
// node may return to active: the re-benchmark trigger below.
func (s *Supervisor) probe(ctx context.Context) {
	if s.probesSuppressed() {
		return
	}
	models, problems, device := s.scanEndpoints(ctx)
	version := s.effectiveEngineVersion(ctx)

	s.mu.Lock()
	if s.probesSuppressedLocked() {
		// A pause landed while this probe's HTTP was in flight: its
		// findings describe an engine the pause is killing, and
		// applying them would repopulate the advertisement's models
		// after the pause emptied them. The entry check above races
		// exactly this window; under the lock the pause's writes are
		// ordered with the probe's, so this one cannot miss.
		s.mu.Unlock()
		return
	}
	s.healthProblems = problems
	if len(problems) > 0 {
		s.bench, s.benchOK, s.benchErr = nil, false, ""
	}
	changed := !equalModels(s.models, models) || s.device != device || s.engineVersion != version
	// A moved verified set invalidates the benchmark too (#43): the
	// rates measured the verified set as it was — a model that just
	// verified has no rate, and a model that lost verification has a
	// rate for a model that may no longer serve. Keyed on identity
	// (id + digest), never on the live slot counts: slots move with
	// every job the engine serves, and a slot-count change is not a
	// reason to un-prove the node — a rate measured an hour ago is
	// still the rate of the same verified artifact. Without this
	// keying, a serving node flaps unhealthy under load: every slot
	// movement would drop the bench, recompute would read "not yet
	// passed", and §3 would bar routing until the re-bench landed.
	if !equalModelIdentity(s.models, models) || s.device != device {
		s.bench, s.benchOK, s.benchErr = nil, false, ""
	}
	s.models = models
	s.device = device
	s.engineVersion = version
	s.mu.Unlock()
	s.recompute(changed)

	if len(problems) == 0 && !s.benchPassed() {
		// Healthy but unproven: the startup benchmark and the
		// post-recovery re-benchmark both ride this trigger. The
		// TryLock inside bench keeps attempts from piling up.
		go s.benchmark(ctx)
	}
}

// scanEndpoints probes every configured endpoint and collects the
// advertisement's raw findings: the verified models (sorted), the
// health problems, and the first reported device. The first endpoint
// that reports a device labels the node (deterministic in endpoint
// order); endpoints that report nothing — real llama-server today —
// leave the field to the next one, and finally to the OS probe.
func (s *Supervisor) scanEndpoints(ctx context.Context) (models []protocol.ModelSlot, problems []string, device gpu.Device) {
	for _, ep := range s.endpoints {
		free, dev, err := s.probeEndpoint(ctx, ep.baseURL)
		if err != nil {
			problems = append(problems, fmt.Sprintf("engine at %s: %v", ep.baseURL, err))
			continue
		}
		if device == (gpu.Device{}) && dev != (gpu.Device{}) {
			device = dev
		}
		models = append(models, s.verifiedSlots(free, ep.parallel, ep.models)...)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, problems, device
}

// verifiedSlots is one endpoint's advertisement models (#43): the
// configured models the catalog vouches for, each with its manifest
// digest (§3's models[].digest — the identity of the exact verified
// artifact in memory) and the free-slot count. The verification
// gate lives here, at the source: a model the catalog does not
// vouch for is in no frame at all, so the guildhall cannot route to
// it — the §3 rule (a model missing from the signed catalog
// invalidates the whole advertisement) enforced where the frame is
// built, not downstream where a frame might already have moved.
// Slots are the engine's (#82): every model of the endpoint
// advertises the same count, the probed /slots answer when the
// engine speaks it, the endpoint's configured concurrency
// otherwise.
func (s *Supervisor) verifiedSlots(free, parallel int, ms []ModelSpec) []protocol.ModelSlot {
	var slots []protocol.ModelSlot
	for _, m := range ms {
		digest, _, ok := s.cfg.Verifier.Verified(m.ID)
		if !ok {
			continue
		}
		n := parallel // fallback: no /slots answer, no jobs yet
		if free >= 0 {
			n = free
		}
		slots = append(slots, protocol.ModelSlot{ID: m.ID, Digest: digest, SlotsFree: n})
	}
	return slots
}

// effectiveEngineVersion is this probe's engine.version (#83):
// attach mode re-reads the engine's own answer every probe — the
// member owns the engine and may restart it at a different version
// between heartbeats — and falls back to the config label's half
// when the engine offers none. With the map (#81) the first
// endpoint that answers labels the ad, deterministic in endpoint
// order — the device rule's shape. Spawn mode keeps the config
// fact: the pinned bundle's build is never a runtime measurement.
func (s *Supervisor) effectiveEngineVersion(ctx context.Context) string {
	s.mu.Lock()
	current := s.engineVersion
	s.mu.Unlock()
	if !s.cfg.attach() {
		return current
	}
	for _, ep := range s.endpoints {
		if v, ok := s.probeEngineVersion(ctx, ep.baseURL); ok {
			return v
		}
	}
	return current
}

// probeEngineVersion asks the attach engine at baseURL what it is
// (#83): GET /version — vLLM's self-report shape ("version":
// "0.8.5"); an engine that speaks no such endpoint reports nothing
// about itself. A missing or unreadable answer is not a health
// problem: the advertisement falls back to the config label's
// version half.
func (s *Supervisor) probeEngineVersion(ctx context.Context, baseURL string) (string, bool) {
	var body struct {
		Version string `json:"version"`
	}
	url := strings.TrimRight(baseURL, "/") + "/version"
	if err := s.getJSON(ctx, http.MethodGet, url, &body); err != nil || body.Version == "" {
		return "", false
	}
	return body.Version, true
}

// probeEndpoint checks one engine URL: /health must answer 200;
// /slots, when it answers, gives the free-slot count (llama-server's
// slot reporting; the mock speaks the same shape). A missing or
// unreadable /slots is not a health failure: the caller falls back
// to the endpoint's configured concurrency (#82) — engine-level in
// attach mode (vLLM has no /slots; a swap-on-demand engine's slots
// are the engine's), the child's --parallel in spawn mode. /health
// may also carry the engine's own device report (the mock's cpu
// device; real llama-server sends none) — the caller prefers it for
// the advertisement's gpu.name/backend over OS labeling.
func (s *Supervisor) probeEndpoint(ctx context.Context, baseURL string) (freeSlots int, dev gpu.Device, err error) {
	var health struct {
		Status string `json:"status"`
		Device *struct {
			Name    string `json:"name"`
			Backend string `json:"backend"`
		} `json:"device"`
	}
	if err := s.getJSON(ctx, http.MethodGet, baseURL+"/health", &health); err != nil {
		return 0, gpu.Device{}, fmt.Errorf("health probe: %w", err)
	}
	if health.Device != nil {
		dev = gpu.Device{Name: health.Device.Name, Backend: health.Device.Backend}
	}
	var slots []struct {
		IsProcessing bool `json:"is_processing"`
	}
	if err := s.getJSON(ctx, http.MethodGet, baseURL+"/slots", &slots); err != nil {
		return -1, dev, nil // healthy; slots unknown
	}
	free := 0
	for _, sl := range slots {
		if !sl.IsProcessing {
			free++
		}
	}
	return free, dev, nil
}

// getJSON performs one bounded JSON request and decodes the body
// into out. A non-200 status is an error carrying it.
func (s *Supervisor) getJSON(ctx context.Context, method, url string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %s", resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// recompute derives the advertised state from the collected facts —
// the last probe's health problems and the benchmark's verdict —
// applies it, and pokes Changes() when the advertisement moved: a
// state transition always moves it; callers pass contentChanged
// when models or bench entries did. Log lines ride the problem
// the member-facing alert: phase 0's alert is a loud local line
// (Error level — it shows in journalctl and the service status),
// not notification plumbing.
func (s *Supervisor) recompute(contentChanged bool) {
	s.mu.Lock()
	problems := append([]string(nil), s.healthProblems...)
	state := protocol.NodeStateUnhealthy
	if s.paused {
		// A pause out-ranks the derived state (issue #22, §3's
		// guarantee): the node says paused whatever the engine's
		// last word was. Bench problems don't matter while paused — the
		// benchmark is off, and it re-proves itself before active
		// returns; health problems are not (an engine that is down
		// while paused is still the member's to know about).
		state = protocol.NodeStatePaused
	} else {
		if s.benchErr != "" {
			problems = append(problems, "self-benchmark failed: "+s.benchErr)
		} else if !s.benchOK {
			problems = append(problems, "self-benchmark not yet passed")
		}
		if len(problems) == 0 {
			state = protocol.NodeStateActive
		}
	}
	prevState, prevProblems := s.state, s.problems
	s.state = state
	s.problems = problems
	// Startup's "not yet passed" is not an alarm: a node boots
	// unhealthy until it proves itself, and the member does not
	// need an error line for that.
	alarm := len(s.healthProblems) > 0 || s.benchErr != ""
	paused := s.paused
	s.mu.Unlock()

	if !equalStrings(problems, prevProblems) {
		switch {
		case alarm:
			s.log.Error("engine unhealthy; serving suspended — check the engine",
				"problems", strings.Join(problems, "; "))
		case len(problems) == 0 && !paused:
			// While paused an empty problem list is not "serving":
			// the pause's own line said what stopped, and the member
			// does not need a contradictory one.
			s.log.Info("engine healthy; serving")
		}
	}
	if prevState == state && !contentChanged {
		return
	}
	select {
	case s.changes <- struct{}{}:
	default: // a change notification is already pending — coalesced
	}
}

// Capacity builds the advertisement the dialer sends: the
// supervisor's honest facts — state, models with slots, the
// benchmark rate — plus the GPU label from Config.GPUProbe over
// the engine-reported device (issue #21: the umbrella's honest
// values, replacing the stubs #16 shipped). Queue.depth is the
// one field the dialer's session stamps per frame — it owns the
// job book the count and the idle↔busy crossing share, so a
// crossing-poked frame can never carry the pre-crossing depth
// (session.advertise). Called from the dialer's capacity
// goroutine; safe against the loops.
func (s *Supervisor) Capacity() *protocol.Capacity {
	s.mu.Lock()
	state := s.state
	models := append([]protocol.ModelSlot(nil), s.models...)
	bench := make(map[string]float64, len(s.bench))
	for k, v := range s.bench {
		bench[k] = v
	}
	device := s.device
	version := s.engineVersion
	s.mu.Unlock()

	// The probe runs outside the supervisor lock: a first measure
	// can run seconds of OS labeling commands, and the health loop
	// must not wait on it.
	//
	// The nil check is a defensive floor for a caller that bypasses
	// Run's validate (a required seam misused, not a supported
	// mode): the engine-reported device alone, zero VRAM.
	gpuReport := protocol.GPUReport{Name: device.Name, Backend: device.Backend}
	if s.cfg.GPUProbe != nil {
		gpuReport = s.cfg.GPUProbe(device)
	}
	return &protocol.Capacity{
		State: state,
		GPU:   gpuReport,
		// The advertisement's engine identity (§3, #83): family and
		// mode are the config facts, the version the engine's own
		// word in attach mode (probeEngineVersion) and the pinned
		// bundle's config fact in spawn mode.
		Engine: protocol.EngineReport{
			Family:  s.identityFamily,
			Version: version,
			Mode:    s.identityMode,
		},
		Bench: bench,
		// models[].digest is the manifest digest of the exact verified
		// artifact in memory (§3) — the probe wrote it at the gate, and
		// only verified models are in the list at all (#43).
		Models: models,
		// Queue.depth is stamped by the dialer's session (see the
		// method doc); the supervisor has no queue of its own.
		Queue: protocol.QueueReport{},
		Tiers: []string{"open"}, // phase 0: every node serves open only
	}
}

// Changes yields a token whenever the advertisement content moved —
// a state flip, a slot change, a new benchmark rate. Main forwards
// these to the dialer's out-of-band advertisement (§1.3's "and on
// change"). The channel holds one token; pending notifications
// coalesce, which is the semantics an advertisement wants.
func (s *Supervisor) Changes() <-chan struct{} { return s.changes }

// equalStrings compares two string lists for content equality.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// equalModels compares two slot lists for content equality — the
// "did the advertisement move" half of recompute.
func equalModels(a, b []protocol.ModelSlot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// equalModelIdentity compares two slot lists for identity equality:
// id and digest — which verified artifact each names. Slot counts
// are deliberately excluded: they move with every job, and the
// benchmark's validity hangs on the artifact, not the load (#43).
func equalModelIdentity(a, b []protocol.ModelSlot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Digest != b[i].Digest {
			return false
		}
	}
	return true
}
