package main

// The write verb (#148): the four facts (id, container, path,
// quant, context) in through flags, engine.json out through the
// same validators the daemon boots with. What the daemon would
// refuse at its next restart, write refuses now — the wizard's
// real value was never the prompts; it was "a wrong path fails
// now, not silently days later."
//
// The catalog half is "once linked": when the state dir holds an
// accepted snapshot (catalogfile.go), the entry for the id
// prefills absent facts and arbitrates the given ones. A
// divergence warns; it refuses when the entry carries an artifact
// set in the member's container, because the hash lane would
// refuse the mismatch at serve time anyway (#89, #143) — the
// refusal belongs at intake, where the fix is one re-run away.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
	"github.com/spf13/cobra"
)

func defaultStateDir() string {
	// XDG: $XDG_STATE_HOME, else ~/.local/state. The /var fallback
	// is root's shape, reached only when $HOME is unset — a daemon
	// context, not a member at a keyboard.
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "guild")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "guild")
	}
	return "/var/lib/guild"
}

// setupWriteResult is write's JSON answer.
type setupWriteResult struct {
	Written      string   `json:"written"`
	Model        string   `json:"model"`
	HashLane     bool     `json:"hash_lane"`
	CatalogCheck string   `json:"catalog_check"`
	Warnings     []string `json:"warnings,omitempty"`
}

// catalog-check verdicts, as the JSON carries them.
const (
	checkMatched = "matched" // the accepted entry's words and bytes agree
	checkWarned  = "warned"  // words diverge where only words exist
	checkNone    = "none"    // no entry, or no accepted catalog yet
)

// runSetupWrite answers `setup write`: merge the four facts into
// the engine config, judge them against the accepted catalog when
// one exists, validate the whole document the way boot will, and
// write it atomically. Exit 0 means the daemon will boot this.
// The credential checks mirror boot as far as this shell allows.
// An api_key variable unset here is a warning. The key-conflict
// check compares the keys that resolve here; a key this shell
// cannot read is left to boot, which reads the service's
// environment and may resolve it to a conflicting value. Boot is
// the authority for those, and refuses at restart.
func runSetupWrite(cmd *cobra.Command, args []string) int {
	id, _ := cmd.Flags().GetString("id")
	container, _ := cmd.Flags().GetString("container")
	path, _ := cmd.Flags().GetString("path")
	file, _ := cmd.Flags().GetString("file")
	quant, _ := cmd.Flags().GetString("quant")
	context, _ := cmd.Flags().GetInt("context")
	gpuName, _ := cmd.Flags().GetString("gpu-name")
	gpuBackend, _ := cmd.Flags().GetString("gpu-backend")
	gpuMemoryModel, _ := cmd.Flags().GetString("gpu-memory-model")
	gpuVRAM, _ := cmd.Flags().GetInt("gpu-vram")
	engineURL, _ := cmd.Flags().GetString("engine-url")
	identity, _ := cmd.Flags().GetString("engine-identity")
	state, _ := cmd.Flags().GetString("state")
	enginePath, _ := cmd.Flags().GetString("engine")
	healthPath, _ := cmd.Flags().GetString("health-path")
	apiKeyEnv, _ := cmd.Flags().GetString("engine-api-key-env")
	parallel, _ := cmd.Flags().GetInt("parallel")
	if id == "" {
		setupNote("write needs --id")
		return 2
	}
	// A stated zero is the member's typo, not an absent flag: the
	// concurrency is a slot count, and a gate of none turns away
	// every job. The refusal lands here, at intake, where the run's
	// own flag is named (#531).
	if cmd.Flags().Changed("parallel") && parallel < 1 {
		setupNote("--parallel %d is less than one — the engine's "+
			"running concurrency is at least one slot (#382)", parallel)
		return 2
	}
	if enginePath == "" {
		enginePath = filepath.Join(state, "engine.json")
	}
	w, err := writeConfig(writeInput{
		id:             id,
		container:      container,
		path:           path,
		file:           file,
		measure:        true, // setup write refuses what the lane would (#421)
		quant:          quant,
		context:        context,
		gpuName:        gpuName,
		gpuBackend:     gpuBackend,
		gpuMemoryModel: gpuMemoryModel,
		gpuVRAM:        gpuVRAM,
		engineURL:      engineURL,
		identity:       identity,
		state:          state,
		enginePath:     enginePath,
		healthPath:     healthPath,
		apiKeyEnv:      apiKeyEnv,
		parallel:       parallel,
	})
	if err != nil {
		setupPrint(struct {
			Error string `json:"error"`
		}{Error: err.Error()})
		return 1
	}
	setupPrint(w)
	return 0
}

// writeInput carries the flags writeConfig resolves.
type writeInput struct {
	id, container, path, file, quant string
	// The appliance lane's gpu override (#481): the member's
	// declaration of the serving box's hardware. All four empty reads
	// as "this run states no override", so a standing override in the
	// config is kept. See applyGPUOverride.
	gpuName, gpuBackend, gpuMemoryModel string
	gpuVRAM                             int
	// measure runs the proposal lane's set detection on the
	// written facts — setup write's contract (#421). Attach
	// shares writeConfig without it: its tests pin disk-less
	// writes, and its callers arbitrate the disk separately.
	measure             bool
	context             int
	engineURL, identity string
	state, enginePath   string
	// healthPath is the --health-path flag (#505): the shallow
	// probe's path, the engine's own choice — /health by default,
	// /healthz on the K8s-shaped engines. Empty states nothing, so a
	// standing value in the config is kept.
	healthPath string
	// parallel is the --parallel flag (#531): the engine's claimed
	// concurrency when it speaks no /slots (#82), the number the
	// daemon gates jobs on (#381). Zero states nothing, so a standing
	// value in the config is kept; a negative is the caller's typo
	// and refuses at intake.
	parallel int
	// apiKeyEnv names the environment variable holding the engine's
	// API key (#153). writeConfig records it as the config's
	// $-form api_key, so the secret stays out of the file. Empty
	// leaves any standing key in place.
	apiKeyEnv string
}

// writeConfig is write's whole logic on one input, so tests can
// drive it without a flag set. The steps are the contract's
// order: existing config, catalog prefill, comparison, boot-path
// validation, atomic write. Each step is its own function; this is
// the pipeline, not the logic.
func writeConfig(in writeInput) (*setupWriteResult, error) {
	cfg, err := readOrEmptyConfig(in.enginePath)
	if err != nil {
		return nil, err
	}
	res := &setupWriteResult{Model: in.id}
	if cfg.Identity == "" && in.identity != "" {
		cfg.Identity = in.identity
		res.Warnings = append(res.Warnings, "identity set: "+in.identity)
	}
	recordAPIKeyEnv(cfg, in.apiKeyEnv, res)
	pc, linked, err := readPersistedCatalog(in.state)
	if err != nil {
		return nil, err
	}
	spec, existingIdx := specFor(cfg, in.id)
	// The map's write half (#394): the run's URL lands on the model
	// when it differs from the standing shared one, never under the
	// models the shared URL already covers — re-pointing those is
	// the no-model run's explicit act.
	applyModelURL(cfg, &spec, in.engineURL, res)
	if err := applyFacts(in, &spec); err != nil {
		return nil, err
	}
	if err := applyIntakeOverrides(in, cfg, res); err != nil {
		return nil, err
	}
	entry := catalogEntryOf(pc, linked, in.id)
	// The byte floor's answer to the declared lane (#481): an
	// entry that blesses bytes is a bytes contract, and a config
	// that claims none cannot serve it. The guard runs before the
	// prefill — the prefill would promote a sole set's container
	// onto the spec and bury this remedy under the half-lane
	// refusal, whose path remedy a box member cannot follow.
	if spec.Container == "" && spec.Path == "" && entryHasBytes(entry) {
		return nil, refuseDeclaredAgainstBytes(entry)
	}
	prefillFromEntry(entry, &spec, res)
	// The lane facts refuse first: a config the daemon refuses to
	// produce (#147) never reaches the comparison, and the declared-
	// rung note never fires for a spec the refusal has already
	// named.
	if err := refuseLaneFacts(in, &spec, res); err != nil {
		return nil, err
	}
	if err := compareOrMeasure(entry, in, spec, res, linked); err != nil {
		return nil, err
	}
	mergeSpec(cfg, spec, existingIdx, in.id)
	if err := validateBootPath(cfg, in.enginePath); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("engine config: %w", err)
	}
	if err := writeOwned(in.enginePath, append(b, '\n')); err != nil {
		return nil, err
	}
	res.Written = in.enginePath
	return res, nil
}

// compareOrMeasure holds the draft's two catalog guards: the
// comparison when the persisted catalog carries the entry, and
// the measurement the proposal lane will run when it does not
// (#421). An uncataloged id is drafted from the directory alone,
// so a directory holding two containers of the format, or none,
// refuses here, not in the daemon journal at boot. A cataloged
// id's set is the entry's, and compareSet arbitrates it instead.
// The declared (appliance) lane (#481) has no directory: its
// proposal drafts from the declared facts, so there is nothing
// here to measure.
func compareOrMeasure(
	entry protocol.ModelEntry,
	in writeInput,
	spec engine.ModelSpec,
	res *setupWriteResult,
	linked bool,
) error {
	if entry.ID != "" {
		verdict, cerr := compareEntry(entry, spec)
		if cerr != nil {
			return cerr
		}
		res.CatalogCheck = verdict.kind
		res.Warnings = append(res.Warnings, verdict.warnings...)
		return nil
	}
	if in.measure && spec.Container != "" && spec.Path != "" {
		if _, err := propose.ContainerFilesNamed(
			spec.Container, spec.Path, spec.File,
		); err != nil {
			return fmt.Errorf(
				"model %s: the container does not measure: %w",
				in.id, err)
		}
	}
	noteCatalog(linked, in.id, res)
	return nil
}

// recordAPIKeyEnv records the --engine-api-key-env flag on the
// config (#153): the $VAR form only, so the secret stays out of the
// file. An unset variable in this shell is a warning, not a refusal:
// the daemon resolves the variable from the service's environment at
// boot, and that environment may differ from the installer's shell.
func recordAPIKeyEnv(
	cfg *engineFile, apiKeyEnv string, res *setupWriteResult,
) {
	if apiKeyEnv == "" {
		return
	}
	cfg.APIKey = "$" + apiKeyEnv
	val, ok := os.LookupEnv(apiKeyEnv)
	if !ok {
		res.Warnings = append(res.Warnings,
			"api_key names $"+apiKeyEnv+", which is unset in this "+
				"shell — the daemon reads it from the service's "+
				"environment at boot, and refuses there if the "+
				"service lacks it too")
	} else if val == "" {
		res.Warnings = append(res.Warnings,
			"api_key names $"+apiKeyEnv+", which is set but empty in "+
				"this shell — the daemon reads it from the service's "+
				"environment at boot, and an empty value refuses there")
	}
}

// repointEngineURL re-points a kept config's engine URL: `guild
// attach`'s no-model run with --engine-url (the club follows your
// engine). The models the old URL served leave the offer —
// JOINING's promise, honored here (#394) — while models with their
// own URLs keep them: the shared URL never served those. A drop
// that would leave no models refuses instead: the write path
// never produces a config the daemon refuses to boot, and the
// refusal names the re-attach that moves the models instead. The
// read, the change note, the boot-path validation, and the atomic
// write are write's own — one pipeline, so a re-point cannot
// drift from a write. An --engine-api-key-env flag on the run
// replaces the recorded credential the same way write's does, an
// --health-path flag replaces the recorded health path the same way
// (#505), and a --parallel flag replaces the recorded concurrency
// the same way (#531) — its change note names the restart that
// applies it, for the daemon reads the config at boot and no
// control verb reloads it.
func repointEngineURL(
	enginePath, url, apiKeyEnv, healthPath string, parallel int,
) (string, error) {
	cfg, err := readOrEmptyConfig(enginePath)
	if err != nil {
		return "", err
	}
	res := &setupWriteResult{}
	old := cfg.URL
	// The drop is the url re-point's own move: a run that states
	// no URL (a credential, a health path, or a parallel alone)
	// re-points nothing, so every model keeps its lane.
	if url != "" && old != "" && old != url {
		dropped := dropResolvedTo(cfg, old)
		if len(cfg.Models) == 0 {
			return "", fmt.Errorf(
				"re-point %s -> %s would drop every model (%s) and "+
					"leave the config with none — attach the models the "+
					"new engine serves instead: one --model run each at "+
					"the new --engine-url",
				old, url, strings.Join(dropped, ", "))
		}
		if len(dropped) > 0 {
			res.Warnings = append(res.Warnings,
				"the old url's models left the offer: "+
					strings.Join(dropped, ", "))
		}
	}
	applyURL(cfg, url, res)
	recordAPIKeyEnv(cfg, apiKeyEnv, res)
	if err := applyHealthPathValue(cfg, healthPath, res); err != nil {
		return "", err
	}
	before := cfg.Parallel
	if err := applyParallelValue(cfg, parallel, res); err != nil {
		return "", err
	}
	// The restart note rides only a parallel that moved: the gate
	// is the daemon's own state, and no control verb reloads the
	// config, so the member's restart is the change's second half.
	if cfg.Parallel != before {
		res.Warnings = append(res.Warnings,
			"the daemon reads engine.json at boot — restart it to "+
				"gate on the new parallel")
	}
	note := strings.Join(res.Warnings, "; ")
	if err := validateBootPath(cfg, enginePath); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", fmt.Errorf("engine config: %w", err)
	}
	if err := writeOwned(enginePath, append(b, '\n')); err != nil {
		return "", err
	}
	return note, nil
}

func catalogEntryOf(
	pc *persistedCatalog,
	linked bool,
	id string,
) protocol.ModelEntry {
	if !linked {
		return protocol.ModelEntry{}
	}
	entry, _ := pc.entryByID(id)
	return entry
}

// applyURL swaps the config's shared URL — the re-point's move,
// never a model run's (#394): a write that re-pointed the shared
// URL under kept models would send their jobs to an engine that
// never loaded them.
func applyURL(cfg *engineFile, url string, res *setupWriteResult) {
	if url == "" {
		return
	}
	if cfg.URL != "" && cfg.URL != url {
		res.Warnings = append(res.Warnings,
			"engine url changed: "+cfg.URL+" -> "+url)
	}
	cfg.URL = url
}

// applyModelURL settles where a model's run URL lands (#81, #394):
// the shared URL on a config without one, the shared lane when the
// run's URL matches it, and the model's own url when the run names
// a different engine — the one-process-per-model shape, writable
// from the CLI instead of hand-edited engine.json.
func applyModelURL(
	cfg *engineFile,
	spec *engine.ModelSpec,
	url string,
	res *setupWriteResult,
) {
	if url == "" {
		return
	}
	switch cfg.URL {
	case url:
		// the shared URL already covers this model; the own-url
		// lane stays empty so the map reads clean
		if spec.URL != "" {
			res.Warnings = append(res.Warnings,
				"model url cleared: "+spec.URL+
					" (the shared url covers it)")
		}
		spec.URL = ""
	case "":
		if spec.URL != "" && spec.URL != url {
			res.Warnings = append(res.Warnings,
				"model url changed: "+spec.URL+" -> "+url)
		}
		cfg.URL = url
		spec.URL = ""
	default:
		if spec.URL != "" && spec.URL != url {
			res.Warnings = append(res.Warnings,
				"model url changed: "+spec.URL+" -> "+url)
		} else if spec.URL == "" {
			res.Warnings = append(res.Warnings,
				"model url set: "+url)
		}
		spec.URL = url
	}
}

// dropResolvedTo removes the models that resolve to url — the
// shared URL's own models, plus any whose per-model url names the
// same engine — and returns their ids. The caller re-points, so
// these models leave the offer with the old URL (#394); the member
// re-attaches what the new engine serves.
func dropResolvedTo(cfg *engineFile, url string) []string {
	if url == "" {
		return nil
	}
	var dropped []string
	kept := cfg.Models[:0]
	for _, m := range cfg.Models {
		resolved := m.URL
		if resolved == "" {
			resolved = url
		}
		if resolved == url {
			dropped = append(dropped, m.ID)
			continue
		}
		kept = append(kept, m)
	}
	cfg.Models = kept
	return dropped
}

// applyHealthPathValue is the write half and the re-point's half of
// the same move (#505): record the stated health path, warn on a
// change. A value the probe cannot send refuses here, at intake,
// where the run's own flag is named — not at the boot path's
// validation, where it would read as a hand-edited file.
func applyHealthPathValue(
	cfg *engineFile, healthPath string, res *setupWriteResult,
) error {
	if healthPath == "" {
		return nil
	}
	if err := engine.CheckHealthPathValue(healthPath); err != nil {
		return err
	}
	if cfg.HealthPath != "" && cfg.HealthPath != healthPath {
		res.Warnings = append(res.Warnings,
			"health path changed: "+cfg.HealthPath+" -> "+healthPath)
	}
	cfg.HealthPath = healthPath
	return nil
}

// applyIntakeOverrides applies this run's override intake to the
// config: the appliance lane's gpu (#481), the health path
// (#505), and the parallel (#531). Each empty input keeps the
// standing value; each stated one replaces its own. A stated
// value the probe cannot send, or a negative slot count, refuses
// here, at intake, where the member's own typo is named — not
// later at the boot path's validation, where it would read as a
// hand-edited file's.
func applyIntakeOverrides(
	in writeInput, cfg *engineFile, res *setupWriteResult,
) error {
	if err := applyGPUOverride(in, cfg); err != nil {
		return err
	}
	if err := applyHealthPathValue(cfg, in.healthPath, res); err != nil {
		return err
	}
	return applyParallelValue(cfg, in.parallel, res)
}

// applyParallelValue is the write half and the re-point's half of
// #531: record the stated concurrency, note a set and a change.
// The number is the member's claim, never a probe's (#382), so
// intake judges only its shape: a negative refuses here, where
// the run's own flag is named — not at the boot path's
// validation, where it would read as a hand-edited file's.
func applyParallelValue(
	cfg *engineFile, parallel int, res *setupWriteResult,
) error {
	if parallel == 0 {
		return nil
	}
	if parallel < 0 {
		return fmt.Errorf(
			"--parallel %d is negative — the engine's running "+
				"concurrency is a positive slot count (#382)",
			parallel)
	}
	switch {
	case cfg.Parallel == 0:
		res.Warnings = append(res.Warnings,
			fmt.Sprintf("parallel set: %d", parallel))
	case cfg.Parallel != parallel:
		res.Warnings = append(res.Warnings,
			fmt.Sprintf("parallel changed: %d -> %d",
				cfg.Parallel, parallel))
	}
	cfg.Parallel = parallel
	return nil
}

// applyGPUOverride writes this run's gpu override flags into the
// config (#481). All four empty reads as "this run states no
// override", so a standing override is kept; each stated field
// replaces its own, so a re-run can correct one fact without restating
// the rest. A negative vram is refused here, at intake, where the
// member's own typo is named — not later at the boot path's
// validation, where it would read as a hand-edited file. The
// override is validated (and required for the declared lane) by
// validateGPU at the boot path, which runs after the merge.
func applyGPUOverride(in writeInput, cfg *engineFile) error {
	if in.gpuName == "" && in.gpuBackend == "" &&
		in.gpuMemoryModel == "" && in.gpuVRAM == 0 {
		return nil
	}
	if in.gpuVRAM < 0 {
		return fmt.Errorf(
			"gpu vram %d is negative — memory is a byte count, never "+
				"negative",
			in.gpuVRAM)
	}
	if cfg.GPU == nil {
		cfg.GPU = &gpuOverride{}
	}
	if in.gpuName != "" {
		cfg.GPU.Name = in.gpuName
	}
	if in.gpuBackend != "" {
		cfg.GPU.Backend = in.gpuBackend
	}
	if in.gpuMemoryModel != "" {
		cfg.GPU.MemoryModel = in.gpuMemoryModel
	}
	if in.gpuVRAM > 0 {
		cfg.GPU.VRAMTotalMB = in.gpuVRAM
	}
	return nil
}

func applyFacts(in writeInput, spec *engine.ModelSpec) error {
	if in.container != "" {
		spec.Container = in.container
	}
	if in.path != "" {
		spec.Path = in.path
	}
	if in.file != "" {
		spec.File = in.file
	}
	if in.quant != "" {
		spec.Quant = in.quant
	}
	if in.context < 0 {
		return fmt.Errorf(
			"--context %d is negative — the window is a token count: "+
				"zero claims nothing and the entry's governs, a stated "+
				"one is positive",
			in.context)
	}
	if in.context > 0 {
		spec.Context = in.context
	}
	return nil
}

func prefillFromEntry(
	entry protocol.ModelEntry,
	spec *engine.ModelSpec,
	res *setupWriteResult,
) {
	if entry.ID == "" {
		return
	}
	if spec.Container == "" {
		if set, ok := soleArtifactSet(entry); ok {
			spec.Container = set.Format
			res.Warnings = append(res.Warnings,
				"container prefilled from the accepted entry: "+
					set.Format)
		}
	}
	if spec.Quant == "" && entry.Quant != "" {
		spec.Quant = entry.Quant
		res.Warnings = append(res.Warnings,
			"quant prefilled from the accepted entry: "+entry.Quant)
	}
	if spec.Context == 0 && entry.Context > 0 {
		spec.Context = entry.Context
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"context prefilled from the accepted entry: %d",
			entry.Context))
	}
}

func noteCatalog(
	linked bool,
	id string,
	res *setupWriteResult,
) {
	res.CatalogCheck = checkNone
	if !linked {
		res.Warnings = append(res.Warnings,
			"not linked yet — no accepted catalog to compare against")
		return
	}
	res.Warnings = append(res.Warnings,
		"the accepted catalog carries no entry for "+id+
			" — the proposal lane will draft it")
}

func refuseLaneFacts(
	in writeInput,
	spec *engine.ModelSpec,
	res *setupWriteResult,
) error {
	if spec.Container == "" && spec.Path == "" {
		// The declared/appliance lane (#481): no local artifact exists,
		// so nothing is fetched or hashed and the model advertises at
		// the declared rung. The declared facts are the claim. The gpu
		// override is required for this lane; validateGPU enforces it
		// against the whole config at the boot path.
		res.HashLane = false
		if spec.Quant == "" || spec.Context <= 0 {
			return fmt.Errorf(
				"model %s: the declared lane needs quant and context — the "+
					"proposal lane drafts the entry from them; name both (\u00a711)",
				in.id)
		}
		return nil
	}
	if spec.Container == "" || spec.Path == "" {
		return fmt.Errorf(
			"model %s: the hash lane needs container and path together — "+
				"byte validation is the trust floor (#147), so an id alone "+
				"claims weights nothing proved; name both (the weights must live "+
				"on this machine), not %s; an entry with neither is the declared "+
				"lane, not this one",
			in.id,
			pickWord("a path without a container",
				"a container without a path", spec.Container == ""),
		)
	}
	res.HashLane = true
	if spec.Quant == "" || spec.Context <= 0 {
		return fmt.Errorf(
			"model %s: the hash lane needs quant and context — the "+
				"proposal lane skips a lane that lacks them; name "+
				"both (\u00a711)", in.id)
	}
	return nil
}

func mergeSpec(
	cfg *engineFile,
	spec engine.ModelSpec,
	idx int,
	id string,
) {
	spec.ID = id
	if idx >= 0 {
		cfg.Models[idx] = spec
		return
	}
	cfg.Models = append(cfg.Models, spec)
}

func validateBootPath(cfg *engineFile, enginePath string) error {
	if err := cfg.checkModes(enginePath); err != nil {
		return err
	}
	if err := cfg.checkHealthPath(enginePath); err != nil {
		return err
	}
	if err := cfg.checkEngineHosts(enginePath); err != nil {
		return err
	}
	if err := cfg.validateModels(enginePath); err != nil {
		return err
	}
	if err := cfg.validateLocalFirst(enginePath); err != nil {
		return err
	}
	return cfg.validateAPIKeyConflicts()
}

func readOrEmptyConfig(path string) (*engineFile, error) {
	var cfg engineFile
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf(
			"parse %s: %w — write never overwrites a config it "+
				"cannot read; fix or remove the file first", path, err)
	}
	return &cfg, nil
}

func specFor(cfg *engineFile, id string) (engine.ModelSpec, int) {
	for i := range cfg.Models {
		if cfg.Models[i].ID == id {
			return cfg.Models[i], i
		}
	}
	return engine.ModelSpec{}, -1
}

func soleArtifactSet(e protocol.ModelEntry) (protocol.ArtifactSet, bool) {
	if len(e.Artifacts) == 1 {
		return e.Artifacts[0], true
	}
	return protocol.ArtifactSet{}, false
}

// entryVerdict is compareEntry's answer: the kind for the JSON and
// the warnings that explain it.
type entryVerdict struct {
	kind     string
	warnings []string
}

func compareEntry(
	entry protocol.ModelEntry,
	spec engine.ModelSpec,
) (*entryVerdict, error) {
	// The declared (appliance) lane (#481): no container, no local
	// set, so the blessed words alone arbitrate. A file-less entry
	// with matching words is the lane's own blessed shape — the
	// re-attach and the idempotent re-run land here. The write-path
	// guard already refused the bytes-contracted entries before the
	// prefill, so the entries reaching here carry none.
	if spec.Container == "" {
		v, werr := judgeWords(entry, spec)
		if werr != nil {
			return nil, werr
		}
		// The declared lane has no bytes to arbitrate a divergent
		// quant: the entry's word governs, and checkWords refuses
		// the same divergence at serve time (#147).
		if entry.Quant != "" && spec.Quant != "" &&
			!strings.EqualFold(entry.Quant, spec.Quant) {
			return nil, fmt.Errorf(
				"quant %q contradicts the accepted entry's %q — the "+
					"declared lane has no bytes to arbitrate (#147): put "+
					"the entry's word in the config, or ask the founder "+
					"to re-bless",
				spec.Quant, entry.Quant)
		}
		v.kind = checkMatched
		return v, nil
	}
	// The hash lane: spec.Container is non-empty here by
	// construction — refuseLaneFacts ran first, and the hash lane
	// needs the container and path together (#147).
	set, hasSet := artifactSet(entry, spec.Container)
	if !hasSet {
		return nil, refuseUnblessedContainer(entry, spec)
	}
	// The byte lane: the set is the contract. Words first, then
	// the file layout — names and sizes, the facts check reports
	// and the hash lane enforces.
	v, werr := judgeWords(entry, spec)
	if werr != nil {
		return nil, werr
	}
	v.kind = checkMatched
	return v, compareSet(set, spec)
}

func refuseUnblessedContainer(
	entry protocol.ModelEntry,
	spec engine.ModelSpec,
) error {
	if len(entry.Artifacts) == 0 {
		return fmt.Errorf(
			"the accepted entry for %s carries no artifact sets at "+
				"all — the byte floor (#147) leaves it unservable; "+
				"ask the founder to bless the set your engine loads",
			entry.ID)
	}
	formats := make([]string, 0, len(entry.Artifacts))
	for i := range entry.Artifacts {
		formats = append(formats, entry.Artifacts[i].Format)
	}
	return fmt.Errorf(
		"the accepted entry for %s blesses no %s artifact set — the "+
			"hash lane hashes the set the entry blesses, so this "+
			"container never serves; the entry blesses: %s",
		entry.ID, spec.Container, strings.Join(formats, ", "))
}

// refuseDeclaredAgainstBytes is the declared lane's mirror of
// refuseUnblessedContainer: the accepted entry is a bytes contract
// (artifact sets, or the legacy files manifest), so the byte floor
// (#147) stands. A declared model claims no bytes, so it cannot
// serve an entry whose contract is bytes. The member attaches with
// a path and hashes the set, or the founder re-blesses.
func refuseDeclaredAgainstBytes(entry protocol.ModelEntry) error {
	what := "a files manifest"
	formats := make([]string, 0, len(entry.Artifacts))
	for i := range entry.Artifacts {
		formats = append(formats, entry.Artifacts[i].Format)
	}
	if len(formats) > 0 {
		what = "artifact sets (" + strings.Join(formats, ", ") + ")"
	}
	return fmt.Errorf(
		"the accepted entry for %s blesses %s — the "+
			"byte floor (#147) stands and the declared lane claims no "+
			"bytes: attach the model with --path to hash the blessed "+
			"set, or ask the founder",
		entry.ID, what)
}

func judgeWords(
	entry protocol.ModelEntry,
	spec engine.ModelSpec,
) (*entryVerdict, error) {
	v := &entryVerdict{}
	if entry.Context > 0 && spec.Context > 0 &&
		spec.Context != entry.Context {
		return nil, fmt.Errorf(
			"context %d contradicts the accepted entry's %d — the "+
				"match is exact at every rung (#147): the entry's "+
				"number is the routing contract the relay's token "+
				"bands derive from; put the entry's number in the "+
				"config, or ask the founder to re-bless",
			spec.Context, entry.Context)
	}
	if entry.Quant != "" && spec.Quant != "" &&
		!strings.EqualFold(entry.Quant, spec.Quant) {
		v.warnings = append(v.warnings, fmt.Sprintf(
			"quant %q diverges from the accepted entry's %q — at the "+
				"hash rung the bytes arbitrate (#147): if these files "+
				"are the blessed set, the entry's word is the founder's "+
				"to correct; if they are not, the hash lane will "+
				"refuse them at serve time",
			spec.Quant, entry.Quant))
	}
	return v, nil
}

func compareSet(
	set protocol.ArtifactSet,
	spec engine.ModelSpec,
) error {
	if spec.File != "" {
		for _, f := range set.Files {
			if f.Name == "model.safetensors.index.json" {
				// An index set names its shards itself;
				// --file does not apply to it (#421).
				return fmt.Errorf(
					"file %q does not apply to an index set — the "+
						"index names the set's shards", spec.File)
			}
		}
		// The named container must be one the blessed set
		// carries (#421): a name the set does not hold would
		// leave the lane measuring a container the entry never
		// blessed.
		named := false
		for _, f := range set.Files {
			if f.Name == spec.File {
				named = true
				break
			}
		}
		if !named {
			return fmt.Errorf(
				"file %q is not a file of the accepted %s set — name "+
					"one of the set's files, or drop --file",
				spec.File, set.Format)
		}
	}
	for i := range set.Files {
		f := &set.Files[i]
		// The name rides in the signed set, but serve time applies
		// the spelling rule to exactly these bytes ("trusted for
		// who said a thing, not for how it was spelled") — intake
		// checks the same shape a pass would.
		if err := catalog.ValidShardName(f.Name); err != nil {
			return fmt.Errorf("entry file %q: %w", f.Name, err)
		}
		st, err := os.Stat(filepath.Join(spec.Path, f.Name))
		if err != nil {
			return fmt.Errorf(
				"the accepted entry names %s and %s does not hold it "+
					"— the hash lane would refuse at serve time",
				f.Name, spec.Path)
		}
		if st.Size() != f.Bytes {
			return fmt.Errorf(
				"%s is %d bytes here, %d in the accepted entry — the "+
					"hash lane would refuse at serve time",
				f.Name, st.Size(), f.Bytes)
		}
	}
	return nil
}

// writeOwned writes the config atomically and keeps it owned by
// the state dir's user: the daemon runs as a dedicated unprivileged
// user, and intake often runs as root — a root-owned config would
// be a file the daemon can no longer edit. The dir's owner wins
// when the file is new; the file's own owner wins when it exists.
func writeOwned(path string, b []byte) error {
	uid, gid := fileOwner(path)
	if err := atomicfile.WriteMode(path, b, 0o644); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf(
				"%w — the state dir belongs to the daemon's service "+
					"user; run the verbs with sudo (the config keeps "+
					"the daemon's ownership either way)", err)
		}
		return err
	}
	if uid >= 0 && os.Geteuid() == 0 {
		if chErr := os.Chown(path, uid, gid); chErr != nil {
			setupNote("could not keep %s owned by uid %d: %v",
				path, uid, chErr)
		}
	}
	return nil
}

func pickWord(a, b string, first bool) string {
	if first {
		return a
	}
	return b
}
