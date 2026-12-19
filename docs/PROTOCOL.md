# The beadle ↔ guildhall protocol

This is the wire contract between a **beadle** (the node agent) and a
**guildhall** (the guild's server). It is deliberately
language-agnostic: either side may be rewritten without the other
noticing, so long as the versioning rules below are honored. The
initial reference implementation is Go; this contract stays
language-agnostic so any port remains possible. The protocol is the
commitment; the implementations are disposable.

Conventions:

- **Transport:** one outbound WebSocket over TLS, beadle → guildhall,
  at `wss://<guildhall>/node`. The beadle always dials out; it never
  accepts connections. Reconnect with exponential backoff (1s → 30s,
  forever). All frames are single JSON objects, UTF-8, snake_case
  fields.
- **Envelope:** every message carries `v` (protocol version, integer),
  `type`, `mid` (opaque message id), `ts` (ISO 8601 UTC). Examples
  below omit `v`, `mid`, and `ts` for brevity; every real message
  carries them.
- **Forward compatibility:** receivers MUST ignore unknown fields and
  unknown message types. This rule is what makes the N−1 policy work.
- **Versioning:** the guildhall accepts the current protocol version
  and the one before it. The beadle sends its version in `hello`; the
  guildhall either proceeds at a common version (`welcome.v`) or
  replies `error{code: "unsupported_version"}` and closes.
- **IDs:** opaque strings, unique per sender. Tokens are bearer
  secrets: never logged, never echoed.

## 1. Session lifecycle

```
offline → linking → active ⇄ paused
                     ⇅ unhealthy (engine down; still connected)
                  ↘ draining → offline
```

`unhealthy` stays inside the connected states on purpose (§3): the
node keeps advertising, which is how the guildhall tells a broken
engine from a dead process. A fresh node is `unhealthy` from its
first advertisement until its startup self-benchmark passes — it
has not yet proven it can serve.

1. Beadle connects and sends `hello`.
2. Guildhall replies `welcome` (or closes with `unsupported_version` /
   `auth_failed`).
3. Steady state: the beadle sends `capacity` every 10s and on change;
   the guildhall sends `catalog.update` when the catalog changes and
   `job.start` when routing a request to this node.
4. Native WebSocket pings every 20s; a node missing 3 pings is
   considered offline. Jobs in flight when a connection dies are
   abandoned: the guildhall fails the client streams and meters what
   was delivered. **No job resumption in v1** — explicit non-goal.
5. Graceful shutdown: the beadle sends `state: "draining"`, finishes
   in-flight jobs, closes.

### hello — beadle → guildhall

```json
{"v": 1, "type": "hello", "mid": "m_01H...",
 "node_id": "n_7f3a...", "token": "ntok_...",
 "daemon": {"name": "beadle", "version": "0.1.0",
            "engine": "llama.cpp b1234", "os": "linux"}}
```

A first-time node without a token uses the linking flow (§2) instead
of sending `hello` with one.

### welcome — guildhall → beadle

```json
{"v": 1, "type": "welcome", "mid": "m_02H...",
 "heartbeat_s": 10, "catalog_version": 14,
 "server_time": "2026-12-20T12:00:00Z"}
```

## 2. Linking a new node (device flow)

A node that has never been linked — or whose token was revoked — asks
for a human approval:

1. The beadle sends `link.request`.
2. The guildhall replies `link.pending` with a code and a URL:
   `{"type": "link.pending", "code": "ABCD-1234",
     "url": "https://guildhall.example/link/ABCD-1234"}`.
3. The beadle displays the URL. A signed-in member approves it in the
   browser (binding the node to their account).
4. The beadle polls with `link.poll`; on approval the guildhall
   replies `link.granted`:
   `{"type": "link.granted", "node_id": "n_7f3a...",
     "token": "ntok_..."}`.
5. From then on the node authenticates with `hello`.

Implementation rules (phased in with the flow itself):

- **Polling is answered, not silent.** While no approval exists, a
  `link.poll` is answered with `link.pending` again — the same code,
  the same URL. A short-lived code that expires before approval is
  re-minted: the next poll carries a fresh `link.pending`, and the
  member uses the new URL.
- **The connection is the linking session.** The code lives as long
  as the connection that opened it: a dropped connection ends its
  link, and approval after that answers "unknown code".
- **`link.granted` ends the session.** The guildhall closes the
  connection after sending it; the node reconnects and
  authenticates with `hello`. A code grants exactly once — after
  the grant it is spent, and approving it again answers "unknown
  code".
- **Phase-0 approval is operator-shaped.** The approval surface is
  `POST /link/<code>/approve` (the `guildhall link approve <code>
  --member <name>` CLI posts to it); the member's browser page
  arrives with sign-in and replaces the CLI, not the route.

Phase-0 shortcut: the guildhall operator may mint a token manually and
configure the beadle with it directly. The device flow is the target
shape; the paste is a convenience, not a second mechanism.

## 3. Capacity advertisement — beadle → guildhall

Sent every 10s and immediately on any change. Routing decisions are
made from this message alone.

```json
{"v": 1, "type": "capacity", "mid": "m_03H...",
 "state": "active",
 "gpu": {"name": "AMD Radeon 7900 XTX", "backend": "vulkan",
         "memory_model": "discrete",
         "vram_total_mb": 24564, "vram_free_mb": 4100},
 "engine": {"family": "llama.cpp", "version": "b1234",
            "mode": "guild-built"},
 "bench": {"qwen3-14b-q4_tok_s": 31},
 "models": [
   {"id": "qwen3-14b-q4", "digest": "sha256:9f2c...",
    "assurance": "hash-verified", "slots_free": 2}
 ],
 "queue": {"depth": 1},
 "tiers": ["open"]}
```

- `state`: `active` (may take work), `paused` (local use has the GPU;
  the guildhall must not route here), `draining` (finishing only), or
  `unhealthy` (the node's engine is down).
  **Local-first is a protocol-level guarantee:** the beadle MUST enter
  `paused` whenever the member's own load needs the GPU.
  **Health is honest too:** a beadle whose engine is broken MUST NOT
  advertise `active`. It advertises `unhealthy` and alerts its member
  locally, and the guildhall MUST NOT route to an `unhealthy` node.
  The connection stays up: the advertisement is how the guildhall
  tells a broken engine from a dead process.
- `models[].digest`: the manifest digest of the exact verified
  artifact in memory. A model missing from the signed catalog makes
  the whole advertisement invalid — the guildhall meters and routes
  only against catalog digests. A `declared` model carries no
  digest: no artifact was hashed.
- `models[].assurance`: the trust ladder's rung the model claims
  (#79, #84). `hash-verified` is the byte guarantee: the beadle
  hashed the weights against the catalog manifest (#43).
  `challenge-verified` is the engine-agnostic guarantee: the engine
  currently passes the guild's signed behavioral challenge. The
  challenge infrastructure is a later subissue; nothing mints this
  rung yet, and the guildhall refuses the value at arrival — a
  beadle that sends it gets a bad message, not a stored claim.
  `declared` is the catalog's word alone: the id is cataloged and
  the member stands behind what their engine loaded — the rung for
  an attached model with no local artifact, until the challenge
  infrastructure gives attached models a stronger one. A guild-built
  engine claims `hash-verified` on every model, or the guildhall
  refuses the frame: it loaded and hashed the weights itself
  (#43), so any other rung is a lie the N−1 reading would reward.
  Absent means `hash-verified`: every beadle before the field was
  guild-built. An attached node MUST send the field — silence there
  would claim the byte guarantee by omission (the same shape as
  `gpu.memory_model`'s MUST on unified nodes), so the guildhall
  refuses an attached frame without it. A value outside the ladder
  is a bad message.
  The guildhall MUST NOT dispatch a model whose advertised rung is
  below the dispatch floor. The floor is the stricter of the moot's
  configured floor and the requester's `x-guild-assurance-min`
  header on the chat request (the value is case-exact, lowercase).
  The refusal shape is `engine_build_min`'s: the node is skipped for
  that dispatch, and the client sees the honest model-not-found.
- `gpu.backend` and `bench`: **measured, vendor-neutral capability.**
  The routing signal is what the node *is* (self-benchmarked tok/s on
  a reference model), not what its nameplate says — a Vulkan 7900
  XTX and a badly-cooled 4090 both report honestly. Driver-level
  queries are for choosing the bundle at install; the engine's own
  slot/KV reporting is the admission signal.
- `gpu.memory_model`: `discrete` or `unified`. Discrete is a card with
  its own VRAM. Unified is a GPU without a pool of its own, as on
  Apple: the OS grants it a share of system memory. On a unified node,
  `vram_total_mb` is that allocation and `vram_free_mb` is its
  headroom. Neither field ever reports whole-system free RAM. Free
  RAM is not reserved for the GPU. Absent means `discrete`, and a
  unified node MUST send the field.
- `engine`: which engine serves this node — family, version, mode
  (#83). `mode` is `guild-built` (the beadle spawned the guild's
  pinned llama.cpp bundle and hash-verified the weights) or
  `attached` (the member's own engine, already running — #79's URL
  mode). A guild-built node's version is the bundle's config fact
  (`b1234`). An attached node's version is the engine's own answer
  to `/version` where it offers one (vLLM does), the config label's
  word where it does not; the family is the config's declared label
  (`vllm`, `radiance`). `hello`'s `daemon.engine` stays the config
  string in both modes: hello is sent before the first probe, so
  the advertisement, refreshed every heartbeat, is the honest
  carrier of a reported version. Absent `engine` (a beadle that
  predates the field) reads as guild-built.
- `tiers`: which sensitivity tiers this node will serve. In phase 0
  every node serves `open` only. The field exists now so that trusted
  and legal-risk tiering later needs no protocol change.
- `slots_free`: concurrent-session headroom (KV-cache proxy) — the
  real-time admission signal. Slots are engine-level concurrency,
  never per-model: every model one engine serves advertises the same
  count (#82). An engine that reports no slots of its own (vLLM has
  no `/slots`) advertises its configured concurrency.

## 4. Catalog — guildhall → beadle

The signed catalog is the Book of Rates. Full snapshot on connect and
on every change (catalogs are small):

```json
{"v": 1, "type": "catalog.update", "mid": "m_04H...",
 "catalog_version": 14,
 "signature": "ed25519:...",
 "catalog": {
   "models": [
     {"id": "qwen3-14b-q4", "quant": "q4_k_m",
      "context": 32768,
      "price": {"in_per_1k": 6, "out_per_1k": 60},
      "tier_min": "t3",
      "engine_build_min": 1234,
      "files": [{"name": "model-00001-of-00002.gguf",
                 "sha256": "9f2c...", "bytes": 10485760000,
                 "url": "https://guildhall.example/w/..."}],
      "artifacts": [
        {"format": "safetensors",
         "files": [
           {"name": "model.safetensors.index.json",
            "sha256": "a41b...", "bytes": 42120},
           {"name": "model-00001-of-00004.safetensors",
            "sha256": "bc07...", "bytes": 9781205324}]}]}
   ]
 }}
```

The beadle MUST verify the signature and every file hash before
loading, and MUST refuse to serve a model whose files do not match the
signed manifest. Weight download is out-of-band HTTPS in phase 0
(torrent swarm later — also out-of-band; the swarm never speaks this
protocol).

`artifacts` carries the entry's attached containers (#89): the same
model identity as `files`, in the formats the members' own engines
load. The formats are GGUF, Radiance's `.rad`, and safetensors (the
index plus its shards). An attached node that declares which
container its engine loads and where it lies on disk gets the hash
rung (#79's ladder). The beadle hashes every file the signed set
names in place. It advertises `hash-verified` with that set's
digest, and the digest shares `files`' canonical domain, so the
guildhall's digest gate matches either. A gguf or rad set is one
file; a safetensors set is at least one file, the index plus its
shards the usual shape. Set files carry no `url`.
An attached node never fetches. The engine already holds the
weights, and downloaded bytes would vouch for weights the engine
never loaded. A container set is one format's manifest. Two sets in
one format are a bad catalog.

Two compatibility fields, enforced at both ends:

- `tier_min` is a **performance class** (VRAM band + expected tok/s
  band), not a vendor name. AMD, Intel, NVIDIA, and Apple nodes are
  commensurable by measurement.
- `engine_build_min` is the llama.cpp build that first supports the
  model's architecture and quant. The beadle MUST NOT load a model
  whose required build exceeds its pinned engine. The guildhall MUST
  NOT dispatch a model to a guild-built node whose `hello` reported
  a lower build. The floor is a guild-built-node fact (#83): the
  pinned bundle's number says nothing about a member's own engine.
  An `attached` node routes on its engine's own word, and the floor
  does not apply to it. Old engine + new quant = graceful refusal
  (never advertised); new engine + old quant = fine.

## 5. Jobs

### job.start — guildhall → beadle

```json
{"v": 1, "type": "job.start", "mid": "m_05H...", "job": "j_01H...",
 "model": "qwen3-14b-q4", "tier": "open",
 "request": {
   "messages": [{"role": "user", "content": "…"}],
   "temperature": 0.7, "max_tokens": 1024, "stream": true}}
```

`request` is the client's OpenAI chat-completions body (messages and
sampling parameters; `model` is resolved by the gateway to a catalog
id before dispatch). The beadle maps it onto the local engine.

If the beadle cannot take the job (race with its own capacity), it
replies `job.reject` `{"job": "j_01H...", "reason": "overloaded"}`
and the gateway reroutes that job. A node that routinely rejects is
deprioritized — routing policy, not protocol.

### Stream events — beadle → guildhall

The beadle normalizes engine output into events (it does not relay
SSE bytes; SSE is a client-facing wire detail, not the guild's
contract):

```json
{"type": "stream.delta", "job": "j_01H...", "text": "Hello"}
{"type": "stream.delta", "job": "j_01H...", "reasoning": "…"}
{"type": "stream.delta", "job": "j_01H...", "tool_call": {…}}
{"type": "stream.done",  "job": "j_01H...", "finish_reason": "stop",
 "usage_report": {"prompt_tokens": 91, "output_tokens": 40}}
{"type": "stream.error", "job": "j_01H...", "code": "engine_error",
 "message": "…"}
```

`usage_report` is the node's own count, **informational only**. The
gateway counts tokens itself and is the metering authority — node
reports are kept for audit, never used for credit.

### job.cancel — guildhall → beadle

```json
{"type": "job.cancel", "job": "j_01H..."}
```

The client went away. The beadle aborts the engine request and emits
nothing further for that job. Exactly one of `stream.done` /
`stream.error` terminates a *successful* stream; a cancelled job needs
neither — the gateway finalizes metering from what it relayed.

## 6. Metering and credit (gateway-side semantics)

Stated here because the protocol makes them enforceable:

- **Delivery-based credit:** the gateway credits a node for output
  that actually reached the client, from its own count.
- **Self-dealing denial:** the gateway knows which member owns which
  node; work served to yourself is metered and earns nothing.
- **Throughput plausibility:** answers faster than the model-on-GPU
  class allows are voided. This check reads the same stream events —
  no extra protocol.
- **Replay spot-checks compare same-build pairs** (or fuzzily):
  llama.cpp inference is deterministic per build, but kernels differ
  numerically across builds — a routine engine upgrade must not look
  like model substitution. Compare nodes reporting the same
  `hello.daemon.engine` build; guilds wanting bit-reproducible audits
  may pin an exact build network-wide (strict mode).
- Signed receipts (requester + node) arrive with phase-2 direct P2P
  transport, when the gateway stops being the relay. Reserved field:
  `receipt.sig`.

## 7. Errors

Typed `error` messages, either direction: `unsupported_version`,
`auth_failed`, `bad_message`, `model_unavailable`, `engine_error`,
`overloaded`, `catalog_invalid`, `internal`. Session-level errors
close the connection; job-level errors fail that job only.

## 8. Reserved for later (implementations must ignore these fields)

`spot` / `preempt` (phase-1 queue classes), `model.load` /
`model.unload` (phase-1 dynamic placement — guildhall → beadle load
requests), `peer` (federation provenance), `receipt.sig`, `p2p`
(phase-2 endpoint hints for direct client↔node transport), `seed`
(swarm participation). The ignore-unknown-fields rule is the
mechanism: v1 software must keep working when these appear.

## Non-goals

No job resumption across reconnects. No node↔node messages. No
guildhall↔guildhall federation transport (peering is a separate
contract). No weights transfer inside this protocol. No per-user
state anywhere on the serving side — the token-utility boundary is a
protocol invariant, not just a design preference.
