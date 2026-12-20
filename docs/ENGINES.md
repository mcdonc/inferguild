# Engines — bring your own

Attach-only (#110): the guild distributes no engines. Every beadle
meters an OpenAI-compatible engine the member already runs —
llama.cpp's llama-server, vLLM, Radiance, Ollama, oMLX,
llama-swap — and the guild's word is about models, prices, and
rungs, never about engine bytes. This chapter is the engine
contract: what the beadle needs from an engine, what it reports
about it, and what the guild stands behind.

The distribution this chapter used to describe — a pinned llama.cpp
matrix, per-backend archives, a signed bundle channel, a build
floor — is retired. Its history is in the issues (#19, #54, #64,
#110); the sections below describe what replaced it.

## The contract

An engine the beadle can meter speaks plain HTTP and answers:

| endpoint | required | shape |
|---|---|---|
| `GET /health` | yes | 200 once the engine is up; the body may carry a device report (`{"device": {"name": …, "backend": …}}` — the mock's shape) |
| `POST /v1/chat/completions` | yes | OpenAI-compatible, streaming and non-streaming |
| `GET /v1/models` | no | the ids the engine serves |
| `GET /slots` | no | an array of slot objects with `is_processing` flags — llama-server's shape; `slots_free` is the not-processing count |
| `GET /version` | no | `{"version": "0.8.5"}` (vLLM's self-report) |

The slots answer is the admission signal §3 names. An engine that
speaks no `/slots` advertises the configured `parallel` instead
(#82) — engine-level, never per-model: a swap-on-demand engine's
slots belong to the engine, and one engine answers for every id
behind its port. `/version` upgrades the advertisement's
`engine.version`; without it the config's label stands in.

The engine is the member's: its lifecycle, its weights, its
formats, its updates. The beadle probes, benchmarks, meters guild
jobs against it, and pauses serving when the member needs the
machine — it never spawns, restarts, patches, or updates the
engine.

## Attach mode

The installer and the NixOS module both write the same attach
config. The engine is the map (#81): a shared top-level url that
models resolve to, or a per-model url for engines that serve one
model per process — either or both.

```json
{
  "identity": "vllm 0.8",
  "url": "http://127.0.0.1:8000",
  "parallel": 4,
  "models": [
    {"id": "qwen3-32b"},
    {"id": "gpt-oss-20b"}
  ]
}
```

```json
{
  "identity": "llama.cpp b4321",
  "models": [
    {"id": "qwen3-32b", "url": "http://127.0.0.1:8000"},
    {"id": "llama-3.3-70b", "url": "http://127.0.0.1:8001"}
  ]
}
```

The installer flags:

- `--engine-url URL` selects the engine. Required: attach-only
  (#110), there is nothing to install without it.
- `--model ID` is a model the engine serves. Repeat the flag for
  several ids behind the one URL (#81). Each entry resolves to
  `--engine-url` unless a hand edit gives the model its own `url`.
  A re-run keeps an existing config's models.
- `--engine-identity S` labels the engine, such as `vllm 0.8` or
  `llama.cpp b4321`. Labels are printable ASCII. The default is an
  existing config's identity, else `attached`. The label's first
  word is the family the advertisement carries (#83). Name the
  engine when you know it.

Each distinct URL is probed on its own. Ids sharing a URL share its
slot counts. The first URL whose health answer carries a device
labels the advertisement's gpu object, and the OS probe covers the
nodes that report none. A URL that stops answering drops its own
ids from the advertisement, and the node goes unhealthy with it.

The installer runs on Linux and on Apple Silicon Macs (#107): a Mac
attaches its own engine (llama-server, Ollama, oMLX) and runs the
beadle as a LaunchDaemon. Intel Macs are refused at the door. The
guild's engines build for aarch64-darwin only, so attach on Intel
would be a second unsupported shape to package and test.

The advertisement carries the engine's identity (#83): the family
is the label's first word; the version prefers the engine's own
answer to `/version`, falling back to the label's version half when
the engine offers none — `hello` keeps the config string, because
hello is sent before the first probe.

## Trust: the assurance ladder (#84)

A slot's assurance rung is what the guild stands behind when it
routes to the model:

- **declared** — the default. The catalog lists the id, the member
  stands behind what their engine loaded, and the guildhall's
  policy floor decides whether such a model routes. Read that
  plainly: the guild trusts the member's word and verifies nothing
  above it without local weights to hash. A founder who wants more
  than a word sets the entry's `assurance_min` (#118). An entry
  floored at `hash-verified` routes only to nodes that hashed the
  weights in place. A proxy fronting someone else's API never
  reaches that rung.
- **hash-verified** — the container lane (#89): the member declares
  which catalog container their engine loads (gguf, rad,
  safetensors, exl2, exl3, or nvfp4) and the directory it lies in; the beadle hashes
  every file the signed set names in place — never fetched — and
  the ad claims the byte guarantee with the set's manifest digest.
  The config carries the pair:

```json
{
  "identity": "llama.cpp b4321",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "qwen3-32b", "container": "gguf",
     "path": "/srv/models/qwen3-32b"}
  ]
}
```

  Keep the directory outside /home on the NixOS module (the unit
  hides that tree) and outside nothing in particular for the
  installer — readable is enough, nothing is ever written.
- **challenge-verified** — the engine currently passes the guild's
  signed behavioral challenge (#9). The guildhall's verdict to
  mint; a beadle never sends it.

### Which container is mine

The one your engine's own launch line names — you downloaded the
weights and pointed the engine at them:

| Engine | What it loads | What you declare |
| ------ | ------------- | ---------------- |
| llama-server, llama-swap | the `.gguf` file you pass as `-m …` | `container: "gguf"`, path = the dir holding that file |
| vLLM | an HF snapshot: `model.safetensors.index.json` + its shards | `container: "safetensors"`, path = the snapshot dir |
| oMLX | an MLX snapshot — also safetensors files | `container: "safetensors"`, path = the snapshot dir |
| ExLlamaV2 | an exl2 quant dir: `model.safetensors.index.json` + `output.safetensors` | `container: "exl2"`, path = the quant dir |
| ExLlamaV3 | an exl3 quant dir: the index + its shards + `quantization_config.json` | `container: "exl3"`, path = the quant dir |
| vLLM, TensorFold | an NVIDIA NVFP4 checkpoint: `hf_quant_config.json` + the index's shards | `container: "nvfp4"`, path = the snapshot dir |
| Radiance | its `.rad` container | `container: "rad"`, path = the dir holding it |
| Ollama | a content-addressed blob store, no manifest names | declare nothing — stay at declared, or wait for the challenge rung |

The container word is the member's claim about the format the
engine loads. The hash rung proves the named files' bytes, not the
claim itself. An exl2 dir looks exactly like a safetensors set to
every checker, so nothing can catch a safetensors directory
declared as exl2. Declare what the engine loads — that is what the
word is for.

A wrong declaration fails safe: every file the signed set names
must exist under the declared path and hash clean, so a mismatched
directory means the model never advertises — and the journal names
the file that was missing or mismatched. An Ollama member's blobs
are content-addressed with no manifest names, so no directory can
match a set; that is what the declared rung (and, later, the
challenge rung) is for.

## The behavior lane

`beadle/e2elane` is the engine contract's behavior suite: template
rendering against golden outputs, slot reporting, reasoning-marker
handling, prefill timing — the checks a mock cannot lie about, plus
a negative control (a deliberately broken stand-in every check must
fail against).

The lane is the engine's operator: it launches the pinned
llama-server itself and the supervisor attaches to it, exactly the
production shape. Run it where you have a llama.cpp build:

```sh
go run ./beadle/e2elane -llama-server /path/to/llama-server \
  -model /path/to/smoke.gguf
```

`-selftest` needs no engine. The goldens under `engines/lane/` are
checked in; `-write-golden` re-pins them after a deliberate engine
move. CI runs the selftest only — the guild distributes no engines,
so no runner builds one (#110).

## The release channel

The guildhall's `-release-dir` serves the beadle set: one tarball
per platform, `beadle.version`, the pinned public half, and the
signed SHA256SUMS — engine-sign.sh's set, beadles only. The
installer downloads and verifies all of it before installing
anything. A guildhall with `-release-dir` demands `-catalog-key`:
the same guild key signs the catalog and the release set — one
trust root.

## What this is not yet

- The guildhall serves no weights and never will: the member's
  engine holds its own.
- No engine is auto-started: if the member's engine is down, the
  node is unhealthy and says so.
- The challenge rung has no mint yet (#9): a model can carry it on
  the wire only after the guildhall's challenge runner says so.
- Container hashing is read-only and in place; the guild never
  fetches, moves, or stores member weights.
- Windows beadles are not packaged.
