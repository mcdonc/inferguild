package main

// `guild attach` (#242): one command that takes a machine from bare
// to serving node. The member runs it on the machine being
// attached; their member token authorizes the mint (the trust
// decision was the invitation's); the command writes the engine
// config through the setup verbs' validators, mints the node
// identity through the member API's POST /nodes, and drops it in
// the state dir the daemon reads. It also pins the trust root
// (#252): the catalog key's public half, fetched from the hall's
// public release route and written as catalog.pub, pin-once — so
// the state dir is the daemon's whole configuration and `guild
// serve` needs no --engine and no --catalog-key. No code, no key,
// no poll, no waiting phase — the device flow this replaces (§2,
// #158) existed to bridge "an anonymous machine" to "a human who
// decides", and the human was already standing at the keyboard
// holding a credential.
//
// The member token stays with the member: it is read through the
// member verbs' usual order ($GUILD_TOKEN, the config's token or
// tokenfile, piped stdin, the masked prompt — never argv), used for
// the one mint call, and never written anywhere. The daemon's runtime
// credential is the scoped node identity alone.

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/mcdonc/inferguild/guild/internal/creds"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/spf13/cobra"
)

// ---------------------------------------------------------------- attach

// gpuIntake is the appliance lane's gpu override as `guild attach`
// receives it (#481): the member's declaration of the serving box's
// hardware. All four empty reads as "this run states no override", so
// a standing override in the config is kept.
type gpuIntake struct {
	name, backend, memoryModel string
	vramMB                     int
}

func runAttach(cmd *cobra.Command, log *slog.Logger, args []string) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	if len(args) > 0 {
		log.Error("guild: attach takes flags only — no positionals, and " +
			"secrets never ride the command line")
		_ = cmd.Usage()
		return 2
	}
	engineURL, _ := cmd.Flags().GetString("engine-url")
	state, _ := cmd.Flags().GetString("state")
	enginePath, _ := cmd.Flags().GetString("engine")
	adopt, _ := cmd.Flags().GetBool("adopt")
	mint, _ := cmd.Flags().GetBool("mint")
	identity, _ := cmd.Flags().GetString("engine-identity")
	model, _ := cmd.Flags().GetString("model")
	container, _ := cmd.Flags().GetString("container")
	path, _ := cmd.Flags().GetString("path")
	file, _ := cmd.Flags().GetString("file")
	quant, _ := cmd.Flags().GetString("quant")
	context, _ := cmd.Flags().GetInt("context")
	gpuName, _ := cmd.Flags().GetString("gpu-name")
	gpuBackend, _ := cmd.Flags().GetString("gpu-backend")
	gpuMemoryModel, _ := cmd.Flags().GetString("gpu-memory-model")
	gpuVRAM, _ := cmd.Flags().GetInt("gpu-vram")
	apiKeyEnv, _ := cmd.Flags().GetString("engine-api-key-env")
	healthPath, _ := cmd.Flags().GetString("health-path")
	parallel, _ := cmd.Flags().GetInt("parallel")
	hall, _ := cmd.Flags().GetString("hall")
	if enginePath == "" {
		enginePath = filepath.Join(state, "engine.json")
	}
	// The state dir is the operator's (#248): attach creates it
	// when missing — the mode is umask-filtered, so the operator's
	// own umask shapes it — and forces no mode onto one that
	// exists. The Chmod here once re-asserted #184's 0755 on every
	// run, which silently opened a private dir behind the
	// operator's back.
	if err := os.MkdirAll(state, 0o755); err != nil {
		log.Error("guild: attach: state dir", "err", err)
		return 1
	}

	if code := attachConfig(cmd, log, model, engineURL, identity, container,
		path, file, quant, context, parallel, state, enginePath, apiKeyEnv,
		healthPath, gpuIntake{
			name:        gpuName,
			backend:     gpuBackend,
			memoryModel: gpuMemoryModel,
			vramMB:      gpuVRAM,
		}); code != 0 {
		return code
	}
	if code := attachPin(log, hall, state); code != 0 {
		return code
	}
	if code := attachIdentity(log, cfg, hall, state, adopt,
		mint); code != 0 {
		return code
	}

	// The serve line: the one thing left. The state dir is the
	// daemon's whole configuration (#252) — the engine config and
	// the pinned trust root live beside the identity — so the line
	// carries no --engine and no --catalog-key. The hall is the
	// base every verb takes (#395); the daemon derives its /node
	// socket from it.
	fmt.Fprintf(os.Stderr,
		"attached — the daemon serves with:\n"+
			"  guild serve --hall %s --state %s\n",
		hallOf(hall), state)
	return 0
}

func attachConfig(
	cmd *cobra.Command, log *slog.Logger,
	model, engineURL, identity, container, path, file, quant string,
	context, parallel int, state, enginePath, apiKeyEnv, healthPath string,
	gpu gpuIntake,
) int {
	// The trim happens once, here: both intake halves write the
	// config's URL in the same shape — every trailing slash goes,
	// matching the runtime's endpoint grouping (engine.go's
	// deriveEndpoints trims all, so http://x:8000// and
	// http://x:8000 are one engine). A URL that trims to nothing
	// (a bare slash) is the member's typo, not the absent flag: it
	// is refused here, where the re-point path would otherwise
	// keep the old config and exit 0.
	rawURL := engineURL
	engineURL = strings.TrimRight(engineURL, "/")
	if rawURL != "" && engineURL == "" {
		log.Error("guild: attach: --engine-url names no engine — a bare " +
			"slash is not a URL")
		_ = cmd.Usage()
		return 2
	}
	// A stated zero is the member's typo, not an absent flag: the
	// concurrency is a slot count, and a gate of none turns away
	// every job (#531). The refusal lands here, at intake, where
	// the run's own flag is named.
	if cmd.Flags().Changed("parallel") && parallel < 1 {
		log.Error(fmt.Sprintf(
			"guild: attach: --parallel %d is less than one — the "+
				"engine's running concurrency is at least one slot (#382)",
			parallel))
		_ = cmd.Usage()
		return 2
	}
	if model != "" && identity == "" {
		if _, err := os.Stat(enginePath); err != nil {
			identity = "attached"
		}
	}
	if model == "" {
		if _, err := os.Stat(enginePath); err != nil {
			log.Error("guild: attach needs --engine-url and --model on a fresh " +
				"machine — there is no engine config to keep")
			_ = cmd.Usage()
			return 2
		}
		return attachRepoint(log, enginePath, engineURL, apiKeyEnv,
			healthPath, parallel)
	}
	return attachNewModel(cmd, log, model, engineURL, identity, container,
		path, file, quant, context, parallel, state, enginePath, apiKeyEnv,
		healthPath, gpu)
}

// attachRepoint runs the no-model half of the config intake: the
// engine-level edit over a kept config. A new --engine-url is the
// club-follows-your-engine move, the one that drops the old URL's
// models (#394). A credential, a health path (#505), and a
// parallel (#531) ride the same pipeline, each unstated fact
// keeping its standing value. The same validators a full write
// applies.
func attachRepoint(
	log *slog.Logger, enginePath, engineURL, apiKeyEnv, healthPath string,
	parallel int,
) int {
	if engineURL != "" || apiKeyEnv != "" ||
		healthPath != "" || parallel > 0 {
		note, err := repointEngineURL(enginePath, engineURL, apiKeyEnv,
			healthPath, parallel)
		if err != nil {
			log.Error("guild: attach", "err", err)
			return 1
		}
		if note != "" {
			setupNote("%s", note)
		}
	}
	return 0
}

func attachNewModel(
	cmd *cobra.Command, log *slog.Logger,
	model, engineURL, identity, container, path, file, quant string,
	context, parallel int, state, enginePath, apiKeyEnv, healthPath string,
	gpu gpuIntake,
) int {
	if engineURL == "" {
		log.Error("guild: attach needs --engine-url — the guild meters an " +
			"engine you run, it never installs one")
		_ = cmd.Usage()
		return 2
	}
	// The engine may answer a fact the member did not type:
	// /v1/models carries max_model_len where the engine states
	// one (#246). Derivation runs before the completeness
	// refusal, so a stated context never demands a keystroke.
	if context <= 0 {
		apiKey := apiKeyFromEnv(apiKeyEnv)
		noteDerivedContext(&context, engineURL, model, apiKey)
	}
	if missing := missingIntake(container, path, quant, context); missing != "" {
		log.Error("guild: attach: a --model needs its whole intake",
			"missing", missing)
		_ = cmd.Usage()
		return 2
	}
	res, err := writeConfig(writeInput{
		id: model, container: container, path: path, file: file,
		quant: quant, context: context,
		gpuName:        gpu.name,
		gpuBackend:     gpu.backend,
		gpuMemoryModel: gpu.memoryModel,
		gpuVRAM:        gpu.vramMB,
		engineURL:      engineURL,
		identity:       identity,
		state:          state,
		enginePath:     enginePath,
		healthPath:     healthPath,
		apiKeyEnv:      apiKeyEnv,
		parallel:       parallel,
	})
	if err != nil {
		log.Error("guild: attach", "err", err)
		return 1
	}
	// The write's own notes (a per-model url, a prefill) belong on
	// the member's screen too, not only setup write's JSON (#394).
	for _, w := range res.Warnings {
		setupNote("%s", w)
	}
	return 0
}

func missingIntake(container, path, quant string, context int) string {
	var missing []string
	if container != "" || path != "" {
		// The hash lane needs container and path together.
		if container == "" {
			missing = append(missing, "--container")
		}
		if path == "" {
			missing = append(missing, "--path")
		}
	}
	// An entry with neither is the declared (appliance) lane (#481):
	// no local artifact, so there is nothing to name here. Its gpu
	// override is required, and validateGPU enforces it against the
	// whole config.
	if quant == "" {
		missing = append(missing, "--quant")
	}
	if context <= 0 {
		missing = append(missing, "--context")
	}
	return strings.Join(missing, ", ")
}

func noteDerivedContext(context *int, engineURL, model, apiKey string) {
	got := deriveEngineContext(engineURL, model, apiKey)
	if got.err != nil {
		setupNote("the engine did not answer the context question: "+
			"%v", got.err)
		if len(got.tried) > 0 {
			setupNote("ports tried %v — %s", got.tried,
				enginePortHint())
		}
		return
	}
	if got.answered != engineURL {
		setupNote("the engine answered at %s, not the "+
			"--engine-url %s — the daemon probes health at the "+
			"config's url, so re-run attach with the URL that "+
			"answers", got.answered, engineURL)
	}
	switch {
	case got.context > 0:
		*context = got.context
		setupNote("context %d derived from the engine's /v1/models",
			*context)
	case !got.found:
		setupNote("the engine's model list carries no %s — name "+
			"--context", model)
	default:
		setupNote("the engine states no context for %s — name "+
			"--context", model)
	}
}

func attachPin(log *slog.Logger, hall, state string) int {
	pinPath := filepath.Join(state, "catalog.pub")
	if _, err := os.Stat(pinPath); err == nil {
		fmt.Fprintf(os.Stderr,
			"guild: this machine keeps its catalog trust root at %s "+
				"(pin-once)\n",
			pinPath)
		return 0
	}
	body, err := fetchSigningKey(hall)
	if err != nil {
		log.Error("guild: attach: no trust root pinned; place the hall's "+
			"public half at the pin path yourself, or re-run attach once "+
			"the hall serves it", "err", err, "path", pinPath)
		return 1
	}
	if _, err := catalog.ParsePublicKey(body); err != nil {
		log.Error("guild: attach: the hall's release route did not serve a "+
			"parseable key", "err", err)
		return 1
	}
	// The claim is a link, and it comes after the body is in hand:
	// the body lands in a temp file in the state dir, and link(2)
	// onto the pin's name fails atomically if the name is taken —
	// an operator's hand-placed file, the module's activation seed,
	// a concurrent attach — so the pin never exists half-written,
	// a kill leaves only an orphan temp, and a standing pin is
	// never overwritten.
	tmp, err := os.CreateTemp(state, "catalog.pub.tmp-*")
	if err != nil {
		log.Error("guild: attach: create the temp pin", "err", err)
		return 1
	}
	tmpPath := tmp.Name()
	// The temp name is unlinked on every exit: the link consumed
	// it on success, and a failed claim leaves no orphan behind.
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		log.Error("guild: attach: write the temp pin", "err", err)
		return 1
	}
	// The mode is asserted, not left to the umask: a public key is
	// public data, and a restrictive umask must not turn the pin
	// into a private one.
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		log.Error("guild: attach: chmod the temp pin", "err", err)
		return 1
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		log.Error("guild: attach: sync the temp pin", "err", err)
		return 1
	}
	if err := tmp.Close(); err != nil {
		log.Error("guild: attach: close the temp pin", "err", err)
		return 1
	}
	if err := os.Link(tmpPath, pinPath); err != nil {
		// A failed link with the name taken is the race this
		// claim exists for: keep the standing pin. Any other
		// failure is real and named.
		if _, statErr := os.Stat(pinPath); statErr == nil {
			fmt.Fprintf(os.Stderr,
				"guild: this machine keeps its catalog trust root at %s "+
					"(pin-once)\n",
				pinPath)
			return 0
		}
		log.Error("guild: attach: link the pin into place", "err", err)
		return 1
	}
	fmt.Fprintf(os.Stderr,
		"guild: pinned the catalog trust root at %s\n", pinPath)
	return 0
}

// signingKeyFile is the catalog key's public half in the hall's
// release set — the metadata file the release channel serves at a
// stable URL (internal/release).
const signingKeyFile = "guild-engine-signing.pub"

// maxSigningKey bounds the release-route reply: the pinned public
// half is a few hundred bytes; anything past this cap is not the
// key and is refused rather than truncated into a parse refusal.
const maxSigningKey = 16 << 10

func fetchSigningKey(hall string) ([]byte, error) {
	url := hallOf(hall) + "/release/" + signingKeyFile
	client := &http.Client{Timeout: hallTimeout}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("fetching the trust root %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf(
			"the hall's release route %s answered %s",
			url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSigningKey+1))
	if err != nil {
		return nil, fmt.Errorf("reading the trust root %s: %w", url, err)
	}
	if len(body) > maxSigningKey {
		return nil, fmt.Errorf(
			"the hall's release route %s served a body over %d bytes",
			url, maxSigningKey)
	}
	return body, nil
}

func attachIdentity(
	log *slog.Logger, cfg *memberConfig, hall, state string,
	adopt, mint bool,
) int {
	if mint && adopt {
		log.Error("guild: attach: --mint and --adopt disagree — pick one: " +
			"mint a fresh identity, or keep the standing one")
		return 2
	}
	identPath := filepath.Join(state, "node.json")
	_, statErr := os.Stat(identPath)
	switch {
	case statErr == nil:
		switch {
		case mint:
			ident, code := mintIdentity(log, cfg, hall, identPath,
				standingNodeID(identPath))
			if code != 0 {
				return code
			}
			fmt.Fprintf(os.Stderr, "guild: this machine is %s\n", ident)
		case adopt:
			fmt.Fprintf(os.Stderr,
				"guild: this machine keeps its identity at %s\n", identPath)
		default:
			fmt.Fprintf(os.Stderr,
				"guild: this machine keeps its identity at %s (a fresh "+
					"one needs --mint)\n", identPath)
		}
	case adopt:
		log.Error("guild: attach: --adopt found no identity — mint "+
			"one instead", "path", identPath)
		return 1
	default:
		ident, code := mintIdentity(log, cfg, hall, identPath, "")
		if code != 0 {
			return code
		}
		// The identity names the machine on the tab and in the hall's
		// ledger — not a secret to the member who minted it.
		fmt.Fprintf(os.Stderr, "guild: this machine is %s\n", ident)
	}
	return 0
}

func standingNodeID(identPath string) string {
	f, err := creds.Open(identPath)
	if err != nil {
		return ""
	}
	id, _, ok := f.Current()
	if !ok {
		return ""
	}
	return id
}

func mintIdentity(
	log *slog.Logger, cfg *memberConfig, hall, identPath, replaces string,
) (nodeID string, code int) {
	tok, err := memberToken(cfg)
	if err != nil {
		log.Error("guild: attach", "err", err)
		return "", 2
	}
	body := map[string]string{}
	if replaces != "" {
		body["replaces"] = replaces
	}
	status, respBody, err := memberCall("POST", hallOf(hall), "/nodes",
		tok, body)
	if err != nil {
		return "", callFailed(log, "attach", err)
	}
	if status != http.StatusCreated {
		return "", refused(log, "attach", status, respBody)
	}
	var reply struct {
		Member string `json:"member"`
		NodeID string `json:"node_id"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal(respBody, &reply); err != nil {
		log.Error("guild: attach: the hall's answer is not a mint", "err", err)
		return "", 1
	}
	if reply.NodeID == "" || reply.Token == "" {
		log.Error("guild: attach: the hall minted no identity — try again")
		return "", 1
	}
	if err := creds.SaveNew(identPath, reply.NodeID, reply.Token); err != nil {
		// The orphaned row: the plaintext existed only in this
		// reply and the state dir never got it. The member-side
		// revoke (#245) removes it — name the id so the operator
		// can act on it without the founder.
		log.Error("guild: attach: storing the identity; the minted "+
			"identity is now orphaned — `guild nodes revoke "+
			reply.NodeID+"` removes it (a member-side revoke, #245)",
			"err", err, "identity", reply.NodeID)
		return "", 1
	}
	return reply.NodeID, 0
}
