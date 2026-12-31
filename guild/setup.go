package main

// The setup verbs (#148): the daemon's guided intake, one command
// per piece — probe, locate, check, write, schema — each printing
// JSON on stdout, notes on stderr, and exiting nonzero on failure.
// No TTY wizard: the driver of intake in practice is the joiner's
// coding agent, and an agent runs a verb with arguments, reads the
// exit code, and parses the output. Prose help is not a contract —
// the verbs are.
//
// The verbs write config only: they never start, stop, or spawn an
// engine (#110), and they hold no server round-trip — `setup
// write` judges its facts against the state dir's accepted catalog
// file (catalogfile.go), not against a live hall.
//
// This file carries the command tree, the output shape, probe (what
// does the engine serve?), and schema (what shape is engine.json?).
// locate and check live in setup_locate.go, write in
// setup_write.go — different readers' code, and the file-length
// cap (#9) keeps the split.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

func newSetupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "setup",
		Short:   "the guided intake's local verbs",
		GroupID: servingGroup,
		Args:    refuseUnknown,
		RunE:    parentUsage,
	}
	cmd.AddCommand(
		newSetupProbeCmd(),
		newSetupLocateCmd(),
		newSetupCheckCmd(),
		newSetupWriteCmd(),
		newSetupSchemaCmd(),
	)
	return cmd
}

func newSetupProbeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "probe",
		Short: "what does the engine serve? — ids, contexts, path hints",
		RunE:  wrapPlain(runSetupProbe),
	}
	cmd.Flags().String("engine-url", "", "the engine's base URL")
	cmd.Flags().String("engine-api-key-env", "",
		"name of the environment variable holding the engine's API key "+
			"(#153); the probe stamps it on every engine call")
	return cmd
}

func newSetupLocateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "locate",
		Short: "where are the weights? — scan the roots, or one directory",
		RunE:  wrapPlain(runSetupLocate),
	}
	cmd.Flags().String("id", "", "the model id probe served")
	cmd.Flags().String("path", "", "check only this directory")
	return cmd
}

func newSetupCheckCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check",
		Short: "are the bytes whole? — one container set, counted",
		RunE:  wrapPlain(runSetupCheck),
	}
	cmd.Flags().String("container", "",
		"the container format: gguf, rad, safetensors, exl2, exl3, nvfp4")
	cmd.Flags().String("path", "", "the directory the container lies in")
	cmd.Flags().String("file", "",
		"the one container file inside --path, when the "+
			"directory holds several of the format")
	return cmd
}

func newSetupWriteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "write",
		Short: "merge the facts into the engine config, judged and written",
		RunE:  wrapPlain(runSetupWrite),
	}
	cmd.Flags().String("id", "", "the model id the engine serves")
	cmd.Flags().String("container", "",
		"gguf, rad, safetensors, exl2, exl3, or nvfp4 (#89)")
	cmd.Flags().String("path", "", "the directory the container lies in")
	cmd.Flags().String("file", "",
		"the one container file inside --path, when the "+
			"directory holds several of the format")
	cmd.Flags().String("quant", "", "the quantization the engine serves")
	cmd.Flags().Int("context", 0, "the context window, tokens")
	cmd.Flags().String("gpu-name", "",
		"the serving box's gpu name — required for an appliance (declared) "+
			"model, when --path is omitted (#481)")
	cmd.Flags().String("gpu-backend", "",
		"the serving box's gpu backend — part of the appliance lane's gpu "+
			"override (#481)")
	cmd.Flags().String("gpu-memory-model", "",
		"the serving box's gpu memory model, discrete or unified — part of "+
			"the appliance lane's gpu override (#481)")
	cmd.Flags().Int("gpu-vram", 0,
		"the serving box's gpu VRAM in MB, when known — part of the "+
			"appliance lane's gpu override (#481)")
	cmd.Flags().String("engine-url", "", "the engine's base URL")
	cmd.Flags().String("engine-identity", "",
		"the engine's label, when the config does not carry one yet")
	cmd.Flags().String("engine-api-key-env", "",
		"name of the environment variable holding the engine's API key "+
			"(#153); stored as $VAR so the secret stays out of the config")
	cmd.Flags().String("health-path", "",
		"the path the engine answers health on (default /health; "+
			"K8s-shaped engines answer /healthz); one path for every "+
			"endpoint the config probes (#505)")
	cmd.Flags().Int("parallel", 0,
		"the engine's concurrency when it speaks no /slots (#82) — the "+
			"running number: max-num-seqs on vLLM and Radiance, "+
			"llama-server's --parallel, never the request-queue "+
			"acceptance (#382); the daemon gates jobs on it (#381); "+
			"unset keeps the standing value (the default is two, #526)")
	cmd.Flags().String("state", defaultStateDir(), "the state directory")
	cmd.Flags().String("engine", "",
		"the engine config path (default <state>/engine.json)")
	return cmd
}

func newSetupSchemaCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "schema",
		Short: "what shape is engine.json? — the document contract",
		RunE:  wrapPlain(runSetupSchema),
	}
}

func setupPrint(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "setup: output is not encodable: %v\n", err)
		return
	}
	fmt.Println(string(b))
}

func setupNote(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "setup: "+format+"\n", a...)
}

// ---------------------------------------------------------------- probe

// setupProbeModel is one served id, the context the engine states
// for it, and the best-effort weights location hint found for it.
// A hint is a candidate, not a fact — `setup check` arbitrates
// against the bytes on disk. PathHintLocal marks whether the hint
// names a path on this machine; PathHintHost carries the host's
// translation when a running container's mounts supply one (#246).
type setupProbeModel struct {
	ID            string `json:"id"`
	PathHint      string `json:"path_hint,omitempty"`
	PathHintLocal *bool  `json:"path_hint_local,omitempty"`
	PathHintHost  string `json:"path_hint_host,omitempty"`
	ContextHint   int    `json:"context_hint,omitempty"`
}

// setupProbeResult is probe's JSON answer. EngineURLRequested
// appears when the engine answered at a port other than the one
// asked for — the refusal scan found it elsewhere (#246).
type setupProbeResult struct {
	EngineURL          string            `json:"engine_url"`
	EngineURLRequested string            `json:"engine_url_requested,omitempty"`
	Models             []setupProbeModel `json:"models"`
}

func runSetupProbe(cmd *cobra.Command, args []string) int {
	url, _ := cmd.Flags().GetString("engine-url")
	apiKeyEnv, _ := cmd.Flags().GetString("engine-api-key-env")
	if url == "" {
		setupNote("probe needs --engine-url")
		return 2
	}
	url = strings.TrimSuffix(url, "/")
	apiKey := apiKeyFromEnv(apiKeyEnv)
	models, discovered, tried, err := probeWithDiscovery(url, apiKey)
	if err != nil {
		setupPrintRefusal(err, tried)
		return 1
	}
	res := setupProbeResult{EngineURL: url}
	if discovered != "" {
		setupNote("the engine at %s refused the connection — it "+
			"answers at %s", url, discovered)
		res.EngineURL = discovered
		res.EngineURLRequested = url
	}
	// The /props hint is single-model (the path is the loaded
	// weights'); a multi-model engine's ids are never stamped with
	// another model's path.
	hint := ""
	if len(models) == 1 {
		hint = probeProps(res.EngineURL, apiKey)
	}
	for _, m := range models {
		pm := setupProbeModel{ID: m.ID, ContextHint: m.Context}
		pathHint := hint
		if pathHint == "" && looksLikePath(m.ID) {
			pathHint = m.ID
		}
		if pathHint != "" {
			pm.PathHint = pathHint
			labelPathHint(&pm, pathHint)
		}
		res.Models = append(res.Models, pm)
	}
	setupPrint(res)
	return 0
}

func setupPrintRefusal(err error, tried []int) {
	res := struct {
		Error string `json:"error"`
		Tried []int  `json:"ports_tried,omitempty"`
		Hint  string `json:"hint,omitempty"`
	}{Error: err.Error()}
	if len(tried) > 0 {
		res.Tried = tried
		res.Hint = enginePortHint()
		setupNote("%s", res.Hint)
	}
	setupPrint(res)
}

func labelPathHint(m *setupProbeModel, pathHint string) {
	local := true
	if _, err := os.Stat(pathHint); err != nil {
		local = false
	}
	m.PathHintLocal = &local
	if local {
		return
	}
	setupNote("path_hint %s is the engine's own path — it does not "+
		"exist on this machine; a containerized engine's /models is "+
		"a volume mount, and the host path may differ", pathHint)
	if host, name, ok := translateEnginePath(pathHint); ok {
		m.PathHintHost = host
		setupNote("the host path is %s — container %s mounts it here",
			host, name)
		return
	}
	setupNote("no running container's mounts translate it — rescan " +
		"with setup locate --id, or ask the engine's launcher where " +
		"it loaded from")
}

func looksLikePath(id string) bool {
	return strings.ContainsRune(id, filepath.Separator) ||
		strings.ContainsRune(id, '/')
}

// ---------------------------------------------------------------- schema

// setupSchemaExample is the engine.json document shape, as a
// working example: loadEngineConfig accepts it as written (a test
// pins that), so the contract an agent writes against is the
// contract the daemon boots from. The notes map names every field's
// meaning; the refused command field (#110) is the only one it does
// not name, because writing it is an error.
var setupSchemaExample = `{
  "identity": "llama.cpp b6322",
  "url": "http://127.0.0.1:8000",
  "parallel": 2,
  "models": [
    {
      "id": "qwen3-14b-q4",
      "url": "",
      "container": "gguf",
      "path": "/var/lib/models/qwen3-14b-q4",
      "quant": "q4_k_m",
      "context": 32768
    }
  ],
  "pause_drain_s": 10,
  "notes": {
    "identity": "the engine's label; first word = the family the club records",
    "url": "shared engine base URL; a model's own url overrides it (#81)",
    "api_key": "the engine credential; a literal key or $VAR naming ` +
	`an environment variable; a model's own api_key overrides it (#153)",
    "api_key_file": "a file whose contents are the key, trimmed; ` +
	`api_key wins where both stand on a level (#153)",
    "health_path": "the path the engine answers health on; default ` +
	`/health; K8s-shaped engines answer /healthz; one path for every ` +
	`endpoint the config probes; a bare path — leading slash, no ` +
	`whitespace, no query (#505)",
    "parallel": "engine concurrency when the engine speaks no /slots ` +
	`(#82); match the running number (max-num-seqs, --parallel), never ` +
	`the queue acceptance (#382); the daemon gates jobs on the same ` +
	`number (#381)",
    "models": "one entry per model the daemon offers the club (#81)",
    "models[].id": "the id the engine's /v1/models serves; probe reads it",
    "models[].url": "a per-model base URL; empty resolves to the shared url",
    "models[].api_key": "a model's own credential; ` +
	`overrides the top-level pair for this model (#153)",
    "models[].api_key_file": "a per-model key file, trimmed; ` +
	`overrides the top-level file source (#153)",
    "models[].container": "gguf, rad, safetensors, exl2, exl3, nvfp4 (#89)",
    "models[].path": "the directory the container lies in",
    "models[].file": "the one container file inside path, ` +
	`when the directory holds several of the format (#421); ` +
	`omit for the exactly-one rule",
    "models[].quant": "the claimed quantization, verbatim in the proposal",
    "models[].context": "the claimed context window, verbatim in the proposal",
    "pause_drain_s": "in-flight grace, seconds; 0 = default 10; at most 25",
    "gpu": "the serving box's declaration (name, backend, ` +
	`memory_model, vram_total_mb); required when any model is ` +
	`declared, optional otherwise (#481)",
    "notes": "this documentation block; loadEngineConfig ignores unknown keys"
  }
}`

func runSetupSchema(cmd *cobra.Command, args []string) int {
	if len(args) > 0 {
		setupNote("schema takes no flags")
		return 2
	}
	fmt.Println(setupSchemaExample)
	return 0
}
