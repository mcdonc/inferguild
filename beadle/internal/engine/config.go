package engine

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/gpu"
)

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
	// uptime that resets restart backoff; default 1m
	StableUptime   time.Duration
	RequestTimeout time.Duration // per probe request; default 10s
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
		return errors.New(
			"engine: no identity configured (hello.daemon.engine must be honest, " +
				"not empty)",
		)
	}
	if c.GPUProbe == nil {
		return errors.New(
			"engine: no GPU probe configured (§3: the gpu object is required, and " +
				"only the probe knows the memory model)",
		)
	}
	if c.Verifier == nil {
		return errors.New(
			"engine: no verifier configured (§4: a model without catalog " +
				"verification never loads, advertises, or serves)",
		)
	}
	attach := c.attach()
	if !attach && len(c.Command) == 0 {
		return errors.New("engine: neither url nor command configured")
	}
	if attach && len(c.Command) > 0 {
		return errors.New(
			"engine: url and command are mutually exclusive — point at an engine or " +
				"spawn one, not both",
		)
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
				return fmt.Errorf(
					"engine: %s writes to disk — the beadle's on-disk state is config, "+
						"the token, engines, and models (RAM-only, #23)",
					a,
				)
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
				return fmt.Errorf(
					"engine: model %q names no url and the config has no shared one — the "+
						"map needs one or the other (#81)",
					m.ID,
				)
			}
		}
		if !attach {
			if m.Path == "" {
				return fmt.Errorf(
					"engine: model %q has no path (spawn mode passes it as -m)",
					m.ID,
				)
			}
			if m.Port <= 0 || m.Port > 65535 {
				return fmt.Errorf(
					"engine: model %q has no usable port (spawn mode)",
					m.ID,
				)
			}
			// Two models on one port would share one engine: both would
			// advertise its slots and the second child would crash-loop
			// on the bind — the overclaim this package exists to refuse,
			// hiding as a restart policy. Ports are identity in spawn mode.
			if seenPorts[m.Port] {
				return fmt.Errorf(
					"engine: models share port %d — each spawn-mode model needs its own",
					m.Port,
				)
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
