# infershare

A members' **guild** for shared LLM inference: members pool consumer GPUs
(a Linux box with a 4090, a Mac with unified memory, ...) and spend earned
credits to run open models through one OpenAI-compatible API.

> **Status:** pre-phase-0. Design notes only; no code yet.
>
> **Name:** "Infershare" is the provisional working name, chosen for instant
> legibility. Distinctive launch-name candidates held in reserve: *Needfire*,
> *Longhall*, *Guildmoot*. Internal component names follow a guild theme —
> see [Glossary](#glossary-guild-theme).

## Why

- Frontier inference is consolidating into a few providers; pricing and
  access are out of members' control.
- A guild of member-supplied hardware gives resilience, privacy tiers,
  community curation, and access that doesn't depend on a payment processor
  or any one company's pricing decisions.
- Honest economics: a donated 4090-hour is worth roughly $0.30–0.50 against
  hosted APIs. The durable value is independence and community, not cheapness
  alone.

## Architecture sketch

```
┌────────── CONTROL PLANE (cheap, trusted, central) ──────────┐
│ auth · node registry · model catalog · router/scheduler ·   │
│ credit ledger · telemetry                                   │
└──────▲──────────────────────────────────────▲───────────────┘
       │ heartbeats, capacity ads, receipts   │
  ┌────┴─────┐                         ┌─────┴────┐
  │ node A   │ ◄── P2P QUIC / ────────► │ node B   │
  │ 4090 box │     WireGuard            │ 4090 box │
  └──────────┘  tokens, not weights     └──────────┘
```

- **Only metadata flows through the cloud; prompts and tokens flow
  peer-to-peer.** The control plane is a registry and a ledger — it can run
  on a $5 VPS.
- **Node agent** ("the beadle"): single static binary (Go), wraps
  llama.cpp / vLLM / ollama behind a local OpenAI-compatible endpoint,
  advertises capacity (GPU, free VRAM, loaded models, queue depth), and is
  **local-first** — the member's own GPU use always preempts guild work.
- **Router:** model → node matching with locality (hot models stay loaded,
  sessions pin to the node holding the KV cache), credit-weighted queueing.
- **Model catalog** (the "Book of Rates"): guild-approved models with
  per-GPU-tier quantization profiles (e.g. qwen-14b-q4 for any 4090-class
  card); weights distributed BitTorrent-style with signed manifests.
- **Credits** ("groats"): append-only double-entry ledger in Postgres with
  periodically published Merkle roots for auditability. Per-token metering
  plus a small VRAM-reservation fee. Earnings are receipt-based (requester
  and node both sign each completed stream). Verification by random replay
  spot-checks — no blockchain, no ZK, boring accounting plus sampling.
- **Privacy:** no FHE/MPC at usable speeds, so prompts are visible to
  serving nodes. Tiered trust, no-log/diskless node options, and an optional
  local-classifier moderation tier for nodes that require it.
- **Multi-node models** (70B+ via pipeline parallelism) are a phase-3
  stretch goal, not the core. The catalog defines what fits on one member
  box, and there is a rapidly improving selection of 7B–34B models that fit.

## Roadmap

- **Phase 0 (weeks):** Headscale overlay + llama.cpp on member boxes + a
  tiny Go gateway exposing one OpenAI-compatible endpoint + a Postgres
  credit table + a Discord. ~20 people, curated model list, manual trust.
  Question to answer: do members actually donate and consume?
- **Phase 1:** beadle agent binary, heartbeats, router with locality and
  queue priorities, torrented signed weights, receipt credits, replay
  spot-checks, moderation tier.
- **Phase 2:** direct P2P QUIC with hole punching + relay fallback, session
  pinning, popularity-based model replication, node trust scores.
- **Phase 3 (optional):** multi-node sharding for 70B+, embeddings/vision
  workloads, burst-to-commercial-API fallback routing when guild capacity
  is dry.

## Prior art to study

- [inference.club](https://inference.club) — distributed inference on
  consumer hardware, one OpenAI-compatible API; started from three RTX
  desktops in a bedroom. Closest cousin.
- [Inferoute](https://www.inferoute.com) — independent GPU machines → one
  API; a small client sits beside the engine you already run.
- [inference.exchange](https://inference.exchange) — marketplace routing by
  price, quantization, and trust.
- [Fasten Share](https://www.fastenshare.com) — local model operators ↔
  consumers with metering and credit settlement.
- Lineage: Petals, exo, BOINC, Folding@home, Tailscale/Headscale.

## Glossary (guild theme)

| Term           | Meaning                              |
| -------------- | ------------------------------------ |
| beadle         | the node agent binary                |
| guildhall      | the control plane                    |
| groats         | credit units                         |
| Book of Rates  | the model catalog                    |
| sharpened      | a cheating node (doctored goods)     |
| moot           | a members' assembly / governance vote |
| needfire       | the founding story (see README lore) |

## License

TBD.
