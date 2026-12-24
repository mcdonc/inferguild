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
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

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
func runSetup(log *slog.Logger, args []string) int {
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
		log.Error("setup: unknown verb — the verbs are probe, locate, "+
			"check, write, schema", "verb", args[0])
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

// runSetupProbe answers `setup probe --engine-url URL`: the ids the
// engine's OpenAI surface serves, the context it states for each,
// and a best-effort weights path per id. The /v1/models list is the
// contract; the hint comes from llama.cpp's /props (its model_path)
// when the engine speaks it, and from any id that already looks
// like a path — engines name aliases freely, so hints stay
// candidates. A hint this machine does not hold is labeled the
// engine's own view, and translated through a running container's
// mounts when one covers it (#246).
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
	models, discovered, tried, err := probeWithDiscovery(*url)
	if err != nil {
		setupPrintRefusal(err, tried)
		return 1
	}
	res := setupProbeResult{EngineURL: *url}
	if discovered != "" {
		setupNote("the engine at %s refused the connection — it "+
			"answers at %s", *url, discovered)
		res.EngineURL = discovered
		res.EngineURLRequested = *url
	}
	// The /props hint is single-model (the path is the loaded
	// weights'); a multi-model engine's ids are never stamped with
	// another model's path.
	hint := ""
	if len(models) == 1 {
		hint = probeProps(res.EngineURL)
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

// setupPrintRefusal is probe's failure shape: the error, the ports
// a refused scan tried, and the hint that follows them (#246). A
// bare connection refused helps nothing; the tried list and the
// listening-ports line are the member's next move.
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

// labelPathHint marks a path hint's point of view. A hint this
// machine holds is the member's path. One it does not hold is the
// engine's own view — a containerized engine's /models is a volume
// mount, and the host path may differ — and the label says so, in
// the JSON and in a note. A running container's mounts translate
// the view into the host's when one covers it (#246).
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
  "pause_cooldown_s": 300,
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
    "pause_cooldown_s": "idle seconds before re-advertising (#268); 0 = 300",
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
