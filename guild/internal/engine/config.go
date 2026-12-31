package engine

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/protocol"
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
	// benchmark, and pause all measure through it. Each
	// URL's slots are that engine's own (#82): one /slots answer, or
	// Parallel below, covers every model behind it.
	URL string

	// HealthPath is the shallow probe's path (#505): the path the
	// health probe GETs on every engine endpoint, appended to the
	// base URL. Empty reads as the contract's DefaultHealthPath;
	// K8s-shaped engines (Olares One apps, among them) answer
	// /healthz instead, and the config names the path their engine
	// serves.
	HealthPath string

	// Parallel is the engine-level concurrency (#82): the slots_free
	// every model of the engine advertises when it speaks no /slots
	// — vLLM has no such endpoint, and a swap-on-demand engine's
	// slots belong to the engine, not to a model process. The same
	// number is the daemon's job gate (#381): job.starts beyond it
	// are answered overloaded (§7), never sent to a full engine.
	// Zero or absent reads as two slots, never zero (#82): #382
	// settled on 2 as the advertisement for engines that speak no
	// /slots, and the default matches it (#526).
	Parallel int

	// Models is the static phase-0 model list — the map's ids (#81),
	// each with its own URL or the shared one, plus the declared
	// serving facts the proposal lane carries (#539). The slots are
	// the engine's (#82): Config.Parallel, never the model's.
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

	// GPUOverride is the appliance lane's declared gpu (#481). When
	// set, it is the advertisement's gpu object, full stop: the
	// member's declaration of the serving box's hardware replaces the
	// OS probe, so the proxy box's classification is never advertised.
	// It is required whenever a model rides the declared lane (no
	// container, no path), and optional for a local hash-lane attach,
	// where GPUProbe stays accurate. Nil for every ordinary node.
	GPUOverride *protocol.GPUReport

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

	Log *slog.Logger // default: discard (main installs one)
}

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
	if c.Parallel < 1 {
		c.Parallel = 2 // absent: two slots, never zero (#82, #526)
	}
	if c.HealthPath == "" {
		c.HealthPath = DefaultHealthPath
	}
}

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
	// The file layer refuses a malformed health_path at load and at
	// every write; this is the runtime gate for a programmatic
	// caller that never went through either (setDefaults keeps a
	// non-empty value, so a bad one reaches here).
	if err := CheckHealthPathValue(c.HealthPath); err != nil {
		return fmt.Errorf("engine: %w", err)
	}
	return c.validateModels()
}

// CheckHealthPathValue judges one health path: the probe appends it
// to the engine's base URL, so it must be a bare path — a leading
// slash, no whitespace or control characters, no query or fragment.
// Empty is the default and always passes. The file layer runs it at
// load and at every write; validate() runs it at boot.
func CheckHealthPathValue(hp string) error {
	if hp == "" {
		return nil
	}
	if !strings.HasPrefix(hp, "/") {
		return fmt.Errorf(
			"health_path %q names no leading slash — "+
				"the probe appends it to the engine's url",
			hp,
		)
	}
	if hasBadHealthPathByte(hp) {
		return fmt.Errorf(
			"health_path %q carries whitespace, a control character, "+
				"a query, or a fragment — the probe sends a bare path",
			hp,
		)
	}
	return nil
}

// hasBadHealthPathByte scans one health path for the shapes the
// probe cannot send: every C0 control and space, DEL, and the query
// and fragment delimiters.
func hasBadHealthPathByte(hp string) bool {
	for i := 0; i < len(hp); i++ {
		b := hp[i]
		if b <= 0x20 || b == 0x7f || b == '?' || b == '#' {
			return true
		}
	}
	return false
}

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
