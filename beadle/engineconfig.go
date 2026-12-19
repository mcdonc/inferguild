package main

// The engine config's file layer (the operator's half of
// engine.Config): the JSON document an operator writes and edits —
// identity, the external engine URLs or the engine command, the
// static model list, the local-first knobs — and the load-time
// refusals that keep every lane in it honest. Split out of main.go
// for the file-length cap (#9): the daemon wiring above and this
// config layer below are different readers' code.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/engine"
	"github.com/mcdonc/inferguild/beadle/internal/verify"
	"github.com/mcdonc/inferguild/protocol"
)

// engineFile is the on-disk half of engine.Config: the parts an
// operator writes down — identity, the external engine URLs or the
// engine command, the static phase-0 model list, and the
// local-first knobs (issue #22's config task: probe cadence,
// thresholds, grace period — every value optional, zero or absent
// meaning the honest default). The URL half is a map (#81): a
// shared top-level url that attached models resolve to, a per-model
// url for engines that serve one model per process, either or
// both. The runtime half — defaults, timings, endpoint derivation —
// is engine.Config's own, at Run:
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
	// probe cadence; default 30
	ProbeIntervalS float64 `json:"probe_interval_s"`
	// N× baseline; default 4
	ProbeCollapse float64 `json:"probe_collapse"`
	// absolute floor; default 250
	ProbeFloorMS int `json:"probe_floor_ms"`
	// K clean probes; default 2
	ProbeRecoverCount int `json:"probe_recover_count"`
	// spawn-mode reload attempts; default 30
	ReloadIntervalS float64 `json:"reload_interval_s"`
	// in-flight grace period; default 10
	PauseDrainS float64 `json:"pause_drain_s"`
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
		return fmt.Errorf(
			"engine config %s: no identity (hello.daemon.engine must be honest)",
			path,
		)
	case !f.urlMode() && len(f.Command) == 0:
		return fmt.Errorf("engine config %s: neither url nor command", path)
	case f.urlMode() && len(f.Command) > 0:
		return fmt.Errorf(
			"engine config %s: url and command are mutually exclusive",
			path,
		)
	case f.urlMode() && len(f.Models) == 0:
		return fmt.Errorf("engine config %s: no models", path)
	case f.Parallel < 0:
		return fmt.Errorf(
			"engine config %s: parallel %d is negative",
			path,
			f.Parallel,
		)
	case !f.urlMode() && f.Parallel != 0:
		return fmt.Errorf(
			"engine config %s: parallel is attach mode's knob (the engine's slots, "+
				"#82) — command mode sizes each child with its model's parallel",
			path,
		)
	}
	if f.urlMode() {
		for i, m := range f.Models {
			if m.Parallel != 0 {
				return fmt.Errorf(
					"engine config %s: model %d (%q) sets parallel — attach slots are the "+
						"engine's (#82): set parallel at the config's top level, not on the "+
						"model",
					path,
					i,
					m.ID,
				)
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
			return fmt.Errorf(
				"engine config %s: model %d without an id",
				path,
				i,
			)
		}
		if seen[m.ID] {
			return fmt.Errorf(
				"engine config %s: duplicate model id %q",
				path,
				m.ID,
			)
		}
		seen[m.ID] = true
		if attach && m.URL == "" && f.URL == "" {
			return fmt.Errorf(
				"engine config %s: model %q names no url and the config has no shared "+
					"one — the map needs one or the other (#81)",
				path,
				m.ID,
			)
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
//
// The container lane (#89) is attach mode's hash rung, and its
// company rules are the same fail-loud shape: a container in spawn
// mode is the guild-built engine loading a member-declared
// directory — refused; a container beside a source is two weights
// lanes on one model — refused; a container without a path has
// nothing to hash — refused; and a format outside the catalog's
// three is a typo the catalog would refuse later, so it is refused
// here where the operator's eye still is.
func (f engineFile) checkLanes(m engine.ModelSpec, path string) error {
	if m.Source != "" && m.Path != "" {
		return fmt.Errorf(
			"engine config %s: model %q names source %q beside a weights path — the "+
				"local source stub is the external-engine lane's; spawn mode fetches "+
				"from the manifest url",
			path,
			m.ID,
			m.Source,
		)
	}
	if m.Container != "" {
		if !f.urlMode() {
			return fmt.Errorf(
				"engine config %s: model %q names container %q in spawn mode — the "+
					"container lane is attach mode's; spawn mode loads what the manifest's "+
					"files name",
				path,
				m.ID,
				m.Container,
			)
		}
		if m.Source != "" {
			return fmt.Errorf(
				"engine config %s: model %q names container %q beside source %q — one "+
					"weights lane per model",
				path,
				m.ID,
				m.Container,
				m.Source,
			)
		}
		if m.Path == "" {
			return fmt.Errorf(
				"engine config %s: model %q names container %q without a path — name "+
					"the directory the container lies in",
				path,
				m.ID,
				m.Container,
			)
		}
		switch m.Container {
		case protocol.ContainerGGUF,
			protocol.ContainerRad,
			protocol.ContainerSafetensors:
		default:
			return fmt.Errorf(
				"engine config %s: model %q names container %q — the containers the "+
					"catalog blesses are gguf, rad, and safetensors",
				path,
				m.ID,
				m.Container,
			)
		}
	}
	if m.Source == "" && m.Path == "" {
		if !f.urlMode() {
			return fmt.Errorf(
				"engine config %s: model %q names neither path nor source — there is "+
					"nothing on disk to verify against",
				path,
				m.ID,
			)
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
// weights, so dev hashes a real local file instead), a path-less
// model in URL mode is attached — the engine holds the weights, the
// verifier holds nothing — and an attached model that names a
// container (#89) points at the directory the container lies in,
// hashed in place for the hash rung. Attached reads the map
// (#81): the model's own url makes it attached as surely as the
// shared one.
func modelLocations(f engineFile) []verify.ModelLoc {
	locs := make([]verify.ModelLoc, 0, len(f.Models))
	for _, m := range f.Models {
		locs = append(locs, verify.ModelLoc{
			ID:        m.ID,
			Base:      m.Path,
			Source:    m.Source,
			Attached:  f.urlMode() && m.Path == "" && m.Source == "",
			Container: m.Container,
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
	case f.ProbeIntervalS < 0 || f.ReloadIntervalS < 0 || f.PauseDrainS < 0 ||
		f.ProbeFloorMS < 0:
		return fmt.Errorf(
			"engine config %s: local-first timings must be zero (default) or positive",
			path,
		)
	case f.ProbeCollapse < 0 || (f.ProbeCollapse > 0 && f.ProbeCollapse <= 1):
		return fmt.Errorf(
			"engine config %s: probe_collapse must exceed 1 (zero = the default)",
			path,
		)
	case f.ProbeRecoverCount < 0 || (f.ProbeRecoverCount > 0 &&
		f.ProbeRecoverCount < 1):
		return fmt.Errorf(
			"engine config %s: probe_recover_count must be at least 1 (zero = the "+
				"default)",
			path,
		)
	case f.PauseDrainS > maxPauseDrainS:
		return fmt.Errorf(
			"engine config %s: pause_drain_s must be at most %ds — the CLI's reply "+
				"budget (ctl.ResponseTimeout) is 30s, and a grace period past it "+
				"answers `beadle pause` with a timeout while the daemon does exactly "+
				"what it was configured to do",
			path,
			maxPauseDrainS,
		)
	}
	return nil
}

// verifierConfig translates the engine config into the verifier's
// tuning (#43): the pinned key, the pinned build, the models' on-disk
// locations, and the attach flag — urlMode, the same map-aware
// definition the supervisor and the config layer use. One definition
// of attach mode answers for the whole daemon: engine_build_min
// floors guild-built nodes only (#83), and the never-fetch rule
// covers every attached shape (#89) — a shared url and a per-model
// url map alike. runDaemon and the wiring test build the store
// through this one constructor, so the wiring the test pins is the
// wiring production runs.
func verifierConfig(
	f engineFile,
	keyPath string,
	log *slog.Logger,
) verify.Config {
	return verify.Config{
		KeyPath:  keyPath,
		Build:    verify.ParseEngineBuild(f.Identity),
		Attached: f.urlMode(),
		Models:   modelLocations(f),
		Log:      log,
	}
}

// maxPauseDrainS bounds pause_drain_s against the control channel's
// reply budget: the CLI waits for the transition's effects (the
// drain included), so the two must stay related.
const maxPauseDrainS = 25
