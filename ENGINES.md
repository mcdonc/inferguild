# Engines — bring your own

Attach-only (#110): the guild distributes no engines. Every daemon
meters an OpenAI-compatible engine the member already runs —
llama.cpp's llama-server, vLLM, Radiance, Ollama, oMLX,
llama-swap — and the guild's word is about models, prices, and
rungs, never about engine bytes. This chapter is the engine
contract: what the daemon needs from an engine, what it reports
about it, and what the guild stands behind.

The distribution this chapter used to describe — a pinned llama.cpp
matrix, per-backend archives, a signed bundle channel, a build
floor — is retired. Its history is in the issues (#19, #54, #64,
#110); the sections below describe what replaced it.

## The contract

An engine the daemon can meter speaks plain HTTP and answers:

| endpoint | required | shape |
|---|---|---|
| `GET /health` | yes | 200 once the engine is up; the body may carry a device report (`{"device": {"name": …, "backend": …}}` — the mock's shape). The path is configurable: `health_path` in the engine config sets it, one path for every endpoint the config probes. K8s-shaped engines that answer `/healthz` set it (#505) |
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

Sizing `parallel` when the engine speaks no `/slots` (#382): set
it to the engine's running concurrency, not to the request count
it accepts before refusing. Radiance and vLLM call the running
number `max-num-seqs`. llama-server calls it `--parallel`.
Radiance at `max-num-seqs: 2` accepts 16 concurrent requests
before refusing more (measured on v2.12.0). The extra requests
wait inside the engine, beyond what the admission signal carries.
Only running sessions hold KV cache, and `slots_free` is a
KV-cache proxy (§3). The honest number is the running one.

The daemon uses the same number as a job gate (#381). A
`job.start` beyond the node's slot count is answered `job.reject
{"reason": "overloaded"}` (§7), and the gateway reroutes it to
another node. The gate follows the probe: an engine restarted
with a different slot count re-sizes the gate within a heartbeat.

The gate counts the `/slots` total, not the free slots the
advertisement carries. Free already subtracts the node's own
running jobs, and a gate sized by it would settle at half
capacity on an engine serving only guild traffic. A node with
several engine processes (a per-model url) gates on each
process's own count. The pools are keyed per process. A burst
aimed at one model can spend only that process's slots. Ids
sharing one process share its budget (#403). With one
process, the common shape, the request never reaches a full
engine and the engine's own 429 never becomes the client's
error.

A 429 can still happen: the gate counts guild work only, and
the member's local traffic can fill the engine. A job the engine
answers 429 gets the same §7 reject (#379). The client sees the
retryable 503, not a 502. Challenge probes keep their own path: a
429 there fails the probe, and the failed verdict stands until it
goes stale — the set is re-dispatched on the scheduler's ordinary
cadence, not rerouted (§9).

The engine is the member's: its lifecycle, its weights, its
formats, its updates. The daemon probes, benchmarks, and meters
guild jobs against it. The member pauses serving with `guild pause`
when they need the machine. The daemon never spawns, restarts,
patches, or updates the engine.

## Attach mode

The installer and the NixOS module both write the same attach
config. The engine is the map (#81): a shared top-level url that
models resolve to, or a per-model url for engines that serve one
model per process — either or both.

The url may point at a local engine or a remote one (#458). The
config load checks only that the url holds a host.

The url may point at the engine through an mDNS host: the `.local`
name an appliance box answers under (#522). Plain DNS carries no
answer for such a name, and Go's resolver reads the name server
only. The daemon asks the LAN's mDNS group first, connects to the
address the engine answers from, and keeps the `.local` name as the
request's Host header. A url the name server already answers for is
unaffected.

```json
{
  "identity": "vllm 0.8",
  "url": "http://127.0.0.1:8000",
  "parallel": 4,
  "models": [
    {"id": "qwen3-32b", "container": "safetensors",
     "path": "/srv/models/qwen3-32b", "quant": "q4_k_m",
     "context": 32768},
    {"id": "gpt-oss-20b", "container": "safetensors",
     "path": "/srv/models/gpt-oss-20b", "quant": "fp8",
     "context": 16384}
  ]
}
```

Every model carries its container, its directory, and the serving
facts it claims (#147). An id-only entry is a config the daemon
refuses at boot: byte validation is the trust floor.

```json
{
  "identity": "llama.cpp b4321",
  "models": [
    {"id": "qwen3-32b", "url": "http://127.0.0.1:8000",
     "container": "gguf", "path": "/srv/models/qwen3-32b",
     "quant": "q4_k_m", "context": 32768},
    {"id": "llama-3.3-70b", "url": "http://127.0.0.1:8001",
     "container": "safetensors", "path": "/srv/models/llama-3.3-70b",
     "quant": "q4_k_m", "context": 131072}
  ]
}
```

The installer flags:

- `--engine-url URL` selects the engine. Required: attach-only
  (#110), there is nothing to install without it.
- `--model ID` is a model the engine serves. Repeat the flag for
  several ids behind the one URL (#81). Name the id to carry the
  model's serving settings. The same weights at different contexts
  then stay distinct ids (PROTOCOL.md §11). Each entry resolves to
  `--engine-url`, or to the model's own `url` when its run named a
  different engine. A re-run keeps an existing config's models.
- `--container FMT`, `--path DIR`, `--quant WORD`, `--context N`
  are the model's intake (#147), each applied to the `--model`
  before the next one: the format the engine loads, the directory
  the container lies in, and the serving facts the member claims.
  A model leaves the installer with all four, or the installer
  refuses — an id alone is a config the daemon refuses at boot.
- `--engine-identity S` labels the engine, such as `vllm 0.8` or
  `llama.cpp b4321`. Labels are printable ASCII. The default is an
  existing config's identity, else `attached`. The label's first
  word is the family the advertisement carries (#83). Name the
  engine when you know it.
- `--parallel N` states the engine's concurrency: the slots it
  truly runs at once. Radiance and vLLM call the number
  `max-num-seqs`; llama-server calls it `--parallel`. Never state
  the request count the engine accepts before refusing (#382).
  The daemon gates jobs on the number (#381). `guild attach` and
  `setup write` both record it. An unset flag keeps the standing
  value; a fresh attach with no number states two (#526). To
  change it later, run attach with no `--model`. The daemon reads
  engine.json at boot, so the new number gates after a restart.

Each distinct URL is probed on its own. Ids sharing a URL share its
slot counts. The first URL whose health answer carries a device
labels the advertisement's gpu object, and the OS probe covers the
nodes that report none. The OS probe measures the daemon's own
machine. When a remote engine reports no device of its own, the
advertisement's gpu object carries the daemon machine's hardware,
not the engine's. The appliance lane replaces that fallback with
a stated gpu (#481): a declared model must carry the serving box's
gpu facts, and the OS probe never labels a node that states one.
A URL that stops answering drops its own ids
from the advertisement, and the node goes unhealthy with it.

An engine may demand a credential. The config carries it as
`api_key`, the same class as the url: transport detail that stays
on the node. A top-level `api_key` covers every model, and a model
may name its own for a process that demands a different key.
Auth is a property of the engine process, like the port: one url,
one key. Two models on one url that resolve to different keys
refuse the boot.

The value may name an environment variable, `$LLAMA_KEY`. The secret
stays in the engine's launcher and the config carries the name. Or
the config may name `api_key_file`, a path whose contents are the
key. The daemon reads it at config load and trims it. A value with
no `$` is a literal key. It enters the config file as written.
Where both stand on a level, `api_key` wins.

The installer records the variable with `--engine-api-key-env`.
The daemon stamps the resolved key as `Authorization: Bearer` on
every engine call. A variable that names nothing, or a file that
cannot be read, refuses the boot. The key appears in no
advertisement, no proposal, and no guildhall store.

One caveat is the member's to weigh. The engine cannot tell the
member's own calls from guild calls. Both carry the same key. An
engine that rate-limits per key makes personal use and guild load
contend above the slot layer. The TTFT contention probe still
catches the squeeze.

The installer runs on Linux and on Apple Silicon Macs (#107): a Mac
attaches its own engine (llama-server, Ollama, oMLX) and runs the
daemon as a LaunchDaemon. Intel Macs are refused at the door. The
guild's engines build for aarch64-darwin only, so attach on Intel
would be a second unsupported shape to package and test.

Windows machines download from the same release set (#418): the
Windows tarball holds `guild.exe`. The verbs are the same, and the
engine a Windows member runs is theirs, as on every platform. The
recipe's step 1 carries the PowerShell fetch.

The advertisement carries the engine's identity (#83): the family
is the label's first word; the version prefers the engine's own
answer to `/version`, falling back to the label's version half when
the engine offers none — `hello` keeps the config string, because
hello is sent before the first probe.

## Trust: the assurance ladder (#84)

A slot's assurance rung is what the guild stands behind when it
routes to the model:

- **hash-verified** — the only rung an attach config produces, and
  the byte guarantee. The member declares which catalog container
  their engine loads (gguf, rad, safetensors, exl2, exl3, or nvfp4)
  and the directory it lies in; the daemon hashes every file the
  signed set names in place — never fetched — and the ad claims the
  byte guarantee with the set's manifest digest. The config carries
  the pair, with the serving facts the member claims (#147):

```json
{
  "identity": "llama.cpp b4321",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "qwen3-32b", "container": "gguf",
     "path": "/srv/models/qwen3-32b",
     "quant": "q4_k_m", "context": 32768}
  ]
}
```

  Keep the directory outside /home on the NixOS module (the unit
  hides that tree) and outside nothing in particular for the
  installer — readable is enough, nothing is ever written.
- **declared** — the catalog lists the id and the member stands
  behind what their engine loaded, with nothing hashed. The config
  no longer produces this rung (#147): an id attached by name alone
  is the trust hole the entry comparison exists for, so a model
  without a declared container is refused at startup. The rung stays
  in the protocol for future shapes (weights-less proxies), where an
  entry floored at `hash-verified` (#118) keeps them out of the
  routing surface.
- **challenge-verified** — the engine currently passes the guild's
  signed behavioral challenge (#9). The guildhall's verdict to
  mint; a node never sends it.

### The words the config claims (#147)

The founder blesses an entry with serving facts: a quant and a
context window. The daemon holds the signed entry, and a config
word that contradicts it refuses the model — the model does not
load, does not advertise, and the journal names both words. The
claim is policed where it is made, exactly as a hash mismatch is.

Only a word both sides state is compared. An absent quant or context
claims nothing of its own, and the entry's word governs alone. A
matching word changes nothing. The check polices the config against
the entry, never the engine against the config: a member who claims
the entry's window and serves less is caught by nothing here, and
omission adds no new way to lie — the plausibility bands (#36)
remain the forensic net.

- **Context is exact match, at every rung.** The bytes pin the
  weights, not the window the engine serves them through, so the
  config's word is the only fact about it even on hash-verified
  models. A smaller window is not the stricter fact: the relay's
  token bands derive from the entry's number, and a node serving
  less breaks the requests that number routes. A larger one
  contradicts the signed contract the same way. The honest paths
  are the entry's number in the config, or a corrected entry —
  the founder's hand edit of the catalog stays open as the
  deliberate exception.
- **Quant is checked at the declared rung only.** At the hash rung
  the bytes arbitrate: within one format, a different quant is a
  different artifact whose hashes refuse. An entry may carry
  several sets — a gguf and a safetensors for the same id — and its
  single quant word cannot describe every one, so the word is not
  what the byte rung rests on. Verified weights serve even against a
  stale entry word — the entry is the founder's to correct, not
  the member's to out-argue with a contradicting config. The
  intake still records the word (the installer asks for it): the
  draft carries it, and a future non-byte claim will be policed by
  it.

An update re-run keeps an existing config's models — and refuses a
kept block whose models name no container (#147). Add the container
and the directory to every model first, then update.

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
| Ollama | a content-addressed blob store, no manifest names | no attach today — the blobs cannot match a signed set; wait for the challenge rung |

A single-file format (gguf, rad, a bare safetensors file) in a
directory holding two of them (an old model's weights left beside
the new one) needs `file` in the model entry: the bare name of the
container the engine loads, inside `path`. Without it the lane
refuses, since which one the engine loads is not guessable.
Index-based sets already name their shards, so `file` does not
apply to them. `setup write` and `setup check` take the same
`--file` flag.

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
match a set; there is no attach for that shape today, and the
challenge rung is the lane that may carry it later.

## The behavior lane

`guild/e2elane` is the engine contract's behavior suite: template
rendering against golden outputs, slot reporting, reasoning-marker
handling, prefill timing — the checks a mock cannot lie about, plus
a negative control (a deliberately broken stand-in every check must
fail against).

The lane is the engine's operator: it launches the pinned
llama-server itself and the supervisor attaches to it, exactly the
production shape. Run it where you have a llama.cpp build:

```sh
go run ./guild/e2elane --llama-server /path/to/llama-server \
  --model /path/to/smoke.gguf
```

`--selftest` needs no engine. The goldens under `engines/lane/` are
checked in; `--write-golden` re-pins them after a deliberate engine
move. CI runs the selftest only — the guild distributes no engines,
so no runner builds one (#110).

## The release channel

The guildhall's `--release-dir` serves the release set: one `guild`
and one `guildhall` tarball per platform (#418), `guild.version`,
the pinned public half, and the SHA256SUMS checksum index. The
platforms are linux amd64/arm64, darwin arm64 (#107), and windows
amd64/arm64 (#418). The installer downloads the artifacts and
verifies the checksums before installing anything. The channel
reads its dir and never writes one. A Nix store path therefore
serves as well as a mutable directory.

On NixOS the set is built, not staged (#168). The flake's
`releaseSet` output builds guild and guildhall for every served
platform from the same source as the daemon, tars them, stamps the
version, and writes the checksums. A guildhall host points
`releaseDir` at that store path:

```nix
services.guildhall.releaseDir =
  "${inputs.inferguild.packages.x86_64-linux.releaseSet}";
```

The set moves with the daemon through one `flake.lock` pin. A lock
bump updates both at once. A format change can therefore never
crash-loop a host on a stale staged dir, and no human stages
anything after a rebuild. The boot check stays: every artifact
must match its checksum, and the dir must hold nothing unlisted.
There is no signature to verify. The set's provenance is the lock
pin itself.

Guildhalls not run on NixOS keep a hand-staged directory, whose
provenance is the operator's own staging. Upgrading from a
pre-#170 set means deleting the old `SHA256SUMS.sig`: the channel
now refuses any file it does not know.

## What this is not yet

- The guildhall serves no weights and never will: the member's
  engine holds its own.
- No engine is auto-started: if the member's engine is down, the
  node is unhealthy and says so.
- The challenge rung has no mint yet (#9): a model can carry it on
  the wire only after the guildhall's challenge runner says so.
- Container hashing is read-only and in place; the guild never
  fetches, moves, or stores member weights.
- Windows serving nodes are not packaged.
