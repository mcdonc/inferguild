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
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/protocol"
)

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
	Identity string `json:"identity"`
	URL      string `json:"url"`
	// APIKey is the top-level engine credential (#153): the key every
	// attached model resolves to unless it names its own. It may name
	// an environment variable ($VAR), so the secret stays in the
	// engine's own launcher. APIKeyFile is its file counterpart: a
	// path whose contents are the key, trimmed of surrounding
	// whitespace. When both stand on the same level, api_key wins.
	// Endpoint and credential live together, here with the URL,
	// because auth is a property of the engine process exactly like
	// the port is.
	APIKey     string `json:"api_key,omitempty"`
	APIKeyFile string `json:"api_key_file,omitempty"`

	// HealthPath is the shallow probe's path (#505): the path the
	// daemon GETs on every engine endpoint instead of the contract's
	// /health. K8s-shaped engines (Olares One apps, among them)
	// answer /healthz. Empty keeps the default; the value is a bare
	// path — a leading slash, no whitespace, no query or fragment.
	HealthPath string `json:"health_path,omitempty"`

	Command []string           `json:"command"` // refused: attach-only (#110)
	Models  []engine.ModelSpec `json:"models"`

	// Parallel is attach mode's engine-level concurrency (#82): the
	// slots_free the advertisement carries when the engine speaks no
	// /slots (vLLM has no such endpoint). Optional; the default is
	// two slots (#526, matching #382's resolution). A command-mode
	// config must not set it — there each child sizes itself with
	// its model's parallel.
	Parallel int `json:"parallel"`

	// PauseDrainS is the pause effects' in-flight grace period;
	// default 10 seconds. Optional; durations are seconds because an
	// operator writes "30", not "30000000000".
	PauseDrainS float64 `json:"pause_drain_s"`

	// GPU is the member's declared gpu (#481): the serving box's
	// hardware, used for the advertisement's gpu object instead of
	// the OS probe. Optional for every config (#539): when absent
	// the OS probe labels the node; an appliance member declares it,
	// so the ad never carries the proxy box's classification. When
	// present, its vram_total_mb also rides the proposal frame.
	GPU *gpuOverride `json:"gpu,omitempty"`
}

// gpuOverride is the member's declared gpu (#481). The member names
// the serving box's hardware so the ad never carries the proxy
// box's OS-probed classification. Name, Backend, and MemoryModel
// always go out. VRAMTotalMB is zero unless the member states it:
// the field serializes unconditionally, and zero is the honest
// unstated value — the same rule the probe holds, that a VRAM field
// carries a measurement and never a guess.
type gpuOverride struct {
	Name        string `json:"name"`
	Backend     string `json:"backend"`
	MemoryModel string `json:"memory_model"`
	VRAMTotalMB int    `json:"vram_total_mb"`
}

// PauseDrain is the pause effects' in-flight grace period (0 =
// the dialer's default).
func (f engineFile) PauseDrain() time.Duration {
	return time.Duration(f.PauseDrainS * float64(time.Second))
}

// loadEngineConfig reads the engine config and validates it for the
// serve path. A nil logger discards. The hash lane's retired intake
// fields (#539) are stripped with a warning per field, not refused
// (#566): the state file is the operator's, the fields are dead, and
// a dead field must not block the boot — and with it the switch that
// would fix it. The strict half stays: checkLanes still refuses a
// populated field, and setup write's boot-path validation still
// routes through it.
func loadEngineConfig(path string, log *slog.Logger) (engineFile, error) {
	var cfg engineFile
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read engine config: %w", err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("parse engine config %s: %w", path, err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	stripLanes(&cfg, path, log)
	if err := cfg.checkModes(path); err != nil {
		return cfg, err
	}
	if err := cfg.checkHealthPath(path); err != nil {
		return cfg, err
	}
	if err := cfg.checkEngineHosts(path); err != nil {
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

// resolveAPIKeys is the runtime half of #153's credential. It returns
// the model list with each model's api_key resolved: the model's own
// api_key, else its api_key_file, else the top-level api_key, else the
// top-level api_key_file. A $VAR value is interpolated, and an unset
// variable refuses here, at config load — the daemon cannot reach an
// auth'd engine without the key, and a silent empty credential would
// surface later as a confusing 401. An unreadable key file refuses the
// same way. The on-disk engineFile keeps its raw values, so a config
// the daemon rewrites (a delist, say) carries the variable name or the
// file path, never the secret.
//
// Auth is a property of the engine process, like the port: one url,
// one key. Two models on one url that resolve to different keys is a
// contradictory config, and it refuses here — the endpoint probe
// sends one credential per url, and picking whichever model the config
// lists first would be silently order-dependent.
func (f engineFile) resolveAPIKeys() ([]engine.ModelSpec, error) {
	out := make([]engine.ModelSpec, len(f.Models))
	for i, m := range f.Models {
		key, err := f.resolveModelKey(m)
		if err != nil {
			return nil, fmt.Errorf("model %q: %w", m.ID, err)
		}
		m.APIKey = key
		out[i] = m
	}
	if err := f.checkOneKeyPerURL(out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkOneKeyPerURL refuses two models on one url that resolve to
// different keys. Auth is a property of the engine process, like the
// port: one url, one key. The endpoint probe sends one credential per
// url, so picking whichever model the config lists first would be
// silently order-dependent.
func (f engineFile) checkOneKeyPerURL(specs []engine.ModelSpec) error {
	first := map[string]string{} // url -> first model on it
	keys := map[string]string{}  // url -> the key it resolved to
	for _, m := range specs {
		// Group exactly as deriveEndpoints does: the model's own url,
		// else the shared one, then trailing slashes off. The order
		// matters only for a host-less url ("/"), which boot refuses
		// earlier and write now refuses too, but the two must agree.
		u := m.URL
		if u == "" {
			u = f.URL
		}
		u = strings.TrimRight(u, "/")
		if seen, ok := first[u]; ok && keys[u] != m.APIKey {
			return fmt.Errorf(
				"models %q and %q share the url %q but resolve to "+
					"different api_keys — auth is a property of the "+
					"engine process: one url, one key",
				seen, m.ID, u)
		}
		if _, ok := first[u]; !ok {
			first[u], keys[u] = m.ID, m.APIKey
		}
	}
	return nil
}

// validateAPIKeyConflicts runs the one-url-one-key check over the
// keys that resolve in this shell, so `setup write` refuses at
// intake the key conflicts visible in this shell. A key that does
// not resolve here — an unset variable, an unreadable file — is left
// out of the check rather than skipping it whole: this shell is not
// the service's, and boot is the authority for keys this shell
// cannot read. The residual is that a key left out here may resolve
// in the service's environment to a value that conflicts with a
// checked one; boot catches that at restart.
func (f engineFile) validateAPIKeyConflicts() error {
	specs := make([]engine.ModelSpec, 0, len(f.Models))
	for _, m := range f.Models {
		key, err := f.resolveModelKey(m)
		if err != nil {
			continue // unreadable here; boot is the authority for it
		}
		m.APIKey = key
		specs = append(specs, m)
	}
	return f.checkOneKeyPerURL(specs)
}

// resolveModelKey resolves one model's credential. The sources are
// tried in order: the model's own api_key, then its api_key_file, then
// the top-level api_key, then the top-level api_key_file. api_key
// overrides api_key_file at the same level, and the model's own source
// overrides the top-level one. A set api_key_file is an explicit
// choice of source: an empty file yields an empty key and does not
// fall through to the next source.
func (f engineFile) resolveModelKey(m engine.ModelSpec) (string, error) {
	if m.APIKey != "" {
		return interpolateAPIKey(m.APIKey)
	}
	if m.APIKeyFile != "" {
		return readAPIKeyFile(m.APIKeyFile)
	}
	if f.APIKey != "" {
		return interpolateAPIKey(f.APIKey)
	}
	if f.APIKeyFile != "" {
		return readAPIKeyFile(f.APIKeyFile)
	}
	return "", nil
}

// readAPIKeyFile reads a key from the named file, trimming surrounding
// whitespace so a trailing newline does not become part of the secret.
// An unreadable file refuses the boot, like an unset variable.
func readAPIKeyFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("api_key_file %q: %w", path, err)
	}
	return strings.TrimSpace(string(b)), nil
}

// interpolateAPIKey resolves one raw api_key value. $VAR is the whole
// interpolation: the name is everything after the $, no braces, and an
// unset or empty variable is an error. Any other value is a literal
// key, carried as-is.
func interpolateAPIKey(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !strings.HasPrefix(raw, "$") {
		return raw, nil
	}
	name := raw[1:]
	if name == "" {
		return "", fmt.Errorf("api_key %q names no variable", raw)
	}
	val, ok := os.LookupEnv(name)
	if !ok {
		return "", fmt.Errorf(
			"api_key %q names the variable %s, which is unset", raw, name,
		)
	}
	if val == "" {
		return "", fmt.Errorf(
			"api_key %q names the variable %s, which is set but empty",
			raw, name,
		)
	}
	return val, nil
}

// checkHealthPath refuses a health_path the probe cannot send
// (#505), naming the config file as the source. The value's shape is
// the engine package's rule (engine.CheckHealthPathValue).
func (f engineFile) checkHealthPath(path string) error {
	if err := engine.CheckHealthPathValue(f.HealthPath); err != nil {
		return fmt.Errorf("engine config %s: %w", path, err)
	}
	return nil
}

// checkEngineHosts refuses a config url that names no host: the
// daemon connects to an engine endpoint, and an endpoint needs an
// address. Any host will do — local or remote (#458).
func (f engineFile) checkEngineHosts(path string) error {
	for _, u := range append([]string{f.URL}, f.modelURLs()...) {
		if u == "" {
			continue
		}
		if hostOf(u) == "" {
			return fmt.Errorf(
				"engine config %s: url %q names no host — the daemon "+
					"connects to an engine endpoint",
				path,
				u,
			)
		}
	}
	return nil
}

// hostOf returns the host of one engine URL, or "" when the URL
// names none. A URL without a scheme is read as http. The port and
// path do not matter here: the check judges whether a host is named
// at all.
func hostOf(engineURL string) string {
	s := engineURL
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return u.Hostname()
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
	case !printableASCII(f.Identity):
		return fmt.Errorf(
			"engine config %s: identity is not printable ASCII — "+
				"edit the label in the file, or remove the file "+
				"and re-attach (hello.daemon.engine must be honest)",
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

// printableASCII reports whether s holds only printable ASCII,
// 0x20 through 0x7e. The label's contract (ENGINES.md): the
// advertisement carries the label's words to every guild.
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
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
		if err := checkLanes(m, path); err != nil {
			return err
		}
	}
	return f.validateGPU(path)
}

// validateGPU judges the member's declared gpu (#481). It is
// optional for every config (#539): absent, the OS probe labels the
// node; present, it must be whole — a name, a backend, and a memory
// model the hub accepts (discrete or unified,
// internal/hub/session.go). VRAM is optional — a member who states
// none sends zero, the honest unstated value.
func (f engineFile) validateGPU(path string) error {
	g := f.GPU
	if g == nil {
		return nil
	}
	if g.Name == "" {
		return fmt.Errorf(
			"engine config %s: the gpu override names no name — declare the "+
				"serving box's gpu name",
			path,
		)
	}
	if g.Backend == "" {
		return fmt.Errorf(
			"engine config %s: the gpu override names no backend — declare the "+
				"serving box's gpu backend",
			path,
		)
	}
	if g.MemoryModel != protocol.MemoryModelDiscrete &&
		g.MemoryModel != protocol.MemoryModelUnified {
		return fmt.Errorf(
			"engine config %s: the gpu override names memory_model %q — it must "+
				"be %q or %q",
			path,
			g.MemoryModel,
			protocol.MemoryModelDiscrete,
			protocol.MemoryModelUnified,
		)
	}
	if g.VRAMTotalMB < 0 {
		return fmt.Errorf(
			"engine config %s: the gpu override names a negative vram_total_mb "+
				"%d — memory is a byte count, never negative",
			path,
			g.VRAMTotalMB,
		)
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

// checkLanes refuses the hash lane's leftover fields (#539): the
// daemon never hashes again, so a config naming container, path, or
// file claims nothing. The serve path strips them with a warning,
// and the delist write strips them too, before this runs (#566);
// this refusal is setup write's hand — its boot-path validation
// still routes through it, and a config it refuses is one the
// operator edits by hand, the fix named in the refusal. The declared
// facts — quant, context, params — are the whole claim.
func checkLanes(m engine.ModelSpec, path string) error {
	switch {
	case m.Container != "":
		return refuseLaneField(path, m, "container", m.Container)
	case m.Path != "":
		return refuseLaneField(path, m, "path", m.Path)
	case m.File != "":
		return refuseLaneField(path, m, "file", m.File)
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
	if m.Params < 0 {
		return fmt.Errorf(
			"engine config %s: model %q names a negative params %d — a "+
				"parameter count is a count: zero claims nothing, the "+
				"honest unstated value (#539)",
			path,
			m.ID,
			m.Params,
		)
	}
	return nil
}

// laneFieldMsg names a hash lane's leftover field and the fix. One
// text, two hands: checkLanes refuses it as an error, stripLanes
// logs it as a warning while stripping.
func laneFieldMsg(
	path string, m engine.ModelSpec, field, value string,
) string {
	return fmt.Sprintf(
		"engine config %s: model %q names %s %q — the daemon no longer "+
			"hashes weights (#539): drop container, path, and file from "+
			"the model entry; the proposal carries the declared facts "+
			"only (id, quant, context, params)",
		path, m.ID, field, value,
	)
}

// stripLanes drops the hash lane's retired intake fields (#539) from
// every model entry, warning once per stripped field. This is the
// config's migration hand (#566): the fields claim nothing, nothing
// reads them, and a dead field must not take the daemon down — a
// crash loop here blocks the very switch that would fix it. The
// strict half stays: checkLanes still refuses a populated field, so
// setup write's boot-path validation keeps refusing a config that
// names them. The declared facts — quant, context, params — are the
// whole claim.
func stripLanes(cfg *engineFile, path string, log *slog.Logger) {
	for i := range cfg.Models {
		m := &cfg.Models[i]
		if m.Container != "" {
			log.Warn(laneFieldMsg(path, *m, "container", m.Container))
			m.Container = ""
		}
		if m.Path != "" {
			log.Warn(laneFieldMsg(path, *m, "path", m.Path))
			m.Path = ""
		}
		if m.File != "" {
			log.Warn(laneFieldMsg(path, *m, "file", m.File))
			m.File = ""
		}
	}
}

func refuseLaneField(
	path string, m engine.ModelSpec, field, value string,
) error {
	return errors.New(laneFieldMsg(path, m, field, value))
}

func modelLocations(f engineFile) []verify.ModelLoc {
	locs := make([]verify.ModelLoc, 0, len(f.Models))
	for _, m := range f.Models {
		locs = append(locs, verify.ModelLoc{
			ID:      m.ID,
			Quant:   m.Quant,
			Context: m.Context,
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
	log *slog.Logger,
) verify.Config {
	return verify.Config{
		KeyPath: keyPath,
		Models:  modelLocations(f),
		Log:     log,
	}
}

// catalogGateOf wraps the verifier's SetCatalog with the proposal
// lane's trigger (#119): an accepted snapshot pokes the proposer,
// so a catalog that lacks a configured lane's id gets that lane's
// draft. The gate reads the proposer through a pointer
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
		lanes = append(lanes, propose.Lane{
			ID:      m.ID,
			Quant:   m.Quant,
			Context: m.Context,
			Params:  m.Params,
		})
	}
	return lanes
}

// proposalVRAM is the proposal frame's VRAM source (#539): the
// declared gpu's vram_total_mb when the config carries one, the OS
// probe's measurement when it does not (#536). The declared value is
// read once; the probe re-measures per draft, and the scan
// goroutine can wait out its bounded commands.
func proposalVRAM(f engineFile) func() int {
	if f.GPU != nil {
		v := f.GPU.VRAMTotalMB
		return func() int { return v }
	}
	return func() int { return gpu.OS(gpu.Device{}).VRAMTotalMB }
}

func proposalEngineFamily(identity string) string {
	family, _ := protocol.ParseEngineIdentity(identity)
	return family
}

// removeModelFromEngineConfig drops one model from the engine config
// after a delist (#473): the member pulled the model from the Book of
// Rates, so the config loses it and a restart does not re-propose it.
// It reports whether the model left, and when it did not, why.
//
// The hash lane's retired fields are stripped with a warning before
// the write (#566): a delist is the hub's directive, and a dead field
// on a surviving model must not fail it — the failure loop would
// re-propose the model on the next restart. The file heals on this
// write; a no-op delist (an absent model, or the config's last) warns
// about the dead fields but writes nothing, since there is nothing to
// drop. A nil logger discards.
//
// The config is never emptied: a zero-model config is a boot refusal
// (the daemon's own validation), so a config whose last model is the
// delisted one keeps it — the member re-attaches a model or removes
// it by hand. The write is the CLI re-point's own typed round-trip,
// and the boot-path validators run before it, so the config is never
// left unbootable.
func removeModelFromEngineConfig(
	enginePath, model string, log *slog.Logger,
) (dropped bool, reason string, err error) {
	cfg, err := readOrEmptyConfig(enginePath)
	if err != nil {
		return false, "", err
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	stripLanes(cfg, enginePath, log)
	_, idx := specFor(cfg, model)
	if idx < 0 {
		return false, "the config holds no such model", nil
	}
	if len(cfg.Models) == 1 {
		return false, "the config's last model — leaving it so the " +
			"config stays bootable", nil
	}
	cfg.Models = append(cfg.Models[:idx], cfg.Models[idx+1:]...)
	if err := validateBootPath(cfg, enginePath); err != nil {
		return false, "", err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return false, "", fmt.Errorf("engine config: %w", err)
	}
	if err := writeOwned(enginePath, append(b, '\n')); err != nil {
		return false, "", err
	}
	return true, "", nil
}

// maxPauseDrainS bounds pause_drain_s against the control channel's
// reply budget: the CLI waits for the transition's effects (the
// drain included), so the two must stay related.
const maxPauseDrainS = 25
