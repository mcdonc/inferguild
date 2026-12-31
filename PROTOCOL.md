# The daemon ↔ guildhall protocol

This is the wire contract between a **daemon** (the node agent) and a
**guildhall** (the guild's server). It is deliberately
language-agnostic: either side may be rewritten without the other
noticing, so long as the versioning rules below are honored. The
initial reference implementation is Go; this contract stays
language-agnostic so any port remains possible. The protocol is the
commitment; the implementations are disposable.

Conventions:

- **Transport:** one outbound WebSocket over TLS, daemon → guildhall,
  at `wss://<guildhall>/node`. The daemon always connects out; it never
  accepts connections. Reconnect with exponential backoff (1s → 30s,
  forever). All frames are single JSON objects, UTF-8, snake_case
  fields.
- **Default address:** the hall listens on `127.0.0.1:8093` by
  default. The guild CLIs connect to the same address when no flag
  sets a hall. `--addr` overrides the listen address, and the NixOS
  module's `listenAddress` overrides it for the service. A `--hall`
  URL with no port uses the scheme's standard port:
  443 for https and wss, 80 for http and ws. A hall on a nonstandard
  port needs its port in the URL.
- **Envelope:** every message carries `v` (protocol version, integer),
  `type`, `mid` (opaque message id), `ts` (ISO 8601 UTC). Examples
  below omit `v`, `mid`, and `ts` for brevity; every real message
  carries them.
- **Forward compatibility:** receivers MUST ignore unknown fields and
  unknown message types. This rule is what makes the N−1 policy work.
- **Versioning:** the guildhall accepts the current protocol version
  and the one before it. The daemon sends its version in `hello`; the
  guildhall either proceeds at a common version (`welcome.v`) or
  replies `error{code: "unsupported_version"}` and closes.
- **IDs:** opaque strings, unique per sender. Tokens are bearer
  secrets: never logged, never echoed.

## 1. Session lifecycle

```
offline → active ⇄ paused
            ⇅ unhealthy (engine down; still connected)
         ↘ draining → offline
```

`unhealthy` stays inside the connected states on purpose (§3): the
node keeps advertising, which is how the guildhall tells a broken
engine from a dead process. A fresh node is `unhealthy` from its
first advertisement until its startup self-benchmark passes — it
has not yet proven it can serve.

1. Daemon connects and sends `hello`.
2. Guildhall replies `welcome` (or closes with `unsupported_version` /
   `auth_failed`).
3. Steady state: the daemon sends `capacity` every 10s and on change;
   the guildhall sends `catalog.update` when the catalog changes and
   `job.start` when routing a request to this node.
4. Native WebSocket pings every 20s; a node missing 3 pings is
   considered offline. Jobs in flight when a connection dies are
   abandoned: the guildhall fails the client streams and meters what
   was delivered. **No job resumption in v1** — explicit non-goal.
5. Graceful shutdown: the daemon sends `state: "draining"`, finishes
   in-flight jobs, closes.

### hello — daemon → guildhall

```json
{"v": 1, "type": "hello", "mid": "m_01H...",
 "node_id": "n_7f3a...", "token": "ntok_...",
 "daemon": {"name": "daemon", "version": "0.1.0",
            "engine": "llama.cpp b1234", "os": "linux"}}
```

A node with no stored identity does not get that far: the daemon
refuses at startup instead (the identity is minted by `guild
attach`, the member's one command, #242 — hello is the only
handshake).

### welcome — guildhall → daemon

```json
{"v": 1, "type": "welcome", "mid": "m_02H...",
 "heartbeat_s": 10, "catalog_version": 14,
 "server_time": "2026-12-20T12:00:00Z"}
```

## 2. Node identity — the attach command

The device flow this section once specified (link.request →
link.pending → poll → link.granted, a human approving a code) is
retired (#242). The flow assumed nobody was home on the node
machine — but attaching requires a human at its keyboard (the
engine URL, the weights path), and that human is the member.

The replacement is one member-API call:

- The member runs `guild attach` on the machine being attached.
  The member token authenticates it (the invitation already
  answered the trust question), the command writes the engine
  config through the setup verbs' validators, pins the trust root
  from the hall's public release route (below), and calls
  `POST /nodes` (§12) — the guildhall mints `node_id` + `ntok_...`
  and binds them to the caller in one ledger transaction.
- The command writes the identity to the state dir's `node.json`
  (0600). The daemon's first `hello` carries it — connected,
  serving, one connection, no waiting phase.

The member token is used for the one mint call and never written
anywhere on the node: the daemon's runtime credential is the
scoped node identity alone. A node whose token is rejected
(a revoked or replaced row) discards it and refuses — the fix is
a fresh `guild attach`, not anything the daemon does on its own.

The member sees and cleans up the identities minted against their
account (#245). `GET /nodes` answers with the caller's live node
identities: the node id, the issued stamp, and the last-seen when
the registry knows one. The reply also carries the quota's cap.
`POST /nodes/{id}/revoke` kills one of the caller's own; a
stranger's node gets the same 404 sentence as an unknown id. The
CLI verbs are `guild nodes` and `guild nodes revoke <node-id>`.

`guild attach --mint` sends the standing identity in the mint's
`replaces` field, and the mint's transaction revokes it. The
re-mint leaves one live row, not two.

The state dir is the daemon's whole configuration (#252). After a
successful attach it holds three files: `node.json` (0600, the
identity), `engine.json` (the engine config), and `catalog.pub`
(the trust root, 0644). Attach pins the trust root from the
hall's public release route: `GET /release/guild-engine-signing.pub`,
no member token involved. The body must parse as a PKIX PEM
public key, or attach refuses. The pin is pin-once: an existing
`catalog.pub` is never overwritten.

The pin is trust-on-first-fetch. An attacker present during
attach could plant their key. That is the same trust level as
the documented member flow of downloading the key from the hall
over TLS, and once pinned, the key survives every later MITM
attempt on the websocket.

`guild serve` resolves its `--engine` and `--catalog-key`
defaults to the state dir's own files. The bare serve line
`guild serve --hall <base> --state <dir>` is a working
daemon. The base is the hall's HTTP URL. The daemon derives its
`/node` socket from it. The NixOS module keeps the strict pin: it seeds its
`catalogKeyFile` into the state dir at activation, seed-once.
The unit passes no `--engine` and no `--catalog-key`.

The paste path this section once carried (the guildhall operator
mints a token by hand and hands the daemon a `--node`/`--tokens`
pair) is retired (#250): one credential shape, the state dir's
`node.json`, and `guild attach` is the one minting act. A
deployment still holding a phase-0 tokens JSON converts its data
once. The tokens file exists in two shapes (a flat `node_id ->
token` map, and the entry-object form the guildhall writes), and
the conversion reads either. Run it as the user that runs the
daemon, so the daemon can read its own identity:

    tok="$(jq -r --arg id n_abc123 \
      'if (.[$id] | type) == "object" then .[$id].token else .[$id] end
       | if type == "string" then . else "" end' tokens.json)"
    [ -n "$tok" ] || { echo "no token for $id in tokens.json"; exit 1; }
    (umask 077; jq -n --arg id n_abc123 --arg tok "$tok" \
      '{node_id: $id, token: $tok}' > <state dir>/node.json)

The filter maps a missing id, a null, and a non-string token to the
empty string, and the guard refuses the conversion on one. The harm
it prevents: an empty or junk token would write a `node.json` the
daemon starts on and the guildhall then rejects. The next
`guild attach` would then silently mint a second identity,
orphaning the old node's row (#245). The umask keeps the file 0600
from the first write.

## 3. Capacity advertisement — daemon → guildhall

Sent every 10s and immediately on any change. Routing decisions are
made from this message alone.

```json
{"v": 1, "type": "capacity", "mid": "m_03H...",
 "state": "active",
 "gpu": {"name": "AMD Radeon 7900 XTX", "backend": "vulkan",
         "memory_model": "discrete",
         "vram_total_mb": 24564, "vram_free_mb": 4100},
 "engine": {"family": "llama.cpp", "version": "b1234",
            "mode": "attached"},
 "bench": {"qwen3-14b-q4_tok_s": 31},
 "models": [
   {"id": "qwen3-14b-q4", "digest": "sha256:9f2c...",
    "assurance": "hash-verified", "slots_free": 2}
 ],
 "queue": {"depth": 1}}
```

- `state`: `active` (may take work), `paused` (the member has taken
  the node back; the guildhall must not route here), `draining`
  (finishing only), or
  `unhealthy` (the node's engine is down).
  **Local-first is a protocol-level guarantee:** the member stops
  guild work with `guild pause`, and the daemon MUST stop taking
  guild work in the `paused` state. Automatic step-aside is a phase 1
  feature (#310); in phase 0 the pause is the member's command.
  **Health is honest too:** a node whose engine is broken MUST NOT
  advertise `active`. It advertises `unhealthy` and alerts its member
  locally, and the guildhall MUST NOT route to an `unhealthy` node.
  The connection stays up: the advertisement is how the guildhall
  tells a broken engine from a dead process.
- `models[]` names a model once. A second slot for a model
  already named is a bad message: the relay routes to the first
  free slot and bills the rung it judged there, so a declared slot
  beside a hash-verified twin would make the billed rung ambiguous
  (#92). One slot per model is the honest shape — the daemon
  resolves a model to one engine endpoint.
- `models[].digest`: the manifest digest of the exact verified
  artifact in memory. A model missing from the signed catalog makes
  the whole advertisement invalid — the guildhall meters and routes
  only against catalog digests. A `declared` model carries no
  digest: no artifact was hashed.
- `models[].assurance`: the trust ladder's rung the model claims
  (#79, #84). `hash-verified` is the byte guarantee: the daemon
  hashed the weights against the catalog manifest (#43).
  `challenge-verified` is the engine-agnostic guarantee: the engine
  currently passes the guild's signed behavioral challenge (§9).
  The guildhall mints the rung from its own verdict. A daemon never
  sends the value, and the guildhall refuses it at arrival — a
  self-claimed rung that skips the digest gate is the fraud the
  ladder closes.
  `declared` is the catalog's word alone: the id is cataloged and
  the member stands behind what their engine loaded — the rung for
  an attached model with no local artifact. A model whose node
  currently passes the guild's challenge routes at
  `challenge-verified` (§9), above whatever weaker rung the ad
  claims. The field is REQUIRED — attach-only (#110), every daemon
  meters a member engine, and silence would claim the byte
  guarantee by omission (the same shape as `gpu.memory_model`'s
  MUST on unified nodes). The guildhall refuses a frame whose
  slots omit the rung. A value outside the ladder is a bad
  message. The challenge rung's evidence is §9: a node's captures
  earn the rung only through the guildhall's verdict, and the rung
  stands only while the current challenge passes.
  The guildhall MUST NOT dispatch a model whose advertised rung is
  below the dispatch floor. The floor is the stricter of the moot's
  configured floor and the requester's `x-guild-assurance-min`
  header on the chat request (the value is case-exact, lowercase).
  The refusal shape: the node is skipped for that dispatch, and
  the client sees the honest model-not-found. The cataloged entry
  can set its own floor (`assurance_min`, §4): the guildhall
  refuses a dispatch whose minted rung ranks below the entry's
  requirement too.
- `gpu.backend` and `bench`: **measured, vendor-neutral capability.**
  The routing signal is what the node *is* (self-benchmarked tok/s on
  a reference model), not what its nameplate says — a Vulkan 7900
  XTX and a badly-cooled 4090 both report honestly. Driver-level
  queries are for local-first signals; the engine's own slot/KV
  reporting is the admission signal. The gpu object describes the
  daemon's own machine. A remote engine that reports no device of
  its own carries the daemon machine's hardware (ENGINES.md).
- `gpu.memory_model`: `discrete` or `unified`. Discrete is a card with
  its own VRAM. Unified is a GPU without a pool of its own, as on
  Apple: the OS grants it a share of system memory. On a unified node,
  `vram_total_mb` is that allocation and `vram_free_mb` is its
  headroom. Neither field ever reports whole-system free RAM. Free
  RAM is not reserved for the GPU. Absent means `discrete`, and a
  unified node MUST send the field.
- `engine`: which engine serves this node — family, version, mode
  (#83). Attach-only (#110): `mode` is `attached` — the member's
  own engine, already running (#79's URL mode). The version is the
  engine's own answer to `/version` where it offers one (vLLM
  does), the config label's word where it does not; the family is
  the config's declared label (`vllm`, `radiance`, `llama.cpp`).
  `hello`'s `daemon.engine` stays the config string: hello is sent
  before the first probe, so the advertisement, refreshed every
  heartbeat, is the honest carrier of a reported version. Absent
  `engine` (a node that predates the field) reads as attached —
  there is no other kind.
- `slots_free`: concurrent-session headroom (KV-cache proxy) — the
  real-time admission signal. Slots are engine-level concurrency,
  never per-model: every model one engine serves advertises the same
  count (#82). An engine that reports no slots of its own (vLLM has
  no `/slots`) advertises its configured concurrency. The guildhall
  counts each node's dispatched-not-terminal jobs. A node whose
  in-flight work has reached the advertised headroom counts as full.
  A burst beyond a node's capacity is not dispatched to that node.
  The excess routes to another node with capacity, or is answered 503
  overloaded when none has (#380).

## 4. Catalog — guildhall → daemon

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

The daemon MUST verify the catalog's signature, and MUST refuse to
advertise a model whose declared container does not match the signed
manifest (#89). It MUST also refuse a model whose configured serving
facts contradict the entry's words (#147): a config claiming a
quant or a context window the founder did not bless does not load
and does not advertise, and the refusal log names both words.
Context is exact match at every rung, quant only where bytes cannot
arbitrate it. Attach-only (#110): the daemon never fetches weights
— the member's engine already holds them, and downloaded bytes would
vouch for weights the engine never loaded.

`artifacts` carries the entry's attached containers (#89): the same
model identity as `files`, in the formats the members' own engines
load. The formats are GGUF, Radiance's `.rad`, safetensors (the
index plus its shards), and the quant formats whose weights also
travel as safetensors files: exl2, exl3, and nvfp4 (#143). An
attached node that declares which
container its engine loads and where it lies on disk gets the hash
rung (#79's ladder). The daemon hashes every file the signed set
names in place. It advertises `hash-verified` with that set's
digest, and the digest shares `files`' canonical domain, so the
guildhall's digest gate matches either. A gguf or rad set is one
file. A safetensors, exl2, exl3, or nvfp4 set is at least one file,
usually the index plus its shards. An exl3 set also carries
`quantization_config.json`, and an nvfp4 set carries
`hf_quant_config.json`. Each is the format's quant config, hashed
with the set. Set files carry no `url`.
An attached node never fetches. The engine already holds the
weights, and downloaded bytes would vouch for weights the engine
never loaded. A container set is one format's manifest. Two sets in
one format are a bad catalog.

`rates` carries the entry's per-rung pricing (#92): an override for
the `challenge-verified` rung and one for the `hash-verified` rung,
each a price like `price`. A slot bills the override its rung
carries, and the base `price` serves every rung without one. The
rate a job bills is the rung the dispatch judged, the mint
included (§3). Overrides publish with the entry: pricing is the
public contract.

`assurance_min` carries the entry's minimum routing rung (#118): the
ladder word a slot must meet before the model routes at all. The
guildhall refuses a dispatch whose slot's minted rung ranks below
the entry's requirement, whatever the policy floor (#84) and the
request say. The value is one of `declared`, `challenge-verified`,
or `hash-verified`, or the field is absent. Absent is the default:
the declared rung suffices, under the policy floor and the digest
gate (#44). An entry set to `hash-verified` refuses every engine
that holds no cataloged artifact. A proxy fronting a commercial
subscription is exactly that shape. The field is part of the signed
body: weakening it is a new signature and a version bump, a loud
visible edit.

`max_output_tokens` carries the entry's output cap (#236): the
tokens one reply may spend. The value is a positive token count
below the entry's `context`, or the field is absent — absent names
no cap, and clients fall back to their own constant. The cap is
the one owner of the output budget: a client sends it as
`max_tokens`, and no layer rewrites the number along the way
(#114's gateway raise retired with it). The floor gate prices the
cap the request carries. A request that omits the cap prices at
the hall's configured budget (§6). The gateway publishes the
cap on `/v1/models` as `x-guild-max-output-tokens` (DESIGN's
client conventions). The field is part of the signed body:
retuning it is a new signature and a version bump, a loud visible
edit.

`reasoning` marks a thinking model (#236): true when the model
spends tokens in `reasoning_content` before any user-visible
content. The gateway publishes the flag on `/v1/models` as
`x-guild-reasoning`, and a thinking model's label ends in
`thinks`. The flag carries no token number — the budget lives in
`max_output_tokens`. The field is part of the signed body, like
every per-model fact.

`tok_s_ceiling` carries the entry's plausibility ceiling (#390):
the delivered tokens per second above which an answer is flagged
for review (#36, #336). The tier band is the default. An entry's
own ceiling replaces it when positive, raise or lower. A MoE with
few active parameters serves far faster than its VRAM class
suggests, and the entry's ceiling carries the honest number for
that shape. The value never falls below the tier's floor —
admission pins nodes at or above the floor, and a sub-floor
ceiling flags every job that runs above it.

One rollout consequence: a catalog that carries the field is
refused wholesale by pre-#390 daemons. The daemon decodes the
frame into structs, drops the unknown field, and the signature
check fails on the re-marshaled body. The fleet upgrades before
a version with `tok_s_ceiling` publishes. The field is part of
the signed body: raising it is a new signature and a version
bump, a loud visible edit.

The entry can also carry the challenge rung's answer key (#92):
the reference capture per probe of §9's probe file, judged within
the tolerance band its quant class pins. That field never reaches
this wire. The guildhall strips it before signing — a node holding
the answers could special-case the probes — and judges against it
on the guildhall side only. What a node sees is the probe (§9's
dispatch) and the verdict; the answer stays with the Book of
Rates.

One compatibility field, enforced at both ends:

- `tier_min` is a **performance class** (VRAM band + expected tok/s
  band), not a vendor name. An entry's `tok_s_ceiling` replaces the
  band's fast end (#390). AMD, Intel, NVIDIA, and Apple nodes are
  commensurable by measurement. (The retired `engine_build_min`
  floor — the pinned bundle's build, gating guild-built nodes —
  left with the distribution, #110: what an attached engine
  supports is the member's own fact.)

The catalog has two local side-effects on the hall itself. The
first is the founder's doorbell (#121): a hall configured with
the notify flags emails the founder one notice per queued draft
(§11's queue). The second is the member's verdict mail (#126).
The same flags carry the approve and deny outcomes to the
member's address on file. Blessed means the member's node starts
serving on its own. Denied means the mail carries the founder's
reason and the three doors. Neither is a protocol message: no
frame on this wire announces either, and a hall with the flags
unset sends nothing.

The third is the absence doorbell (#122). The hall sweeps its
registry on a timer and mails the owner of a node whose quiet
spell crossed its hold, and the founder when a cataloged model
has no serving node. A paused node keeps advertising, so pause is
presence and never mails. Neither mail is a protocol message: the
sweep is a hall-local side-effect of the capacity state the hub
already observes, and a hall with the flags unset sweeps nothing.

## 5. Jobs

### job.start — guildhall → daemon

```json
{"v": 1, "type": "job.start", "mid": "m_05H...", "job": "j_01H...",
 "model": "qwen3-14b-q4",
 "request": {
   "messages": [{"role": "user", "content": "…"}],
   "temperature": 0.7, "max_tokens": 1024, "stream": true}}
```

Sensitivity-tier routing is a phase 1 feature (#320). The frame
carries no tier: the gateway routes every request the same way.

`request` is the client's OpenAI chat-completions body (messages and
sampling parameters; `model` is resolved by the gateway to a catalog
id before dispatch). The daemon maps it onto the local engine. One
edit happens before this frame is built.
`max_completion_tokens`, OpenAI's current name for `max_tokens`, is
folded into `max_tokens` and never relayed beside it (#212): the
engine answers a body carrying both words for the one field with a
400. A plain number with the declared word absent becomes the
ceiling. A value that is not an integer is dropped. With both words
present the declared `max_tokens` stands. The client's cap reaches
the engine verbatim: the entry's `max_output_tokens` (§4) is the
published ceiling clients offer, and no layer rewrites it (#236).

If the daemon cannot take the job (race with its own capacity), it
replies `job.reject` `{"job": "j_01H...", "reason": "overloaded"}`
and the gateway reroutes that job. A node that routinely rejects is
deprioritized — routing policy, not protocol.

### Stream events — daemon → guildhall

The daemon normalizes engine output into events (it does not relay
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

`usage_report` may also carry `cached_prompt_tokens`: the number of
prompt tokens the engine served from its prefix cache. The gateway
bills these tokens at zero. The node's report still never sets the
total. The gateway counts the prompt itself. The report provides the
cached share, and the gateway applies it to that count. A report
without the field, or one carrying zero, discounts nothing.

### job.cancel — guildhall → daemon

```json
{"type": "job.cancel", "job": "j_01H..."}
```

The client went away. The daemon aborts the engine request and emits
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
  class allows are flagged for review. The credit still posts as
  earned. The member is notified (#336). This check reads the same
  stream events — no extra protocol.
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

`model.load` / `model.unload` (phase-1 dynamic placement — guildhall
→ daemon load requests), `peer` (federation provenance),
`receipt.sig`, `p2p` (phase-2 endpoint hints for direct
client↔node transport), `seed` (swarm participation). The
ignore-unknown-fields rule is the mechanism: v1 software must keep
working when these appear.

## 9. Challenges — guildhall ↔ daemon

The ladder's challenge rung (#79, #84) is behavioral: does this
engine answer like the cataloged model? The guildhall asks with a
challenge.dispatch, minted and dispatched by the spot-check
scheduler (#90). The daemon answers with a challenge.result (#91).
The guildhall
compares the capture against the catalog's reference profiles and
per-quant tolerance bands (#92), and the verdict mints the rung.
This section pins the wire between the two halves.

### challenge.dispatch — guildhall → daemon

```json
{"v": 1, "type": "challenge.dispatch", "mid": "m_23H...",
 "challenge": "ch_01H...",
 "model": "qwen3-14b-q4",
 "signature": "ed25519:...",
 "probes": [
   {"id": "p_profile", "kind": "logprob",
    "messages": [{"role": "user", "content": "Repeat after me: alpha beta gamma."}],
    "max_tokens": 24, "temperature": 0, "top_logprobs": 5},
   {"id": "p_canary", "kind": "canary",
    "messages": [{"role": "user", "content": "Say gamma."}],
    "max_tokens": 8}
 ]}
```

- `challenge`: the set's rotation identity. The guildhall accepts
  results only for the set it currently has out, so a replayed
  answer lands nowhere.
- `model`: the catalog id the probes target.
- `signature`: the guild key's signature over the set's canonical
  form — the same key and prefix as `catalog.update` (§4). The
  daemon verifies before it answers, and refuses an unsigned or
  foreign-signed set whole.
- `probes`: the fixed requests, at most 8 per set. Each carries:
  - `id`: unique within the set; the result correlates on it.
  - `kind`: `logprob` or `canary`.
  - `messages`: the OpenAI-shaped prompt, what a client would send.
  - `max_tokens`: the generation cap, at most 64.
  - `temperature`: the sampling pin, optional. Challenge sets pin 0,
    where generation is most deterministic.
  - `top_logprobs`: the alternatives per captured token, at most 5.
    Required on a `logprob` probe, absent on a `canary` probe.

The caps bound the answer: the worst allowed set answers inside one
1 MiB frame, the hub's read limit. They also bound the load: a
challenge set is a handful of short generations, not a workload.
A set past a cap is a bad set. The guildhall never signs one, and
the daemon refuses one.

### challenge.result — daemon → guildhall

One frame per dispatch, after every probe has run:

```json
{"v": 1, "type": "challenge.result", "mid": "m_24H...",
 "challenge": "ch_01H...",
 "model": "qwen3-14b-q4",
 "probes": [
   {"probe": "p_profile", "finish_reason": "stop",
    "logprobs": [
      {"token": "alpha", "logprob": -0.31,
       "top": [{"token": "Alpha", "logprob": -1.7}]},
      {"token": " beta", "logprob": -0.08}],
    "usage_report": {"prompt_tokens": 14, "output_tokens": 2}},
   {"probe": "p_canary", "finish_reason": "stop", "text": "gamma",
    "usage_report": {"prompt_tokens": 5, "output_tokens": 1}}
 ]}
```

- `logprobs`: the capture, in generation order — each token with
  its logprob and the alternatives the probe asked for. This is the
  OpenAI surface's `logprobs` field, which vLLM and llama.cpp both
  serve; a logprob probe is one whole (non-streaming) completion.
- `text`: a canary probe's completion. A logprob probe carries no
  text: the capture's tokens are the evidence.
- `error`: the probe's honest failure (the engine refused or died
  mid-probe, or its capture ran past the per-probe capture budget).
  A failed probe fails the set's verdict for that
  probe; the other probes still answer.
- `usage_report`: informational, the same shape and standing as
  §5's stream events.

The daemon runs a dispatch the way it runs a job, under the same
rules. Local-first holds: a paused or draining daemon answers
nothing, and the guildhall re-dispatches later. A set with no
verifiable signature, a bad shape, or no serving engine answers
nothing too. Silence is the refusal; the scheduler treats a set
with no result in its window as one to re-dispatch.

The scheduler dispatches the current set to every active node that
advertises the model. A set id rotates on
the guildhall's cadence, so an answer lands only while its set is
the one out. The verdict is the guildhall's alone.

The verdict rule has two halves. The structural half (#90): the
set answered whole, every probe honest. The behavioral half
(#92): a probe the catalog carries a reference for is compared
against that answer key within the tolerance band the model's
quant class pins — a canary's text, normalized (the words are the
evidence; the detokenizer's spacing is engine noise on every
class), a logprob profile positionally within the per-token and
mean deltas, the token count within the band's ratio. A probe
without a reference is judged structurally alone. A reference
without a band fails closed: an unmapped quant has no verdict to
earn. The founder sharpens the verdict by recording references;
the bands are the guild's table, generous by the tier table's
rule. A verdict stands only for the set id it answered, so a
rotation lapses every rung earned under the old id and the nodes
earn it again.

The relay routes a model above its ad's declared word only while
its node's current challenge passes (§3). The capture claims
nothing: the rung's word stays the guildhall's, and an advertised
`challenge-verified` value is refused at arrival
(§3) — the mint is the verdict's, never the frame's.

## 10. Invitations — the attestation lifecycle

Membership starts with an invitation two members sign (#117). This
section sketches the lifecycle, the rule that gates it, and the
record it leaves. The surface is the guildhall's HTTP API and the
members' CLI; the daemon wire (§1–§9) carries none of it.

### Lifecycle: draft → cosign → mint → grant

1. **Draft.** A sponsor writes the invitation: the invitee's
   display name, the mailbox the invite will go to, and a one-line
   reason the invitee and the founder both read. The row is written
   to the ledger once. No code exists.
2. **Cosign.** A distinct member signs it with their own member
   key. The cosigner is never the sponsor.
3. **Mint.** Both signatures present, the hall mints the code:
   `inv_` plus ten unambiguous characters, single-use, with a fixed
   seven-day expiry. No code exists before this point, and a row
   mints exactly once.
4. **Grant.** The invitee redeems the code at signup (#120): the
   browser page, or `guild join`'s JSON route. The hall marks it
   spent, records the minted key's fingerprint on the row, and
   answers with the member token once. Only a live code grants: an
   expired one refuses in the store. No founder approval sits in
   the way; the attestation is the founder's to read at any time.

The hall emails the invite on mint: the signup URL, the sponsor and
cosigner names, the reason, the expiry (#127). Transport is plain
SMTP with STARTTLS when the relay offers it (`--smtp-addr`,
`--smtp-from`). The hall retries a temporary refusal (4xx,
greylisting among them) on a fresh conversation inside a bounded
budget. The hall never retries a permanent refusal (5xx). When the
mail fails for good, the hall logs an error line and leaves the code
minted, single-use, and retrievable from the CLI. The sponsor
hand-delivers, and nothing is lost. Forwarding the mail changes
nothing: whoever holds the code becomes the member.

### The signup surfaces (#120)

Two doors redeem one code, and the ledger cannot tell them apart.

`GET /signup/<code>` is the page the mail links to. It renders the
attestation, the house rules, and a form: the invite-carried
address read-only, the display name (prefilled with the attested
invitee), and the agreement. `POST /signup/<code>` is the form's
target. A browser gets the joined page with the token on it; every
other client gets the mint as JSON. A refused form re-renders with
its complaint: a missing name, an unticked agreement, or a name
that is not the attested invitee (403).

`POST /invite/<code>/redeem` is the JSON route `guild join` drives
(#157). The body is one object, `{"name": ...}`; the name must be
the attested invitee. The reply carries the member and the token once
(201).

The shared refusals: a live code answers 200 and 201; an expired
code answers 410 with the fresh-invite sentence; an unknown,
unminted, or spent code answers 404 (the route that lost a write
race answers 409). A spent or refused signup mints nothing: no
member row, no key, no grant.

The grant records the minted key's fingerprint (SHA-256 hex, the
ledger's own storage form) beside the accepted stamp. The
founder reads provenance two ways: `GET /invitations` for the rows,
and `guildhall member list --ledger <path>` for one line per member
with their sponsor/cosigner word.

### The pending queue (#321)

One attestation answers its sponsor, its cosigner, and the founder.
The queue widens the read: `GET /invitations/pending` answers the
drafted rows in id order, and `guild invite pending` prints them.
Every member with a valid token reads the queue: visibility is not
eligibility. A member without the cosign tenure sees the queue and
reads the can-cosign badge for why they cannot sign.

Each entry carries the full attestation, the same wire shape the
other invitation routes answer: invitee, email, reason, sponsor,
and the drafted stamp. It also carries the id, so a member can run
`guild invite cosign <id>` without the sponsor announcing it. The
caller's own drafts appear in the list. The caller cannot cosign
them, and the cosign gate refuses at signing time.

The queue exposes the invitee's email and reason to every token
holder. This is deliberate: a member who cosigns sees the full row
anyway, and a reduced shape would push members back to asking the
sponsor for the reason.

A cosigned or minted row never appears: pending means drafted. The
cosign moves a row to signed and the mint moves it to minted, both
inside one handler call. An empty queue answers `[]`.

A fresh draft rings the cosign doorbell (#517). The hall mails
every member eligible to cosign it. Eligibility is recomputed at
draft time. Cohort members and members past the cosign share are
in, and the sponsor is out. The mail carries the id, the sponsor,
the invitee, the mailbox, the reason, and the show and cosign
commands. It is a doorbell, not a workflow. Mail off or a failed
send never fails the draft, and the queue stays the record. A
founder's self-executing draft sends nothing.

### Eligibility

Tenure is measured against ledger genesis. Genesis is migration
v1's apply time, the moment the store first opened. The stamp
survives every backup and restore, so tenure never drifts across a
restore.

The requirement is the friendlier of two thresholds:

```
required = min(pct/100 · guild_lifetime, cap)
```

Four guildhall flags set the rule, reported on the boot block:

- `--invite-since` (default 10) — the sponsor's percentage of guild
  lifetime.
- `--cosign-since` (default 50) — the cosigner's percentage.
- `--invite-max-wait` (default 90d) — the sponsor's high-water cap.
- `--cosign-max-wait` (default 180d) — the cosigner's cap. A cap of
  0 disables it, leaving the pure-percentage rule.

The cap exists because a bare percentage grows without bound. A
member joining a twenty-year-old guild at 50% would wait a decade;
the percentage governs a young guild and the cap governs an old
one. Two properties hold, and tests pin both: no member ever waits
longer than the cap, and the requirement never decreases. The
percentage can only shorten a wait, never lengthen one. Later
joiners wait weakly longer, so the seniority gradient survives,
bounded.

Sponsor and cosigner are distinct members, both in good standing at
signing time (a balance not past the fairness floor). Members see
no percentages: the tab (§12) carries two server-computed badges,
can invite and can cosign, each no with its reason.

**Elevation.** The guild may bring a member into the founding
cohort late, by assembly decision. `guildhall member elevate <name>
--reason "<decision>"` marks the member permanently and records the
decision as a visible ledger event. Elevation waives the tenure
wait only. It never waives the two-signature gate, the standing
check, or sponsor ≠ cosigner.

**Founder self-execution.** The founder is the trust root and
already mints member tokens unilaterally. An invitation the founder
drafts mints without a cosign, and the attestation records the
prerogative: sponsor = cosigner = founder. This is what unblocks a
one-member guild. The exemption belongs to the founder alone.

**Member cap.** `--max-members N` (default 0, no cap) sets the
number the founder chose: the guild stays closed at N. The boot block
reports the cap. When the hall holds N enabled members, no more
invitations are offered. New drafts are refused with a 403 carrying
the rulebook's sentence, and the founder is bound: the cap is a
capacity rule, not a trust rule.

Codes already in flight refuse at redemption, so a code minted
before the cap was hit cannot push the guild past it. A refused code
stays live for when a slot opens, or the founder lifts the cap. A
redemption for a member who already counts grows nothing, so it
passes even at a full guild.

The count is of enabled members only. A disabled member (#186) frees
a slot: the disable sweep leaves a disabled mark on the member row.
Re-admission is a fresh invitation, and the grant clears the mark.
Re-admission at a full guild is refused. Cosigning an existing draft
may proceed past the cap; the redemption backstop catches overflow.
The tab's can-invite badge carries the same refusal sentence as the
API; the can-cosign badge is untouched.

### The attestation record

The ledger holds one row per invitation. The attested fields are
immutable by trigger: invitee, email, reason, sponsor, drafted_at.
The lifecycle moves the rest:

| field | meaning |
| ----- | ------- |
| invitee | the display name the invitation carries |
| email | the mailbox the invite goes to; the sponsor attests it |
| reason | the one line the invitee and the founder both read |
| sponsor | the member who wrote the invitation |
| cosigner | the second signature; absent until it is given |
| status | drafted, signed, or minted |
| code | the capability; empty until the mint, unique when set |
| drafted_at / cosigned_at / minted_at | the lifecycle's stamps |
| expires | when the code dies (mint + seven days) |
| granted_at | when the code was redeemed; empty until then |
| token_hash | the minted token's fingerprint, written by the grant (#120); empty until then |

The two-signature gate is enforced by the store, not by
convention. The cosign update only moves a drafted row whose
sponsor is someone else. The mint update only moves a signed one. A
second code on one row is refused, and an expired code does not
grant.

### The address on file (#128)

The attested email is history, not a live setting. The member
re-points their address with `POST /account/address` (#157's member
API): the body is one object, `{"address": ...}`, and the member
token authorizes. The route carries no member field. The credential
decides whose record moves. The change lands as a member_events
row, kind `address`, detail the new mailbox, timestamped. The
syntax check is loose: one `@`, both halves present, no spaces. A
bad shape answers 400. No verification mail exists and no
uniqueness rule stands. The address says where mail goes. It never
decides who authenticates (#120's refusal to verify is untouched).

The read rule is one word: the latest address row when one stands,
else the attested mailbox of the invitation that granted the
account, else none. A re-invite can put two granted rows behind one
invitee, and the fallback then reads the latest grant. The mail
consumers of #122 and #126 will read this word once they land. A
re-point takes effect at their next send. A founder's first
recorded address heals the no-address skip. `GET /account/tab`
carries it as `address` (omitted when none), and `guild tab`
renders it (`none on file` when absent); `guild address set` drives
the route.

## 11. Model proposals — daemon → guildhall

A new member rarely runs a model the Book of Rates already carries,
and the guild cannot (and should not) force them onto the cataloged
artifacts. The facts an entry needs — container, weights path,
bytes, digest — live on the member's machine. This section carries
them over the protocol instead of through a conversation: the node
proposes its entry, the founder blesses it, the catalog flows back.
After the invite, the member and the founder exchange exactly one
artifact: the member token. Model onboarding is in-band.

### model.propose — daemon → guildhall

The daemon sends model.propose when a configured model is absent
from the accepted catalog: after every accepted hello, and again
whenever a catalog.update lands. A model with local weights is
hashed in place; a declared (appliance) model (#481) drafts from
its stated quant and context and sends no files. The frame is
member-authenticated — the guildhall accepts it only on a session
that hello'd (§1), because the queue attributes the draft to the
member the node belongs to. A daemon whose draft is already sent
does not re-send identical bytes: the guard is the daemon's own
process lifetime, so a hall that loses its queue (a restored
ledger backup) sees the draft again at the daemon's next restart,
or when what it sent changes: bytes for a measured set, the
stated quant and context for a declared one.

```json
{"v": 1, "type": "model.propose", "mid": "m_30H...",
 "model": "qwen3-32b-q4", "quant": "q4_k_m", "context": 32768,
 "params": 32, "vram_total_mb": 24576,
 "engine": "olares-router"}
```

The frame is one lane (#539): the declared facts are the whole
draft. Older daemons (pre-#539) send a measured shape — the same
frame with `container` and `files` and no `params` or
`vram_total_mb` — and the guildhall accepts it by the same rules
until the wire sub-issue removes the byte contract.

- `model`: the proposed catalog id. This id is the SKU. The
  catalog keys entries by it. Routing matches on it. /v1/models
  lists and addresses it. Encode in the id every serving setting that
  changes the product. Quant and context window belong there. Two
  members serving the same weights at different contexts then hold
  distinct ids instead of collapsing onto one entry. The id
  `qwen3-14b-q4` already carries its quant. Carry the context the
  same way.
- `container`: one of §4's formats — gguf, rad, or safetensors.
  Empty on the declared lane.
- `quant`, `context`: the member's claimed serving facts. They pass
  verbatim into the drafted entry. Lies need no trust: the runtime
  gates police them (§6's plausibility ceiling, the admission
  floor).
- `params`: the model's parameter count, the tier suggestion's
  declared fact (#536). Optional; zero is the honest unstated
  value, never negative.
- `vram_total_mb`: the serving box's VRAM in MB — the declared
  gpu's value (#481) for an appliance member, the OS probe's
  measurement for a local one. Optional; zero is the honest
  unstated value, never negative.
- `engine`: the engine family that serves the id.
- `files`: the measured set — name, sha256, and size per file,
  hashed in place, never fetched. The same manifest discipline a
  blessed entry signs: bare names, 64-hex hashes, real sizes, and
  a file count the format can hold (one container file for gguf
  and rad; the index plus its shards, or one bare
  model.safetensors, for safetensors). Empty on the declared
  lane: the model has no local artifact, and that absence is the
  appliance provenance the founder sees.

A proposal with files requires container and path together (#89's
lanes). The declared lane (#481) is the one weights-less shape:
no container, no files, the stated quant and context only. A
declared frame that carries files is refused. A blessed declared
entry carries no artifact set, so the digest floor never applies
to it: its rung is the member's declared word, and the challenge
(§9) is what lifts it. The frame carries no tier and no
price — those are guild policy, never member input, and the
approval carries them, not the proposal.

The guildhall refuses a frame past the shape above (bad_message)
and a
frame from a node with no member binding (silently: nothing to
attribute, nothing to queue). A guildhall holding no proposal
queue ignores the type by the forward-compatibility rule.

### The queue, the blessing, the honest no

The hall holds proposals in a ledger queue, one open draft per
member and model. A re-proposal (a corrected path, a re-measured
set, a changed declared fact) replaces the draft in place. The queue is untrusted input
rendered for a human decision: the signature stays founder-side,
and the approval line shows exactly what is being blessed —
member, id, container, digests, engine family; a declared draft
carries `declared: true` and no container or digest. The approval
inputs are tier and price only. The defaults derive from the
draft's measured set: the files' byte total sets the weights'
size, the context window adds a cache allowance on top, and a
high-precision quant family climbs one class. The tier is the
smallest class whose VRAM band holds the total. A declared draft
totals no bytes; its suggestion reads the allowance and the quant
family alone. The price is that
class's column in the tier table, with the out half at twice the
in half and a doubling for the high-precision families. No
technical field is founder-typed. The `--tier` and `--price`
flags stay as the override, and the founder reaches for them only
when a suggestion looks wrong. The surface is
the founder's CLI over HTTP: `guild catalog proposals`, `guild
catalog approve <member> <model>`, `guild catalog deny <member>
<model> --reason "..."` — the founder's member token on every call
(#191 moved them off the guildhall binary's own subcommands; the
hall gates them on the founding cohort, §12). The reason is
required: the honest no says why.

Approval merges the draft into the founder's catalog file as a new
version. The hall already holds `--catalog-key`: the existing watch
re-signs and republishes catalog.update (§4), and the proposing
daemon re-hashes its weights against the now-signed entry and
starts serving. No founder-machine step, and no restart on the
node. Both outcomes mail the member (§4's verdict mail, #126):
the approval at the blessed id, tier, and price, the deny with
its reason. A deny's node model stays unrouted, and the member
sees the honest state in `guild status` — the model is simply
not in the offer.

### The member delist

A member can pull their own entry back out (#473). `guild catalog
delist <model>` posts to `POST /catalog/delist` under the member
token. The hall answers "their own model" from the blessing's
provenance. The entry id the approval chose is recorded at the
decision. An entry the founder added by hand has no owner and is
refused.

The merge runs in reverse. The entry leaves the founder's catalog
file and the version bumps. The watch re-signs and republishes
catalog.update (§4), and the model's nodes drop it from the
advertisement without a restart.

The hall also sends a model.drop directive (below) to every
connected node bound to the delisting member. The node drops the
model from its engine config, so a restart does not re-propose it.
The reply counts the machines reached and the machines the member
holds. A machine that was offline is not reached. Reconnecting stops
it advertising the model, but its engine config keeps the model
until removed by hand. A config whose last model is the delisted one
keeps it rather than leave the config unbootable; that model must be
removed by hand. Re-proposal is not sticky. A node that kept the
model re-proposes the uncataloged model after a restart, and the
founder decides again.

### model.drop — guildhall → daemon

```json
{"v": 1, "type": "model.drop", "mid": "m_41H...",
 "model": "qwen3-14b-q4"}
```

The delist's second half. The catalog.update (§4) stops the node
advertising and serving the model; model.drop rewrites the engine
config so a restart does not re-propose it. The directive carries no
authority beyond the instruction: the node's own config validation
decides what it can drop, and a config whose last model is the
delisted one keeps it rather than leave the config unbootable. The
frame is a directive, not a request: the node does not answer it. A
node that cannot drop the model keeps it, and the member removes it
by hand.

The hall sends one model.drop per connected node bound to the
delisting member, and counts the machines it reached against the
machines the member holds. A node with no live session is not
reached. Its engine config keeps the model until removed by hand.
Reconnecting drops it from the advertisement through the
catalog.update.

### The collision rule

The digest is self-fulfilling for the proposing node and
disqualifying for others: any other node serving the same id must
hash the same bytes or fail hash-in-place. Id collisions surface
at approval, never as a silent production surprise. Two proposals
for one id with divergent digests is a founder-visible conflict —
the queue names it. A proposal against a cataloged id whose entry
holds no identical set for that container refuses the approval too,
whatever the difference: different bytes, or a container the entry
does not carry. The founder resolves by deny or by blessing under a
fresh namespaced id. The same id with the same bytes needs no
second blessing: the queue row resolves, the catalog stands.

The digest rule cannot see a context change. The same bytes at a
different window hash identical. A member serving those bytes under
the blessed id is never proposed. The hall never sees the
collision. The daemon catches it on the member's side instead. When
a lane's id is already cataloged, the guard compares the lane's
stated quant and context against the blessed entry's. When a stated
word differs, the journal reports the collision and both sets of
facts. The member renames the lane to a fresh namespaced id that
carries their context. The guard and the approval-time rule point
at the same resolution.

### What the blessing is not

Nothing routes without the founder's signature. Auto-blessing is
out of scope by design — the catalog gate is the trust boundary,
and it stays human. A proposal carries no authority of its own:
until the founder's approval merges, signs, and republishes, the
draft is a row in a queue and nothing else.

## 12. Member verbs — the member API (#157, #158)

The member acts over plain HTTPS on the guildhall's own mux, one
verb per act, the member token authorizing every route but the two
public capability reads. The invite-code rows mount with the
public pages (§10); the member-token rows mount with the member
routes (#157). The shape of every act is verb → Bearer
endpoint → self-scoped handler → ledger row (DESIGN's charter).
The handler reads the member from the token, never from a
parameter. The key travels in the Authorization header alone.
No member route renders HTML (#158). The CLI is the only member
act, the invite code stays the one capability mail ever carries,
and a refusal is the fixed 401 or the route's own honest status.

| verb | route | auth | act |
| ---- | ----- | ---- | --- |
| join | `POST /invite/{code}/redeem` | the code | one redemption: the member token minted for the attested invitee (201, the token shown once) |
| read the attestation | `GET /invite/{code}` | the code | who vouched for whom, until when (§10) |
| mint a node identity | `POST /nodes` | member token | the node_id and ntok_ minted and bound to the caller in one ledger transaction (#242); the reply carries the plaintext once, and the row keeps only its SHA-256 fingerprint (#244). An optional `replaces` field revokes the identity the mint supersedes in the same transaction (#245) |
| list node identities | `GET /nodes` | member token | the caller's live node identities: node id, issued stamp, and last-seen when the registry knows one, plus the quota's cap (#245) |
| revoke a node identity | `POST /nodes/{id}/revoke` | member token | one of the caller's own, by id; a stranger's node gets the same 404 sentence as an unknown id (#245) |
| read the roster | `GET /members` | member token | the guild's current members in creation order: the name and the invitation's word — sponsor and cosigner, and nothing else. The common box, the dev member, and disabled members are out. Visibility is not eligibility: every member reads it (#509) |
| re-point the address | `POST /account/address` | member token | §10's address act, recorded as a member_events row |
| mint an API key | `POST /tokens` | member token | one labeled token for one app (#133), plaintext in the reply alone |
| revoke an API key | `POST /tokens/revoke` | member token | one of the caller's own tokens, by its plaintext |
| the tab | `GET /account/tab` | member token | the balance, floor, earnings, address, invitation badges, newest entries capped at 20 (#334), proposal records, and member events in one pull |

The founder acts through the same API under the founder gate
(#191): the member `--founder` pins, or a member the assembly
elevated (§10), and nobody else. The gate answers 403 with one
fixed sentence. `guild` carries the verbs — one binary, three
scopes (serving, member, founder):

| verb | route | act |
| ---- | ----- | --- |
| read the proposal queue | `GET /catalog/proposals` | every open draft, the derived defaults spelled, the conflicts named |
| approve a proposal | `POST /catalog/proposals/approve` | §11's bless: the draft merges into the catalog file, the watch re-signs and republishes |
| deny a proposal | `POST /catalog/proposals/deny` | the draft dies with the founder's reason |
| mint for a member | `POST /members/{name}/tokens` | the founder's api-key mint for another member (#191) |
| revoke by name | `POST /members/{name}/tokens/revoke` | #186's founder half: the member from the path, the label from the body, no plaintext |

The queue verbs were phase-0's locality-gated surface; the gate
replaces the locality, so a hall exposed past localhost keeps its
queue behind the founder key. The unauthenticated posture remains
only for halls with no key store at all (the dev loop's
`--auth=false`). `guildhall` keeps the bootstrap root — `catalog
keygen`, the first member token, offline repair — and the ledger acts
that hold the privilege set from outside the API: `member elevate`
(stays local by #191's decision, because a founder-key compromise
must not reach the act that grows the founding cohort), `member
list`, and `member disable` (#186's sweep of the three stores).

A machine reads the account numbers from a node instead:
`GET /account/status` authenticates the node token (the
`Authorization: GuildNode <token>` scheme beside the `X-Guild-Node`
id) and answers the bound member's ledger numbers alone. A member
token never travels to a node, so this route and the tab stay
separate credentials on separate routes.

Every refusal is honest and fixed: a bad or missing key is the
same 401 everywhere (no oracle), a route's missing deeper store is
a 503 that names it, and the capability routes answer §10's
lifecycle statuses — 410 expired, 404 unknown or spent. Nothing
member-authenticated renders a page anywhere in the hall.

## Non-goals

No job resumption across reconnects. No node↔node messages. No
guildhall↔guildhall federation transport (peering is a separate
contract). No weights transfer inside this protocol. No per-user
state anywhere on the serving side — the token-utility boundary is a
protocol invariant, not just a design preference.
