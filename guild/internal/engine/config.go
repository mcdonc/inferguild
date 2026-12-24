package engine

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/gpu"
)

// Config tunes a Supervisor. Every timing is injectable so tests
// run in milliseconds instead of the defaults' seconds.
type Config struct {
	// Identity is hello.daemon.engine's value — "llama.cpp b1234" in
	// production, "mock-engine b0" in dev. The family half (the
	// identity's first field) is the advertisement's declared family
	// (#83); the version half is only a fallback — the advertisement
	// prefers the engine's own answer to /version.
	Identity string

	// URL is the shared engine base URL — the member's own engine,
	// already running (the mock in dev). It is the map's default
	// (#81): a model that names no URL of its own resolves to it, so
	// one entry covers several ids behind one port (the Radiance
	// shape). A model may name its own URL instead — one process per
	// model (the vLLM shape) — and the shared URL may be empty when
	// every model does. The engine is not ours to spawn: health,
	// benchmark, contention, and pause all measure through it. Each
	// URL's slots are that engine's own (#82): one /slots answer, or
	// Parallel below, covers every model behind it.
	URL string

	// Parallel is the engine-level concurrency (#82): the slots_free
	// every model of the engine advertises when it speaks no /slots
	// — vLLM has no such endpoint, and a swap-on-demand engine's
	// slots belong to the engine, not to a model process. Zero or
	// absent reads as one slot, never zero.
	Parallel int

	// Models is the static phase-0 model list — the map's ids (#81),
	// each with its own URL or the shared one, and the optional
	// hash lane's Container/Path pair (#89).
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

	// Verifier is the catalog gate (#43): no model advertises or
	// resolves for a job without a passing check. Required (Run's
	// validate rejects its absence) for the same fail-closed reason
	// the probe is: a supervisor wired without its trust boundary
	// would advertise whatever the config named. main installs
	// verify.Store; tests install a stub.
	Verifier Verifier

	HealthInterval time.Duration // between health probes; default 5s
	BenchInterval  time.Duration // between self-benchmarks; default 10m
	RequestTimeout time.Duration // per probe request; default 10s
	BenchTimeout   time.Duration // per self-benchmark request; default 60s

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
	// under which a collapse never triggers; ProbeRecoverCount is
	// the K consecutive clean probes that end an auto pause;
	// ProbeTimeout bounds one probe request.
	ProbeInterval     time.Duration // default 30s
	ProbeCollapse     float64       // default 4 (×baseline)
	ProbeFloor        time.Duration // default 250ms
	ProbeRecoverCount int           // default 2
	ProbeTimeout      time.Duration // default 10s

	// PauseCooldown is the hold on re-entry (#268): after a
	// preemption, the recovery report — the one that ends the auto
	// pause and re-advertises the node — fires only once the machine
	// has been idle for the cooldown. Every take-back of the GPU
	// restarts the clock, so pause/resume cycling costs a cooldown's
	// worth of advertising and advertised capacity converges to
	// capacity actually on offer. Zero or absent is the 5-minute
	// default.
	PauseCooldown time.Duration // default 5m

	Log *slog.Logger // default: discard (main installs one)
}

// setDefaults completes the zero fields.
func (c *Config) setDefaults() {
	if c.HealthInterval <= 0 {
		c.HealthInterval = DefaultHealthInterval
	}
	if c.BenchInterval <= 0 {
		c.BenchInterval = DefaultBenchInterval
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
}

// setProbeDefaults completes the contention probe's knobs (issue
// #22) — split from setDefaults so both stay under the complexity
// gate: cadence, collapse factor and floor, recovery count, the
// probe request's timeout, and the re-advertise cooldown (#268).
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
	if c.PauseCooldown <= 0 {
		c.PauseCooldown = DefaultPauseCooldown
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
				"verification never advertises or serves)",
		)
	}
	if len(c.Models) == 0 {
		return errors.New("engine: no models configured")
	}
	return c.validateModels()
}

// validateModels checks the model list itself: unique non-empty ids
// and a URL for every model — its own or the shared one (#81's map:
// an id that resolves to neither is unprovable, and unprovable ids
// must die at startup).
func (c *Config) validateModels() error {
	seenIDs := map[string]bool{}
	for i, m := range c.Models {
		if m.ID == "" {
			return fmt.Errorf("engine: model %d has no id", i)
		}
		if seenIDs[m.ID] {
			return fmt.Errorf("engine: duplicate model id %q", m.ID)
		}
		seenIDs[m.ID] = true
		if m.URL == "" && c.URL == "" {
			return fmt.Errorf(
				"engine: model %q names no url and the config has no shared one — the "+
					"map needs one or the other (#81)",
				m.ID,
			)
		}
	}
	return nil
}
