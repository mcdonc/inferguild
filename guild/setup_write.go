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
	"runtime"
	"strings"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// defaultStateDir is where a bare command lands its state: the
// member's own XDG state directory (#248) — writable without
// root, so attach and serve run as the member. The unit names its
// own directory explicitly (the module's identityFile); this
// default is the CLI's alone.
func defaultStateDir() string {
	if runtime.GOOS == "darwin" {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library",
				"Application Support", "inferguild")
		}
		return "/Library/Application Support/inferguild"
	}
	// XDG: $XDG_STATE_HOME, else ~/.local/state. The /var fallback
	// is root's shape, reached only when $HOME is unset — a daemon
	// context, not a member at a keyboard.
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "inferguild")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "inferguild")
	}
	return "/var/lib/inferguild"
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
func runSetupWrite(args []string) int {
	fs := setupFlagSet("write")
	id := fs.String("id", "", "the model id the engine serves")
	container := fs.String("container", "",
		"gguf, rad, safetensors, exl2, exl3, or nvfp4 (#89)")
	path := fs.String("path", "", "the directory the container lies in")
	quant := fs.String("quant", "", "the quantization the engine serves")
	context := fs.Int("context", 0, "the context window, tokens")
	engineURL := fs.String("engine-url", "", "the engine's base URL")
	identity := fs.String("engine-identity", "",
		"the engine's label, when the config does not carry one yet")
	state := fs.String("state", defaultStateDir(), "the state directory")
	enginePath := fs.String("engine", "",
		"the engine config path (default <state>/engine.json)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" {
		setupNote("write needs --id")
		return 2
	}
	if *enginePath == "" {
		*enginePath = filepath.Join(*state, "engine.json")
	}
	w, err := writeConfig(writeInput{
		id:         *id,
		container:  *container,
		path:       *path,
		quant:      *quant,
		context:    *context,
		engineURL:  *engineURL,
		identity:   *identity,
		state:      *state,
		enginePath: *enginePath,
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
	id, container, path, quant string
	context                    int
	engineURL, identity        string
	state, enginePath          string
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
	pc, linked, err := readPersistedCatalog(in.state)
	if err != nil {
		return nil, err
	}
	applyURL(cfg, in.engineURL, res)
	spec, existingIdx := specFor(cfg, in.id)
	if err := applyFacts(in, &spec); err != nil {
		return nil, err
	}
	entry := catalogEntryOf(pc, linked, in.id)
	prefillFromEntry(entry, &spec, res)
	// The lane facts refuse first: a config the daemon refuses to
	// produce (#147) never reaches the comparison, and the declared-
	// rung note never fires for a spec the refusal has already
	// named.
	if err := refuseLaneFacts(in, &spec, res); err != nil {
		return nil, err
	}
	if entry.ID != "" {
		verdict, cerr := compareEntry(entry, spec)
		if cerr != nil {
			return nil, cerr
		}
		res.CatalogCheck = verdict.kind
		res.Warnings = append(res.Warnings, verdict.warnings...)
	} else {
		noteCatalog(pc, linked, in.id, res)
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

// repointEngineURL re-points a kept config's engine URL: `guild
// attach`'s no-model run with --engine-url (the club follows your
// engine). The read, the change note, the boot-path validation,
// and the atomic write are write's own — one pipeline, so a
// re-point cannot drift from a write.
func repointEngineURL(enginePath, url string) (string, error) {
	cfg, err := readOrEmptyConfig(enginePath)
	if err != nil {
		return "", err
	}
	res := &setupWriteResult{}
	applyURL(cfg, url, res)
	note := ""
	if len(res.Warnings) > 0 {
		note = res.Warnings[0]
	}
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

// catalogEntryOf reads the id's accepted entry, empty when the
// state dir holds no linked catalog or the catalog lacks the id.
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

// applyURL sets the shared URL: the flag wins, an existing URL
// stands, a change is announced. Neither anywhere means the config
// cannot resolve endpoints (#81's map) — the boot-path check
// refuses that below, as at startup.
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

// applyFacts merges the flags onto the id's spec: a flag beats an
// existing entry. Absent flags leave the entry's own values — a
// re-run of write is a no-op, not a wipe.
func applyFacts(in writeInput, spec *engine.ModelSpec) error {
	if in.container != "" {
		spec.Container = in.container
	}
	if in.path != "" {
		spec.Path = in.path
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

// prefillFromEntry fills the facts the member left absent from the
// accepted entry — container (when the entry names exactly one
// format), quant, context. The path is never prefilled: it is the
// member's local fact, and the entry cannot know it.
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

// noteCatalog records why there was nothing to compare against: an
// uncataloged container lane drafts through the proposal lane, an
// uncataloged declared-rung model never drafts at all (the lane is
// container-shaped by construction — the queue never carries a
// weights-less proposal), and an unlinked node has no accepted
// snapshot yet.
func noteCatalog(
	pc *persistedCatalog,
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

// refuseLaneFacts refuses the boot refusals intake can name better.
// Since #147 the config produces the hash lane only — byte
// validation is the trust floor, and an id-only model is exactly
// the trust hole the entry comparison exists for — so a model
// without container and path refuses here, with the fix named. Half
// a lane (one fact without the other) refuses the same way, and a
// hash-lane model without quant and context refuses because the
// proposal lane skips it in silence.
func refuseLaneFacts(
	in writeInput,
	spec *engine.ModelSpec,
	res *setupWriteResult,
) error {
	if spec.Container == "" || spec.Path == "" {
		return fmt.Errorf(
			"model %s: the config produces the hash lane only (#147) — "+
				"byte validation is the trust floor, so an id alone "+
				"claims weights nothing proved; name container and path "+
				"(the weights must live on this machine), not %s",
			in.id,
			pickWord("a container without a path",
				"a path without a container", spec.Container == ""),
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

// mergeSpec replaces the id's entry in the config or appends it.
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

// validateBootPath runs the same file-layer checks
// loadEngineConfig runs at startup, minus the parse write did
// itself: what the daemon would refuse at its next restart, write
// refuses now.
func validateBootPath(cfg *engineFile, enginePath string) error {
	if err := cfg.checkModes(enginePath); err != nil {
		return err
	}
	if err := cfg.validateModels(enginePath); err != nil {
		return err
	}
	return cfg.validateLocalFirst(enginePath)
}

// readOrEmptyConfig loads the existing engine config, or an empty
// one when the file does not exist yet. A file that exists but
// does not parse is a real error: write never overwrites a config
// it cannot read. The parse is deliberately bare — the boot-path
// validation runs after the merge, so a config that was broken
// (a model without a url, say) can be repaired here, not refused.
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

// specFor finds the id's entry (and its index) in the config's
// model list, or an empty spec at index -1.
func specFor(cfg *engineFile, id string) (engine.ModelSpec, int) {
	for i := range cfg.Models {
		if cfg.Models[i].ID == id {
			return cfg.Models[i], i
		}
	}
	return engine.ModelSpec{}, -1
}

// soleArtifactSet returns the entry's only artifact set — the
// prefill source for the container word when the member named
// none. Two or more formats refuse to guess.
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

// compareEntry judges the resolved spec against the accepted
// entry, mirroring verify.go's serve-time gates (#147). No set in
// the member's container: the configuration can never serve —
// refuse, naming what the entry does bless. A set present: the
// layout is contractual (a named file missing or resized refuses);
// context is exact match (both directions refuse); quant at the
// hash rung is bytes-arbitrated, so a word divergence with matching
// layout warns — verified weights serve against a stale word.
func compareEntry(
	entry protocol.ModelEntry,
	spec engine.ModelSpec,
) (*entryVerdict, error) {
	// spec.Container is non-empty here by construction:
	// refuseLaneFacts ran first and the config produces the hash
	// lane only (#147).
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

// refuseUnblessedContainer refuses the configuration that can never
// serve: the entry blesses bytes in other formats (or none at all),
// and the hash lane hashes the set the entry blesses — a member set
// beside a missing one verifies nowhere, so the honest answer is
// the formats the entry does bless and the founder's door.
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

// judgeWords judges a word divergence where the entry carries the
// member's byte set — the hash rung, whose rules #147 fixed:
//
// Context is exact match at every rung. The bytes pin the weights,
// not the window, and the entry's number is the routing contract
// the relay's token bands derive from — a smaller window breaks the
// requests that number routes, a larger one contradicts the bless;
// both refuse here, exactly as verify.go's checkWords refuses at
// the pass.
//
// Quant at the hash rung is bytes-arbitrated: a different quant is
// a different artifact whose hashes refuse, so a divergence the
// layout check passed (same files, same sizes) is a stale entry
// word — verified weights serve against it, and the entry is the
// founder's to correct. Intake warns, naming both words; it does
// not refuse what serve time serves.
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

// compareSet judges the on-disk set against the entry's: every
// file the signed entry names must sit in the directory at the
// recorded size. This is exactly what the hash lane enforces
// (verify.go's verifyContainer iterates the entry's names and
// hashes exactly those) — deliberately nothing more. Detection
// would over-refuse: a stray second gguf in the directory is a
// proposal-lane ambiguity, never a serve-time failure, and the
// signed entry knows precisely which file the engine loads. The
// hashes themselves are serve-time business; intake checks layout,
// not bytes.
func compareSet(
	set protocol.ArtifactSet,
	spec engine.ModelSpec,
) error {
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
				"%v — the state dir belongs to the daemon's service "+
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

// pickWord picks between two labels by a boolean — small, but it
// keeps a refusal's wording straight at the call site.
func pickWord(a, b string, first bool) string {
	if first {
		return a
	}
	return b
}
