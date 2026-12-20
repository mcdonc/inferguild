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
// This file carries the dispatch, the output shape, probe (what
// does the engine serve?), and schema (what shape is engine.json?).
// locate and check live in setup_locate.go, write in
// setup_write.go — different readers' code, and the file-length
// cap (#9) keeps the split.

import (
	"encoding/json"
	"flag"

	"fmt"
	"github.com/mcdonc/inferguild/internal/usage"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// setupProbeTimeout bounds one HTTP probe of the engine. A health
// endpoint that takes longer is a wrong URL or a wedged engine —
// both are intake failures, not waits.
const setupProbeTimeout = 5 * time.Second

// setupCommands is the verb table main() dispatches on. Adding a
// verb is one entry and one run function.
var setupCommands = map[string]func([]string) int{
	"probe":  runSetupProbe,
	"locate": runSetupLocate,
	"check":  runSetupCheck,
	"write":  runSetupWrite,
	"schema": runSetupSchema,
}

// runSetup answers `guild setup <verb> ...`. An unknown
// verb is a usage error (exit 2) that names the verbs — an agent
// that mistypes should discover the contract from the refusal.
func runSetup(args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr,
			"usage: guild setup <verb> [flags]\n"+
				"verbs: probe, locate, check, write, schema\n"+
				"each verb prints JSON and exits nonzero on failure\n")
		return 2
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintf(os.Stderr,
			"usage: guild setup <verb> [flags]\n"+
				"verbs: probe, locate, check, write, schema\n")
		return 0
	}
	run, ok := setupCommands[args[0]]
	if !ok {
		fmt.Fprintf(os.Stderr,
			"setup: unknown verb %q — the verbs are probe, locate, "+
				"check, write, schema\n", args[0])
		return 2
	}
	return run(args[1:])
}

// setupPrint writes one verb's JSON answer — one line, so a caller
// can `wc -l` or read the stream without framing doubts. The one
// exception is schema, whose answer is the pretty-printed document
// itself; usage refusals print nothing on stdout at all.
func setupPrint(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "setup: output is not encodable: %v\n", err)
		return
	}
	fmt.Println(string(b))
}

// setupNote writes a human-readable line to stderr: context the
// agent may surface to the member, never part of the JSON contract.
func setupNote(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "setup: "+format+"\n", a...)
}

// setupFlagSet is a verb's flag set: errors and usage go to stderr,
// and the verb name prefixes every refusal.
func setupFlagSet(verb string) *flag.FlagSet {
	fs := flag.NewFlagSet("guild setup "+verb, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	usage.Set(fs, "guild setup "+verb)
	return fs
}

// ---------------------------------------------------------------- probe

// setupProbeModel is one served id and the best-effort weights
// location hint found for it. A hint is a candidate, not a fact —
// `setup check` arbitrates against the bytes on disk.
type setupProbeModel struct {
	ID       string `json:"id"`
	PathHint string `json:"path_hint,omitempty"`
}

// setupProbeResult is probe's JSON answer.
type setupProbeResult struct {
	EngineURL string            `json:"engine_url"`
	Models    []setupProbeModel `json:"models"`
}

// runSetupProbe answers `setup probe --engine-url URL`: the ids the
// engine's OpenAI surface serves, plus a best-effort weights path
// per id. The /v1/models list is the contract; the hint comes from
// llama.cpp's /props (its model_path) when the engine speaks it,
// and from any id that already looks like a path — engines name
// aliases freely, so hints stay candidates.
func runSetupProbe(args []string) int {
	fs := setupFlagSet("probe")
	url := fs.String("engine-url", "", "the engine's base URL")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *url == "" {
		setupNote("probe needs --engine-url")
		return 2
	}
	*url = strings.TrimSuffix(*url, "/")
	ids, err := probeModelIDs(*url)
	if err != nil {
		setupPrint(struct {
			Error string `json:"error"`
		}{Error: err.Error()})
		return 1
	}
	res := setupProbeResult{EngineURL: *url}
	// The /props hint is single-model (the path is the loaded
	// weights'); a multi-model engine's ids are never stamped with
	// another model's path.
	hint := ""
	if len(ids) == 1 {
		hint = probeProps(*url)
	}
	for _, id := range ids {
		m := setupProbeModel{ID: id}
		switch {
		case hint != "":
			m.PathHint = hint
		case looksLikePath(id):
			m.PathHint = id
		}
		res.Models = append(res.Models, m)
	}
	setupPrint(res)
	return 0
}

// probeModelIDs reads the engine's /v1/models and returns the ids
// in served order.
func probeModelIDs(base string) ([]string, error) {
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := setupGetJSON(base+"/v1/models", &doc); err != nil {
		return nil, fmt.Errorf("probe %s: %w", base+"/v1/models", err)
	}
	ids := make([]string, 0, len(doc.Data))
	for _, m := range doc.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf(
			"probe %s: the engine serves no models — is it fully started?",
			base+"/v1/models",
		)
	}
	return ids, nil
}

// probeProps fetches llama.cpp's /props once and returns its
// model_path hint — the loaded weights' location. The endpoint is
// best effort in every direction: an engine that refuses it, names
// no path, or answers non-JSON yields an empty string, and the
// verb carries on with the ids alone. Hints are candidates, not
// facts — `setup check` arbitrates against the bytes on disk.
func probeProps(base string) string {
	var doc struct {
		ModelPath string `json:"model_path"`
	}
	if err := setupGetJSON(base+"/props", &doc); err != nil {
		return ""
	}
	return doc.ModelPath
}

// setupGetJSON GETs url and decodes the body as JSON, with the
// probe timeout.
func setupGetJSON(url string, v any) error {
	client := &http.Client{Timeout: setupProbeTimeout}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("the answer is not JSON: %w", err)
	}
	return nil
}

// looksLikePath reports whether an id is already a filesystem path —
// some engines (llama.cpp without an alias) serve the weights file
// path as the model id.
func looksLikePath(id string) bool {
	return strings.ContainsRune(id, filepath.Separator) ||
		strings.ContainsRune(id, '/')
}

// ---------------------------------------------------------------- schema

// setupSchemaExample is the engine.json document shape, as a
// working example: loadEngineConfig accepts it as written (a test
// pins that), so the contract an agent writes against is the
// contract the daemon boots from. Every field of engineFile and
// ModelSpec appears; the notes map names each one's meaning.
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
  "probe_interval_s": 30,
  "probe_collapse": 4,
  "probe_floor_ms": 250,
  "probe_recover_count": 2,
  "pause_drain_s": 10,
  "notes": {
    "identity": "the engine's label; first word = the family the club records",
    "url": "shared engine base URL; a model's own url overrides it (#81)",
    "parallel": "engine concurrency when the engine speaks no /slots (#82)",
    "models": "one entry per model the daemon offers the club (#81)",
    "models[].id": "the id the engine's /v1/models serves; probe reads it",
    "models[].url": "a per-model base URL; empty resolves to the shared url",
    "models[].container": "gguf, rad, safetensors, exl2, exl3, nvfp4 (#89)",
    "models[].path": "the directory the container lies in",
    "models[].quant": "the claimed quantization, verbatim in the proposal",
    "models[].context": "the claimed context window, verbatim in the proposal",
    "probe_interval_s": "health probe cadence, seconds; 0 = default 30 (#22)",
    "probe_collapse": "collapse factor; 0 = default 4; must exceed 1",
    "probe_floor_ms": "absolute collapse floor, milliseconds; 0 = default 250",
    "probe_recover_count": "clean probes that end a collapse; 0 = default 2",
    "pause_drain_s": "in-flight grace, seconds; 0 = default 10; at most 25",
    "notes": "this documentation block; loadEngineConfig ignores unknown keys"
  }
}`

// runSetupSchema answers `setup schema`: the engine.json document
// shape on stdout. The example is loadEngineConfig-clean by
// construction (setupSchemaExampleValid pins it), so the shape an
// agent copies is the shape the daemon boots.
func runSetupSchema(args []string) int {
	if len(args) > 0 {
		setupNote("schema takes no flags")
		return 2
	}
	fmt.Println(setupSchemaExample)
	return 0
}
