# The Book of Rates — the production catalog

`catalog.json` is the founder-curated catalog the deployed guildhall
holds. The guildhall loads it at boot (`-catalog`), signs it with the
guild key (`-catalog-key`), and publishes it to nodes as
`catalog.update` (PROTOCOL §4). An edit to the file reaches connected
nodes without a guildhall restart: the service watches the file and
re-signs on change.

## The entries

| id | model | weights | tier | why |
|---|---|---|---|---|
| `qwen3-4b-q4` | Qwen3-4B-Instruct-2507 | Q4_K_M, 2.3 GiB | t1 | CPU-viable — any member machine serves it |
| `llama3.1-8b-q4` | Llama 3.1 8B Instruct | Q4_K_M, 4.6 GiB | t2 | the workhorse; ~30–40 tok/s on a t2 GPU |
| `qwen2.5-14b-q4` | Qwen2.5 14B Instruct | IQ4_XS, 7.6 GiB | t2 | the tier's edge; ~15–20 tok/s on a t2 GPU |

All three are straight instruct models. No thinking models: the
gateway meters every token, and invisible `<think>` output would bill
members for tokens they never see. Licenses: Apache-2.0 (the Qwen
pair), the Llama community license (the Meta model).

There is no t3-or-above entry on purpose. The guild's serving
hardware is one RTX 3060 12GB (t2). A tier no node can serve would be
a model `/v1/models` advertises and nobody can answer.

## Hashes and sizes

The `sha256` and `bytes` values come from the source repos' LFS
metadata, which stores the sha256 of the exact object bytes. The
first real download re-proves them: the beadle hashes every weight
against the manifest before load (#43) and refuses a mismatch. Single
file per model; no shards.

## Sources

- `unsloth/Qwen3-4B-Instruct-2507-GGUF` — Qwen published no official
  GGUF repo for this model (only FP8), so the well-known unsloth
  mirror stands in.
- `bartowski/Meta-Llama-3.1-8B-Instruct-GGUF`,
  `bartowski/Qwen2.5-14B-Instruct-GGUF` — the standard quant mirrors.

The urls are external mirrors, per the phase-0 rule that the
guildhall serves no weights. A dead url is a dead model: before
blessing a new entry, fetch it once and hash it.

## Prices and bands

Prices are the founder's moot (DESIGN: catalog changes are moot
actions): integer groats per 1,000 tokens, the out half at twice the
in half. `engine_build_min` is the pin's build number
(`engines/version.json`); a model never floors below it.

Tier floors follow #61's shape. The bands themselves stay the tier
table's generous defaults until the serving machine's self-benchmark
has measured real tok/s on the pilot hardware — the benchmark and the
plausibility ceiling (#36) must agree, so the pilot's first HITL pass
is what confirms these entries, and a measured band that disagrees
with the table is a catalog edit, not a code change.

## Deploying

```
guildhall catalog keygen --out keys/catalog.pem   # once; 0600
guildhall -catalog deploy/catalog.json -catalog-key keys/catalog.pem ...
```

`dev/catalog.json` stays the test fixture; the mock model and these
three never share a file.
