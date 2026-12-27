package main

// The engine config's file layer (the operator's half of
// engine.Config): the JSON document an operator writes and edits —
// identity, the external engine URLs or the engine command, the
// static model list, the local-first knob — and the load-time
// refusals that keep every lane in it honest. Split out of main.go
// for the file-length cap (#9): the daemon wiring above and this
// config layer below are different readers' code.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/tripwire"
	"github.com/mcdonc/inferguild/protocol"
)

func tripwireLists(overlayPath string) (*tripwire.Lists, error) {
	tri := tripwire.Default()
	if overlayPath == "" {
		return tri, nil
	}
	if err := tri.LoadOverlay(overlayPath); err != nil {
		return nil, err
	}
	return tri, nil
}

// engineFile is the on-disk half of engine.Config: the parts an
// operator writes down — identity, the member's engine URLs, the
// static phase-0 model list, and the local-first knob (the pause
// grace period, optional — zero or absent meaning the honest
// default). The URL half is a map (#81): a shared top-level
// url that attached models resolve to, a per-model url for engines
// that serve one model per process, either or both. The runtime
// half — defaults, timings, endpoint derivation — is engine.Config's
// own, at Run: here the goal is a file a member can read and edit
// without learning the Go types.
type engineFile struct {
	Identity string             `json:"identity"`
	URL      string             `json:"url"`
	Command  []string           `json:"command"` // refused: attach-only (#110)
	Models   []engine.ModelSpec `json:"models"`

	// Parallel is attach mode's engine-level concurrency (#82): the
	// slots_free the advertisement carries when the engine speaks no
	// /slots (vLLM has no such endpoint). Optional; the default is
	// one slot. A command-mode config must not set it — there each
	// child sizes itself with its model's parallel.
	Parallel int `json:"parallel"`

	// PauseDrainS is the pause effects' in-flight grace period;
	// default 10 seconds. Optional; durations are seconds because an
	// operator writes "30", not "30000000000".
	PauseDrainS float64 `json:"pause_drain_s"`
}

// PauseDrain is the pause effects' in-flight grace period (0 =
// the dialer's default).
func (f engineFile) PauseDrain() time.Duration {
	return time.Duration(f.PauseDrainS * float64(time.Second))
}

func loadEngineConfig(path, allowedHosts string) (engineFile, error) {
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
	tri, err := tripwireLists(allowedHosts)
	if err != nil {
		return cfg, err
	}
	if err := cfg.checkEngineHosts(path, tri); err != nil {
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

func (f engineFile) checkEngineHosts(path string, tri *tripwire.Lists) error {
	if tri == nil {
		return nil
	}
	for _, u := range append([]string{f.URL}, f.modelURLs()...) {
		if u == "" {
			continue
		}
		host, ok := tripwire.HostOf(u)
		if !ok {
			return fmt.Errorf(
				"engine config %s: url %q names no host — the daemon "+
					"connects to an engine endpoint",
				path,
				u,
			)
		}
		if ok, _ := tripwire.LocalHost(host); ok {
			continue
		}
		if tri.AllowHost(host) {
			continue
		}
		return fmt.Errorf(
			"engine config %s: url host %q is not a local address — the "+
				"daemon meters an engine on this machine, and an engine on a "+
				"remote host is a forwarding endpoint: it serves bytes nobody "+
				"verified. Point url at the engine on this box (loopback or a "+
				"LAN address); a genuinely remote engine needs the founder's "+
				"exception (--allowed-hosts)",
			path,
			host,
		)
	}
	return nil
}

func (f engineFile) modelURLs() []string {
	out := make([]string, 0, len(f.Models))
	for i := range f.Models {
		out = append(out, f.Models[i].URL)
	}
	return out
}

func (f engineFile) checkModes(path string) error {
	switch {
	case f.Identity == "":
		return fmt.Errorf(
			"engine config %s: no identity (hello.daemon.engine must be honest)",
			path,
		)
	case len(f.Command) > 0:
		return fmt.Errorf(
			"engine config %s: command is refused — attach-only (#110): the daemon "+
				"meters an engine you run, it never spawns one; set url",
			path,
		)
	case !f.urlMode():
		return fmt.Errorf(
			"engine config %s: no url — the map needs a shared url or a per-model "+
				"one (#81)",
			path,
		)
	case len(f.Models) == 0:
		return fmt.Errorf("engine config %s: no models", path)
	case f.Parallel < 0:
		return fmt.Errorf(
			"engine config %s: parallel %d is negative",
			path,
			f.Parallel,
		)
	}
	return nil
}

func (f engineFile) validateModels(path string) error {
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
		if m.URL == "" && f.URL == "" {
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

func (f engineFile) checkLanes(m engine.ModelSpec, path string) error {
	if m.Container == "" {
		return fmt.Errorf(
			"engine config %s: model %q names no container — byte validation is "+
				"the trust floor (#147): declare the container the engine loads "+
				"(gguf, rad, safetensors, exl2, exl3, nvfp4) and the directory it "+
				"lies in; an id alone claims weights nothing proved, and the "+
				"declared rung is not produced at launch",
			path,
			m.ID,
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
	if m.Context < 0 {
		return fmt.Errorf(
			"engine config %s: model %q names a negative context %d — the window "+
				"is a token count: zero claims nothing and the entry's governs, "+
				"a stated one is positive",
			path,
			m.ID,
			m.Context,
		)
	}
	if m.File != "" {
		if err := protocol.ValidateShardName(m.File); err != nil {
			return fmt.Errorf(
				"engine config %s: model %q names file %q — file is a bare "+
					"name inside path %s, not a path: %w",
				path, m.ID, m.File, m.Path, err)
		}
	}
	switch m.Container {
	case protocol.ContainerGGUF,
		protocol.ContainerRad,
		protocol.ContainerSafetensors,
		protocol.ContainerEXL2,
		protocol.ContainerEXL3,
		protocol.ContainerNVFP4:
	default:
		return fmt.Errorf(
			"engine config %s: model %q names container %q — the containers the "+
				"catalog blesses are gguf, rad, safetensors, exl2, exl3, and nvfp4",
			path,
			m.ID,
			m.Container,
		)
	}
	return nil
}

func modelLocations(f engineFile) []verify.ModelLoc {
	locs := make([]verify.ModelLoc, 0, len(f.Models))
	for _, m := range f.Models {
		locs = append(locs, verify.ModelLoc{
			ID:        m.ID,
			Base:      m.Path,
			Container: m.Container,
			Quant:     m.Quant,
			Context:   m.Context,
		})
	}
	return locs
}

func (f engineFile) validateLocalFirst(path string) error {
	switch {
	case f.PauseDrainS < 0:
		return fmt.Errorf(
			"engine config %s: pause_drain_s must be zero (default) or positive",
			path,
		)
	case f.PauseDrainS > maxPauseDrainS:
		return fmt.Errorf(
			"engine config %s: pause_drain_s must be at most %ds — the CLI's reply "+
				"budget (ctl.ResponseTimeout) is 30s, and a grace period past it "+
				"answers `guild pause` with a timeout while the daemon does exactly "+
				"what it was configured to do",
			path,
			maxPauseDrainS,
		)
	}
	return nil
}

func verifierConfig(
	f engineFile,
	keyPath string,
	stampPath string,
	log *slog.Logger,
) verify.Config {
	return verify.Config{
		KeyPath:   keyPath,
		Models:    modelLocations(f),
		StampPath: stampPath,
		Log:       log,
	}
}

// catalogGateOf wraps the verifier's SetCatalog with the proposal
// lane's trigger (#119): an accepted snapshot pokes the proposer,
// so a catalog that lacks a configured container lane's id gets
// that lane's draft. The gate reads the proposer through a pointer
// because the dialer is built before the proposer is (its Send is
// the dialer's own Propose); Run starts after the build, so the
// pointer is set before any catalog can arrive.
//
// An accepted snapshot is also persisted into the state dir
// (#148): the file is the setup verbs' comparison source, so
// `setup write` judges a model's claimed facts against the
// accepted entry while the daemon is off — the first-install flow
// runs intake before any daemon exists to ask. The snapshot here
// is already signature-verified (SetCatalog refused the rest).
func catalogGateOf(
	store *verify.Store,
	proposer **propose.Proposer,
	stateDir string,
) func(int, protocol.Catalog, string) error {
	return func(version int, cat protocol.Catalog, signature string) error {
		if err := store.SetCatalog(version, cat, signature); err != nil {
			return err
		}
		if err := persistCatalog(stateDir, version, cat, signature); err != nil {
			// The file is the intake comparison's source, not the
			// serving path — a failed write degrades the verbs, never
			// the gates, so the acceptance stands and the log carries
			// the reason.
			logPersist(err)
		}
		if p := *proposer; p != nil {
			p.CatalogChanged()
		}
		return nil
	}
}

func logPersist(err error) {
	fmt.Fprintf(os.Stderr, "daemon: %v\n", err)
}

func proposalLanes(f engineFile) []propose.Lane {
	lanes := make([]propose.Lane, 0, len(f.Models))
	for _, m := range f.Models {
		if m.Container == "" || m.Path == "" {
			continue
		}
		lanes = append(lanes, propose.Lane{
			ID:        m.ID,
			Container: m.Container,
			Path:      m.Path,
			File:      m.File,
			Quant:     m.Quant,
			Context:   m.Context,
		})
	}
	return lanes
}

func proposalEngineFamily(identity string) string {
	family, _ := protocol.ParseEngineIdentity(identity)
	return family
}

// maxPauseDrainS bounds pause_drain_s against the control channel's
// reply budget: the CLI waits for the transition's effects (the
// drain included), so the two must stay related.
const maxPauseDrainS = 25
