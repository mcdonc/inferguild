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
// member verbs' usual order ($GUILD_TOKEN, the config's tokenfile,
// piped stdin, the masked prompt — never argv), used for the one
// mint call, and never written anywhere. The daemon's runtime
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

// runAttach implements `guild attach`. The steps: parse the model
// intake, write the engine config (the setup write verb's own
// validators — what the daemon would refuse at boot, attach
// refuses now), mint the node identity over the member API, write
// node.json into the state dir, and print the serve line.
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
	quant, _ := cmd.Flags().GetString("quant")
	context, _ := cmd.Flags().GetInt("context")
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
		path, quant, context, state, enginePath); code != 0 {
		return code
	}
	if code := attachPin(log, hall, state); code != 0 {
		return code
	}
	if code := attachIdentity(log, cfg.tokenfile, hall, state, adopt,
		mint); code != 0 {
		return code
	}

	// The serve line: the one thing left. The state dir is the
	// daemon's whole configuration (#252) — the engine config and
	// the pinned trust root live beside the identity — so the line
	// carries no --engine and no --catalog-key.
	ws := strings.Replace(hallOf(hall), "http://", "ws://", 1)
	ws = strings.Replace(ws, "https://", "wss://", 1)
	fmt.Fprintf(os.Stderr,
		"attached — the daemon serves with:\n"+
			"  guild serve --guildhall %s/node --state %s\n",
		ws, state)
	return 0
}

// attachConfig is the command's local half: validate the intake,
// write the engine config through the setup validators (what the
// daemon would refuse at boot, attach refuses here — nothing is
// minted for a machine that cannot serve), and demand a config
// worth keeping when no model is given. A run without --model
// keeps an existing config whole (the pure re-mint shape); a
// fresh config with no --engine-identity carries the installer's
// old default.
func attachConfig(
	cmd *cobra.Command, log *slog.Logger,
	model, engineURL, identity, container, path, quant string,
	context int, state, enginePath string,
) int {
	// The trim happens once, here: both intake halves write the
	// config's URL in the same shape. A URL that trims to nothing
	// (a bare slash) is the member's typo, not the absent flag: it
	// is refused here, where the re-point path would otherwise
	// keep the old config and exit 0.
	rawURL := engineURL
	engineURL = strings.TrimSuffix(engineURL, "/")
	if rawURL != "" && engineURL == "" {
		log.Error("guild: attach: --engine-url names no engine — a bare " +
			"slash is not a URL")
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
		// The re-point: a new --engine-url over a kept config
		// (the club follows your engine — the one intake a no-model
		// run carries). The same validators a full write applies.
		if engineURL != "" {
			note, err := repointEngineURL(enginePath, engineURL)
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
	return attachNewModel(cmd, log, model, engineURL, identity, container,
		path, quant, context, state, enginePath)
}

// attachNewModel is the model-bearing run's intake half: the
// engine URL, the four facts — the context derived from the
// engine where it states one and the member left it out (#246) —
// and the config write through the setup validators.
func attachNewModel(
	cmd *cobra.Command, log *slog.Logger,
	model, engineURL, identity, container, path, quant string,
	context int, state, enginePath string,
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
		noteDerivedContext(&context, engineURL, model)
	}
	if missing := missingIntake(container, path, quant, context); missing != "" {
		log.Error("guild: attach: a --model needs its whole intake — "+
			"byte validation is the trust floor, #147", "missing", missing)
		_ = cmd.Usage()
		return 2
	}
	if _, err := writeConfig(writeInput{
		id: model, container: container, path: path,
		quant: quant, context: context,
		engineURL: engineURL, identity: identity,
		state:      state,
		enginePath: enginePath,
	}); err != nil {
		log.Error("guild: attach", "err", err)
		return 1
	}
	return 0
}

// missingIntake names the facts the member left out, in the
// refusal's order. A fact the engine derived is not missing — the
// refusal never asks for what is already satisfied.
func missingIntake(container, path, quant string, context int) string {
	var missing []string
	if container == "" {
		missing = append(missing, "--container")
	}
	if path == "" {
		missing = append(missing, "--path")
	}
	if quant == "" {
		missing = append(missing, "--quant")
	}
	if context <= 0 {
		missing = append(missing, "--context")
	}
	return strings.Join(missing, ", ")
}

// noteDerivedContext fills in the context the engine states and
// says where it came from (#246). A refusal to answer, or an
// engine that states no window, leaves the member's --context as
// the only source — the notes name why the derivation did not
// fill it, and a scan that found the engine elsewhere says so
// whichever fact the engine answered.
func noteDerivedContext(context *int, engineURL, model string) {
	got := deriveEngineContext(engineURL, model)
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

// attachPin pins the trust root (#252): the hall already serves
// the catalog key's public half on its release route, and the
// route is public — no member token involved. Attach fetches it,
// checks it parses as the guild key's public half, and writes it
// as <state>/catalog.pub, 0644: public data. Pin-once: a standing
// pin is never overwritten — an earlier attach's, an operator's,
// or the NixOS module's seed owns the file from then on. The pin
// is trust-on-first-fetch: an attacker present during attach
// could plant their key — the same trust level as the documented
// member flow of downloading the key from the hall over TLS, and
// once pinned the key survives every later MITM attempt on the
// websocket.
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
	defer os.Remove(tmpPath)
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

// fetchSigningKey is one public GET: the hall's release route for
// the trust root. No member token — the route is public (#252).
// The default client follows redirects; within this pin's
// trust-on-first-fetch model a redirect adds no trust — an
// attacker who can redirect the reply already controls it — and
// the parsed key is what the daemon verifies against from then
// on.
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

// attachIdentity is the identity half: a standing identity is
// kept, not re-minted — every re-run on the same machine adopts
// (the quota counts live identities, and a re-mint would leave the
// old row live until it is revoked). --mint forces the fresh
// secret, and the mint carries the identity it replaces (#245): the
// hall revokes the old row in the same transaction, so a re-mint
// leaves one live row, not two. --adopt refuses to mint at all and
// fails when nothing stands. The mint's plaintext crosses its reply
// alone; the state dir and the ledger's row hold the same secret
// (the pre-#232 shape, kept — the fingerprint migration is issue
// #244).
func attachIdentity(
	log *slog.Logger, tokenfile, hall, state string, adopt, mint bool,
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
		if mint {
			ident, code := mintIdentity(log, tokenfile, hall, identPath,
				standingNodeID(identPath))
			if code != 0 {
				return code
			}
			fmt.Fprintf(os.Stderr, "guild: this machine is %s\n", ident)
		} else if adopt {
			fmt.Fprintf(os.Stderr,
				"guild: this machine keeps its identity at %s\n", identPath)
		} else {
			fmt.Fprintf(os.Stderr,
				"guild: this machine keeps its identity at %s (a fresh "+
					"one needs --mint)\n", identPath)
		}
	case adopt:
		log.Error("guild: attach: --adopt found no identity — mint "+
			"one instead", "path", identPath)
		return 1
	default:
		ident, code := mintIdentity(log, tokenfile, hall, identPath, "")
		if code != 0 {
			return code
		}
		// The identity names the machine on the tab and in the hall's
		// ledger — not a secret to the member who minted it.
		fmt.Fprintf(os.Stderr, "guild: this machine is %s\n", ident)
	}
	return 0
}

// standingNodeID reads the state dir's standing identity so a
// --mint re-attach can name it as the one it replaces (#245): the
// hall revokes the named row in the mint's own transaction, and a
// re-attach leaves one live row, not two. Best-effort — a missing
// or unreadable file mints without a replaces (the old row, if any,
// stays for `guild nodes` to show and `guild nodes revoke` to kill).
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

// mintIdentity is attach's one hall round-trip: POST /nodes with
// the member token, store the reply's identity. The member token's
// resolution order is the member verbs' own. replaces names the
// identity the mint supersedes (#245) when one stands: the hall
// revokes it in the mint's transaction. A state-dir write failure
// after a successful mint leaves the row orphaned — the plaintext
// existed only in the reply — and `guild nodes revoke` (#245)
// removes it without the founder.
func mintIdentity(
	log *slog.Logger, tokenfile, hall, identPath, replaces string,
) (nodeID string, code int) {
	tok, err := memberToken(tokenfile)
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
