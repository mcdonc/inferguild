# inferguild — design notes

> The [README](../README.md) is the short, human version. This document
> is the full design record: positioning, economics, architecture,
> routing, privacy, lawfulness, client integration, federation,
> roadmap, and prior art. Vocabulary (beadle, guildhall, groats, floor,
> assembly) is defined in the
> [README glossary](../README.md#glossary-guild-theme).

## What inferguild is (and is not)

inferguild is **a tool, not an institution** — loom software, not a weaving
guild. Any group that trusts each other can form a guild with it. It is
deliberately not:

- a company, a marketplace, or a network of strangers,
- a way for suppliers to earn money — groats never convert back to cash,
- an anonymity network — members are private from each other, not from
  lawful process (see [Lawfulness](#lawfulness)),
- a compute platform or code-execution host — no per-user VMs or
  containers on serving nodes; the guild sells tokens, not
  environments,
- one big central guild — the target is many small ones, optionally
  federated later.

If a guild someday wants thousands of strangers, real-money settlement,
and an operator, that's a different project (see the graveyard: Petals,
exo) — this software shouldn't block them, but it isn't built for them.

## Why

- Frontier inference is consolidating into a few providers; a guild gives
  members resilience, privacy tiers, community curation, and access that
  doesn't depend on a payment processor or one company's pricing.
- The cost basis is **electricity on sunk member capital**: ~$0.15 per
  serving hour for a 4090 → ~$0.30/M tokens raw node cost, before anyone
  donates labor or takes a margin.
- The tradable value comes from members **differing**: in *time* (idle GPU
  hours never coincide with demand hours — the babysitting-co-op
  insight: Berlin's box serves California at 2pm, California's serves
  Berlin at 2am), in *hardware* (suppliers, consumers, and prosumers are
  all load-bearing roles), in *models* (shared hot memory across
  machines), and in *place* (your GPU is at home; the guild is your
  endpoint from anywhere).
- **Local-first is a feature, not a competitor:** for plain chat, a good
  local setup wins. The guild only has to win at the edges — away from
  home, burst jobs, other models, other modalities.

## Economics (v1) — mutual credit, spend into debt

The first thing to build is the ledger, and the ledger is a mutual-credit
system, like a babysitting co-op or a time bank:

- Every account starts at **zero**.
- **Spending sends you negative.** You don't need credits to spend — you
  need the community's trust. The constraint is a per-member **floor**
  (e.g. −5 groats, set by the assembly, grown with tenure and reputation).
- **Earning pulls you back toward zero**, on requester-signed receipts
  for completed streams.
- All balances sum to ≈ 0. Every positive balance is someone's debt: no
  minting sink, no float to reserve, nothing to back.
- **Balances are giftable.** A member with credit can give some of it to
  another member. The ledger writes one entry: the giver's balance goes
  down and the receiver's goes up. The total is unchanged, and no floor
  moves. A gift passes the giver's claim on the club to the receiver. It
  does not promise the giver's own GPU. Gifts are free, and the assembly is
  the usual place to make one. Selling groats for cash is not a gift.
  That line is drawn in the [settlement notes](#debt-settlement-deferred).
- **The common box is the club's own account.** A member can gift into
  it like any other gift. At each cycle the guildhall sweeps positive
  balances into the box. A member contributes by default. Opting out is
  a public choice the assembly can see. The opt-out keeps the default a
  norm rather than a tax. The assembly sets the cycle, the sweep size, and
  any amount a member keeps. Distribution is a standing rule, not a
  vote per gift: members at their floor draw first. When the box is
  rich and nobody is at the floor, the assembly spends it on Book of Rates
  labor (seeding, audits, curation). A box that keeps growing is the
  sign that supply outruns demand. Swept groats reach members who will
  spend them, and that spending is what suppliers earn from. A member
  with cash can donate to the box once the treasury exists. See the
  [settlement notes](#debt-settlement-deferred). Phase 0:
  the founder runs the sweep by hand at assembly night, with the books open.
- **No money in or out** in v1 — groats never convert to cash. Dues are
  a per-guild option (money *into* a club is fine; cash-out never is).
  Cash settlement of tabs is [deferred](#debt-settlement-deferred).
- **Earning does not require a GPU.** The Book of Rates prices what a
  guild actually needs: seeding model-weight torrents (disk/bandwidth —
  the biggest data movement in the system), CPU-class work (moderation
  tier, embeddings, the small-model tier), and labor (catalog curation,
  replay spot-check audits, docs, onboarding).
- **Verification:** receipts signed by both parties, plus random replay
  spot-checks. No blockchain, no ZK — boring accounting plus sampling.
- **Nobody hands their GPU over:** the beadle is local-first, the
  member's own use always preempts guild work. Suppliers sell dead
  hours, never live ones.

Honest limit: this works at 20–100 people because defaulting means losing
the group. Beyond that it needs strangers' mechanisms — money both ways,
real governance, an operator — which are out of scope on purpose.

### Debt settlement (deferred)

GPU-less members who hit their floor will eventually want to pay cash to
clear their tab. That is the natural revenue model — the tithe gate, made
retroactive: run a tab, then settle it. **Deferred**: the spike needs only
spend-into-debt and receipts; settlement needs a treasury, and a treasury
changes what the guild legally is.

Design notes for when it arrives:

```
consumer   balance −5.0 (at the floor, cut off)
           pays the treasury $6.00   (5 groats × 1.2)
           balance  0.0              → headroom restored

supplier   +5.0 unchanged — groats still only buy inference

system     net groat supply +5.0     ·   treasury cash $6.00
```

- Settling extinguishes debt but not the supplier's credit, so net groat
  supply goes positive — and the cash that extinguished the debt becomes
  exactly its backing. The reserve's job is **reinsurance**: rent
  commercial capacity during a supply drought so groats stay spendable.
- **Cash goes to the treasury, never to a member.** The instant money
  routes to a supplier, this is a marketplace with extra steps. That rule
  is the guild/marketplace line.
- **Gifts keep that line. Sales break it.** A gift between members moves
  groats only, so no money reaches a member. A sale moves groats for
  cash. That is cash-out through a side door, and the ledger cannot see
  the cash. The assembly enforces this rule, not the accounting.
- **Settle at face plus a small premium**, sanity-checked against hosted
  APIs — the settlement rate is the guild's retail price; above market,
  consumers churn silently.
- **A cash donation mints box groats.** A member with cash and no GPU
  can pay the treasury, and the treasury mints groats into the common
  box. The donor's own balance does not move. The guild sells trust,
  not inference credit. Mint at the settlement rate, so cash-to-groats
  has one price. The cash backs the new groats, exactly as settlement
  backs its own. In a supply drought the treasury can rent commercial
  capacity to honor what the box hands out. A donation cannot be aimed:
  the box pays out by its standing rule. Phase 0: the founder's dues
  bucket and a hand-written mint entry at assembly night.
- **Demurrage is the treasury's spending rule:** release reserve at the
  decay rate (~3%/month) to fund the guildhall and the fallback budget.
- **Settling vs. dues:** settling clears a balance; dues raise the floor —
  a paid credit line, the guild selling the one asset it uniquely has
  (trust).
- Once cash flows regularly, the guild is an organization that takes
  money: 20 friends = a split VPS bill; 300 members = bank account, legal
  shape, and an afternoon of a lawyer. One-way scrip avoids money
  transmission, not organization-hood. Keep settlement a ledger entry and
  a treasury address, nothing more.

## Architecture sketch

```
  clients ── HTTPS, OpenAI-compatible ──┐
                                       ▼
┌────────── GUILDHALL (cheap, trusted, per-guild) ────────────┐
│ auth · node registry · model catalog · router/scheduler ·   │
│ credit ledger · telemetry                                   │
└──────▲──────────────────────────────────────▲───────────────┘
       │ outbound WebSocket/TLS               │
  ┌────┴─────┐                         ┌─────┴────┐
  │ beadle A │ ◄── phase 2: direct ───► │ beadle B │
  │ 4090 box │     QUIC + hole punch    │ 4090 box │
  └──────────┘                          └──────────┘
```

- **Nodes dial out.** The beadle connects to the guildhall over
  outbound WebSocket/TLS — no open ports, no VPN overlay, NAT-proof
  (the aisathome pattern, adopted natively; Headscale/WireGuard
  dropped). In phase 0/1 the guildhall relays token streams — the
  trusted-operator model: a known member, like whoever runs the guild's
  chat server. Token streams are small (a guild's day fits in a few
  hundred MB), so relay bandwidth is trivial. The metadata-only
  guildhall with direct client↔node QUIC is the phase-2 graduation.
  Either way the control plane is a registry, a router, and a ledger —
  it runs on a $5 VPS.
- **Node agent** ("the beadle"): a single binary that *bundles and
  supervises* its engine — llama.cpp ships inside the beadle's
  release bundle, one engine process per loaded model (see
  [Node anatomy](#node-anatomy)) — advertises capacity (GPU, backend,
  measured throughput, loaded models, queue depth), runs only
  catalog models it loaded and hash-verified itself, never executes
  unapproved code, and is local-first.
- **Router:** model → node matching with locality (hot models stay
  loaded, sessions pin to the node holding the KV cache),
  credit-weighted queueing — see [Routing](#routing).
- **Model catalog** (the "Book of Rates"): guild-approved models with
  performance-class quantization profiles (e.g. qwen3-14b-q4 for any
  16–24GB card), distributed via signed manifests (plain HTTPS first,
  swarm later) — see
  [The catalog is content-addressed](#the-catalog-is-content-addressed)
  and [Client integration](#client-integration--a-guild-is-a-provider).
- **Credits** ("groats"): the mutual-credit ledger described above —
  append-only, double-entry **SQLite** (`modernc.org/sqlite`, pure Go,
  no cgo — the static-binary property survives), per-token metering
  plus a small VRAM-reservation fee, floors instead of floats. The
  journal is the source of truth: balances replay from it, so the
  storage engine is swappable by replay if a guild ever outgrows
  SQLite (multi-process HA, metering in the thousands per second, or
  the phase gate).
- **Privacy:** no FHE/MPC at usable speeds, so prompts are visible to
  serving nodes — see the [Privacy model](#privacy-model) for the honest
  threat table and the layered answer: trust tiers, no-log/diskless
  defaults, and an optional local-classifier moderation tier.
- **Multi-node models** (70B+ via pipeline parallelism) are a phase-3
  stretch goal, not the core. The catalog defines what fits on one
  member box.

### The catalog is content-addressed

"Approved by the guild" is not a vibe — it is a **signature over
bytes**. A Book of Rates entry is a manifest: exact file hashes of
every weight shard, quant profile, performance tier, context limit,
price, and engine build floor, signed by
the guild. Catalog changes are assembly actions (phase 0: the founder
curates, the guildhall holds the key); nodes auto-update to the signed,
versioned catalog.

- **The beadle loads only what it can verify:** fetch → hash against
  the signed manifest → refuse on mismatch. No code path serves
  guild-routed traffic from an unverified local file — the same
  absence-in-the-code discipline as the no-logging rule, applied to
  model identity. Cost is trivial: hashing 20GB takes a minute, once
  per download, cached — never per request.
- **Distribution is source-agnostic:** because every piece checks
  against the signed manifest, the beadle can pull weights from
  anywhere — the HF CDN, the guildhall, or a swarm — and never trust
  the source. Phase 0 is plain HTTPS from the guildhall (20GB × 20
  members is one-time and trivial); the swarm is a phase-1 graduation.
- **The manifest is the torrent.** The guild is a swarm by
  construction — every node holding a loaded model holds the exact
  verified bytes — and the manifest is a BitTorrent v2 metainfo file
  in disguise. That prices the third idle member resource: **uplink**.
  Seeding exposes no plaintext (public artifacts, zero privacy
  surface), making it the safest earning channel for GPU-less members.
  NAT is the same problem as token transport: the guildhall introduces
  peers through their existing dial-out connections, so the phase-2
  hole-punch machinery pays twice — once for tokens, once for weight
  chunks. Honest limits: home uplinks are slow (a swarm needs depth to
  beat a CDN), and some ISPs shape torrent traffic — uTP and rate caps
  belong in the beadle defaults.
- **Attestation before routing:** capacity ads carry the verified
  manifest digest; the guildhall routes only to nodes whose loaded set
  is a subset of the signed catalog, and meters at the manifest's
  tier. Unverifiable claim → no routing, no credit.
- **Against a modified beadle** (signatures stop bad weights, not
  lying code): per-tier throughput plausibility (an 8B impersonating a
  32B is ~3× too fast — a detectable anomaly, not a physics
  violation), VRAM arithmetic cross-checks (claiming a 32B Q4 loaded
  *and* 20GB free on 24GB is self-contradiction in the same capacity
  ad), and replay spot-checks (same prompt, two nodes, temperature 0 —
  substitution diverges systematically). Caught = `sharpened`, credit
  voided.
- **Why it's load-bearing:** the model ID is the routing contract, the
  pricing contract, and part of the legal posture. Substituting an 8B
  under a 32B's name is 4× credit inflation — the cheapest cheat in
  the system, so the catalog is the counter.
- **Local-first cuts both ways:** a member's own use may run anything.
  The approval regime governs only what the guild vouches for, routes
  to, and prices — a guarantor of its catalog, not a walled garden on
  member hardware.
- **Tiers are performance classes, not vendor names.** A Book of
  Rates entry declares a VRAM band plus an expected tok/s band per
  quant ("t3: 16–24GB, ~25–40 tok/s on a 14B-q4"). The same table
  feeds throughput plausibility and admission, and it makes
  NVIDIA/AMD/Intel nodes commensurable: a Vulkan 7900 XTX simply
  self-sorts by measured groats-per-token, exactly as a slow 4090
  does. Capacity ads carry `gpu.backend` and a self-benchmarked rate,
  not nameplate assumptions.

### Beadle distribution

The guildhall serves the beadle itself: it is already the trust
anchor, already has TLS, and already holds the guild key that signs
catalog manifests — the same key signs release checksums. (GitHub
Releases becomes a mirror if the software goes public; it is never a
member dependency.) The release unit is a **signed bundle per
backend**:

| Bundle | Contains | Who gets it |
| ------ | -------- | ----------- |
| `cuda` | beadle + llama-server (CUDA) + runtime libs | NVIDIA, working driver |
| `vulkan` | beadle + llama-server (Vulkan) | **the universal default** — AMD, Intel, unknown, NVIDIA-without-CUDA |
| `rocm` | beadle + llama-server (ROCm/HIP) | AMD on Linux, ROCm detected — opt-in acceleration |
| `metal` | beadle + llama-server (Metal) | Apple (unified-memory Macs are excellent nodes) |
| `cpu` | beadle + llama-server (CPU) | the moderation/embedding tier |

The installer (`curl -fsSL https://guildhall.example/beadle.sh | sh`)
prints what it will do and asks first, then:

- **Detects hardware through the API it will actually run on.**
  `vulkaninfo --summary` is the matched probe for the Vulkan default
  (if Vulkan sees the GPU, llama.cpp Vulkan can use it);
  `nvidia-smi -L` offers the CUDA bundle; `/dev/kfd` plus `rocm-smi`
  on Linux offers the ROCm bundle; `lspci` is the always-available
  fallback enumeration.
- **Never asks the member to install a vendor SDK.** The bundle
  carries the runtime; ROCm's HIP-SDK install burden is precisely why
  Vulkan is the default.
- **Never installs or repairs a driver.** The probe reads what is
  present. The self-benchmark proves the driver works: a broken
  install fails the benchmark, and the machine serves CPU or not at
  all. Driver setup is the member's job, done on their own operating
  system before the installer runs.
- **Gates on a self-benchmark, not the nameplate**: a 50-token
  measured run decides the node's throughput class (and rejects
  too-slow cards, aisathome-style). Measured reality also feeds the
  capacity ad.
- Installs as root, into a system service. On Linux the script
  creates a dedicated system user and a system unit, then runs
  `systemctl enable --now`. Phase 0 ships this Linux path only.
  Phase 1 adds the macOS path: a system LaunchDaemon under
  `/Library/LaunchDaemons` with the same install-time elevation and
  unprivileged runtime. Root is needed once,
  at install; the running beadle never has it. Serving starts at
  boot with nobody logged in. The unit's sandboxing
  (`ProtectSystem=strict`, `ProtectHome=yes`, `NoNewPrivileges`,
  read-only except the models directory) makes the RAM-only privacy
  claims kernel-enforced facts.
- Updates by re-running the script: swaps the bundle, **keeps token,
  settings, and models**.

Vendor-specific signals, for when local-first auto-detection wants
them (phase 0 ships `beadle pause` + engine slot pressure, both
portable):

| Signal | NVIDIA | AMD | Intel | Universal |
| ------ | ------ | --- | ----- | --------- |
| GPU presence | `nvidia-smi -L` | `lspci` | `lspci` | `lspci -nn` (VGA/3D), `vulkaninfo --summary` |
| Utilization (local-first) | `nvidia-smi --query-gpu=utilization.gpu` | amdgpu sysfs: `/sys/class/drm/card*/device/gpu_busy_percent` (kernel-maintained, no ROCm needed) | `intel_gpu_top` if present | contention probe (TTFT collapse) + `beadle pause` |
| VRAM | nvidia-smi query | sysfs `mem_info_vram_total` | vulkaninfo memory heaps | llama-server slot/KV headroom — the actual admission signal |

Principle: **driver queries are for choosing the bundle; the truth is
the self-benchmark and the engine's own slot reporting.**

### Engine distribution

The engine never links into the beadle — **no cgo, ever**: the beadle
stays a single static binary (`CGO_ENABLED=0`) and llama-server stays
a supervised subprocess, which is how every working precedent does it
(Ollama, aisathome, llama-swap). Two layers, Ollama's pattern with
guild discipline:

- **Embedded fallback engine.** `go:embed` a CPU llama-server (and
  Metal, in the macOS beadle build — small, universal on Macs) inside
  the beadle binary; extracted to the engines directory at first run,
  hash-verified, then exec'd. The beadle always has an engine: the
  self-benchmark runs before backend selection, the moderation/CPU
  tier is servable, and install never strands on an edge case.
- **Backend bundles from the release channel.** `vulkan` (~20MB —
  SPIR-V is baked at build time, runtime needs only the system's
  `libvulkan` loader), `cuda12` (~1GB with libcudart/libcublas/
  libcublasLt, redistributed under NVIDIA's terms; the host needs only
  the driver), `rocm`; fetched per detected hardware and verified
  against the signed checksums. The bundle carries its own loader
  and glibc. The wrapper execs the bundle's `ld-linux` with
  `--library-path` into the bundle. The host's libc is irrelevant,
  and the only host-side loads are the driver libraries — **no
  system CUDA, ever** (issue #64).

```
/var/lib/inferguild/                 # Linux; macOS: /Library/Application Support/inferguild
  beadle                              # static Go binary, CPU/Metal engine embedded
  engines/
    cpu-b4321/bin/llama-server-run    # the wrapper the beadle execs
    cpu-b4321/bin/llama-server        # fetched from the release channel
    vulkan-b4321/bin/llama-server-run # fetched per hardware
    cuda12-b4321/bin/llama-server-run
    cuda12-b4321/lib/                 # ld-linux, libc, libcudart, libcublas, libcublasLt
  models/...
```

- **Engines are built by us, pinned.** A CI matrix at a pinned
  llama.cpp commit, per backend, producing archives + `SHA256SUMS`
  signed with the guild key. Official llama.cpp releases (now Ubuntu
  CPU + CUDA 12) are a reference, never a dependency: the guild needs
  pinned, manifested builds with Vulkan included — and the build
  number *is* `engine_build_min`.
- **Detection order, per Ollama's scar tissue:** CUDA when
  `nvidia-smi` clearly shows a supported driver, else Vulkan (if the
  loader sees a GPU), else the embedded CPU engine — with an explicit
  config override, because Vulkan discovery and CUDA precedence can
  fight (ollama #16508). Vulkan driver quality varies in the field;
  the self-benchmark gates a flaky install into `unhealthy` rather
  than routing to it.
- **Defense in depth for the hardened mode** (aisathome's pattern):
  the engine may run as its own unprivileged user, separate from the
  agent's.

### Development environment and builds

**Nix is for makers; tarballs are for members.** No volunteer machine
 ever needs Nix — artifacts stay plain, static, and checksummed, and
 Nix/devenv lives entirely on the build side.

- **devenv for the dev environment.** One declarative file: the Go
  toolchain, pre-commit hooks, and `processes` for guildhall + beadle
  + a mock engine — `devenv up` runs the entire phase-0 inner loop.
  No database service to start: the ledger is embedded SQLite, so
  there is nothing to boot. The official
  GitHub Actions integration reuses the same environment in CI, with
  binary caching built in. (devenv 2.0's `machines` is a possible
  future home for the guildhall VPS itself.)
- **Go artifacts stay boring.** With the no-cgo rule,
  cross-compiling the beadle and guildhall is plain `GOOS`/`GOARCH`
  from Linux. Phase 0: `go build` in the devenv shell plus a
  `sha256sum` + guild-key signature script; GoReleaser later, when
  releases get frequent.
- **Engines are built by Nix, pinned.** llama.cpp upstream maintains
  its own `flake.nix` (CUDA-capable) and nixpkgs' `llama-cpp` has
  `cudaSupport`; our requirement is a pinned build at *our* commit
  (`fetchFromGitHub` at a fixed rev + override), per backend
  (cpu/vulkan/cuda12; metal on a macOS runner; rocm later). The
  derivation hash anchors `engine_build_min` and the signed
  `SHA256SUMS`; cachix caches the heavy CUDA closures.
- **Honest caveats:** CUDA-in-Nix builds are large and slow on first
  run (cache them); the Metal engine needs a macOS builder; verify
  the engine matrix at the pinned rev before trusting the pipeline —
  make that the first CI job.
- **Optional gift for NixOS friends:** a flake output
  `packages.beadle` for a declarative install — convenience, never a
  requirement.

### Node anatomy

One beadle per *node*, not per model-serve — a hierarchy the protocol
already encodes:

```
one beadle                identity, token, WS connection, local-first, secrets
  └── N engine processes      one llama-server per LOADED model, 127.0.0.1
        └── M slots                concurrent sessions sharing that model
```

- The capacity ad's `models[]` array and `slots_free` mean exactly
  this: different models are different engine processes; concurrent
  sessions of the same model share one process (`--parallel` slots).
- The beadle is a singleton per box on purpose: one token and one
  `hello`, one local-first pause authority (two beadles would each
  read the other's work as foreign load), one systemd unit, one set
  of checksums.
- The local constraint is VRAM arithmetic — the same check the
  guildhall cross-examines in capacity ads: a 24GB card holds one 32B,
  or two 14Bs, or a 14B plus an 8B. The beadle keeps that arithmetic
  honest across its engine children.
- **Who decides what loads phases cleanly.** Phase 0 is static — one
  or two catalog models chosen at install. Phase 1 is dynamic: the
  guildhall's placement policy requests loads via `model.load` /
  `model.unload` (reserved fields, no version bump), or the beadle
  adapts to observed demand. The pattern is proven twice in the wild —
  llama-swap (on-demand model swapping, one hot at a time) and
  NVIDIA's Personal-AI-Router (in the prior-art list) — so the beadle
  is llama-swap plus the guild dial-out plus the metering discipline.

The beadle wraps **"a local OpenAI-compatible inference server"** —
the *class*, not the instance, so the engine stays swappable by
construction. llama.cpp is the only sensible default: every backend
exists (the vendor-neutral bundle table depends on it), it is a
single binary shaped exactly for per-process-per-model supervision,
and its GGUF-quant ecosystem matches the manifest-per-quant catalog.
vLLM is the wrong tool for volunteers (CUDA-centric, heavy,
operator-shaped); the engine abstraction leaves that door open for a
big-tier node someday. One strictness rule: **guild-routed serving
only from engines the beadle itself loaded and hash-verified** — a
member's existing Ollama or mlx-lm server can serve *them*, but its
slots join the guild only once the beadle can verify the weights
against the signed manifest. The model-ID-is-a-guarantee rule
outranks convenience.

**Engine compatibility is established at build time, not runtime.**
The signed bundle makes the beadle and its engine an atomic unit:
the pair is e2e-tested (mock-engine lane for protocol, pinned
real-engine lane for behavior — chat-template rendering, slot
reporting, reasoning, prefill) before signing, and updated together,
so engine version cannot drift from beadle version. The catalog
declares `engine_build_min` per model; the beadle refuses to load
above its build, the guildhall will not route below it — an
old-bundle node degrades to the models it can serve, never bricks.
Old engine + new quant = graceful refusal; new engine + old quant =
fine, so upgrade pressure comes only from wanting the new models.
The floor is a guild-built-node fact (#83): it is the pinned
bundle's number. Attached nodes (#79) run an engine the guild did
not build, and the floor does not apply to them. The member-side
environment (kernel/driver updates) is the one
surface the bundle cannot pin — the self-benchmark doubles as the
engine health check: a broken engine flips the node to `unhealthy`
and alerts the member instead of failing mid-job.

**Local-first, stated honestly: the outcome is universal, the trigger
speed is not.** The beadle never holds the GPU hostage. Stopping new
guild work is instant on every shape: the queue is the beadle's own.
What a pause means next depends on who owns the engine. A guild-built
beadle owns its children and stops them: VRAM frees within a grace
period, and a reload takes 30–120s once the coast clears. An attached
beadle owns nothing of the kind. Its pause is the advertisement alone:
the capacity ad flips to `paused`, and the guildhall must not route to
a paused node. The member's engine keeps running with its
memory exactly as they left it. Their own session never notices.

Noticing the member's own load is one mechanism on both shapes: the
**contention probe**. Every ~30s while serving, it sends a one-token
generation through the engine's own API surface and measures the
time-to-first-token against a learned baseline. A collapse is foreign
load. The measurement runs through the engine, not a vendor API, and
that is why it works on every card (NVIDIA, AMD, Intel, Apple). The
probe fires only when a fresh `/slots` read shows a slot free of guild
jobs. The guild's own queue can never be the slowdown it measures.
On an attached node, whatever remains is the member's side of the
machine. Recovery is probe-driven on both shapes: clean readings lift
the auto pause, and a manual `beadle pause` stays down until the
member lifts it. Driver-sourced triggers (`nvidia-smi`, amdgpu sysfs
`gpu_busy_percent`) are phase-1 accelerators where they exist, not the
mechanism. The command itself speaks to the running daemon over a
Unix-domain socket in the state dir, opening no port (the dial-out
rule, kept local). The README promises the outcome, not the trigger.

### The token-utility boundary (a design rule)

**The guild is a token utility; agency lives at the edge.** Inference is
served as a pure function — messages in, tokens out, nothing per-user
persists on the serving side. The OpenAI-compatible shape is deliberate:
it is why any node can serve anyone, and it slots inferguild into the API
leg of the existing agent ecosystem (local harnesses like Claude Code,
aider, OpenCode keep their own context and call out for tokens).

| Context                          | Where it lives                                        |
| -------------------------------- | ----------------------------------------------------- |
| Conversation                     | client-side, resent per request                       |
| Files / RAG                      | client-side — chunked and embedded via the guild's embedding tier; computation is guilded, files stay home |
| Software installs / code exec    | the member's own machine — the harness runs at the edge |
| Session KV                       | memory-resident on one pinned node — an optimization, not a workspace |

Per-user VMs or containers on serving nodes are rejected on purpose:
they break the beadle's never-execute-unapproved-code property and put
strangers' workloads on volunteer home machines; they put user files at
rest on nodes, widening the privacy hole from "the node sees your
plaintext" to "the node stores your life" (and hitting disk, which the
hardened beadle forbids); they pin state, killing the spot queue's
scatter-to-idle property; and staged context at the gateway would give
the guildhall per-user state — stateless relay of streams is one thing
(phase 0/1, see the transport note), holding member context is another
entirely.

Members who want agent workspaces enroll a **personal node** — their own
box serving their own container environment alongside inference.
Bring-your-own trust domain, zero new guild risk. A hosted-workspace tier
(sandboxed, separate AUP) would be a different product, not something
routing ever sprinkles onto member machines.

Legitimate server-side state, when it comes: prompt caching on the pinned
session node (charge less per cached token), and at most guildhall-side
object storage streamed into prompts (phase-2 optional, execution-free).

## Routing

The router stays dumb on purpose: it routes on **declared properties
only** — model, context length, max tokens, sensitivity tier, priority.
It never guesses task difficulty, because a request that looks casual
may be an interactive session where 12 tok/s feels broken.
Capability-matching lives in three other layers:

1. **Tier pricing does the matching.** The Book of Rates prices
   big-tier tokens above small-tier tokens, so a dual-5090 owner loads
   what only that rig can serve and a 3060 earns what its card can
   attract. Hardware self-sorts by groats-per-token; the router holds
   no opinion about hardware.
2. **Two queues.** *Interactive*: full rate, sticky sessions pinned to
   the fastest node with the model hot — first token and tok/s matter.
   *Background (spot)*: discounted, preemptible, low priority, runs on
   **any idle node, strong or weak**. The split is efficient, not just
   tidy: decode is bandwidth-bound and batches well, so one 5090 rig
   serving 30 concurrent streams beats 30 single-stream 3060s (weights
   resident once, bandwidth amortized across the batch) — interactive
   traffic wants to *concentrate*. A batch job is one long patient
   stream that doesn't care about 15 tok/s or being restarted later —
   background traffic wants to *scatter* into surplus, and the 3060 in
   a student's closet becomes a productive spot-market citizen.
3. **Placement policy.** A node loads the highest-tier model it can
   hold with headroom; popular small models replicate on small cards.
   This is what keeps a big rig from squatting VRAM on an 8B when it is
   the only place a 32B/70B quant fits. KV-cache headroom is the
   real-time admission signal: a 3060 serving a 14B has room for 2–3
   concurrent short sessions, the 5090 rig has dozens — another reason
   interactive traffic prefers it.

Side benefit: a ~200W small box is a genuinely efficient home for
patient work — matching delay-tolerant jobs to small cards lowers the
guild's watts-per-groat.

If "effort" ever belongs in the loop, it is client-side and advisory:
a tiny local classifier suggesting the tier for a prompt, overruleable
by the user — never the router silently downgrading anyone.

## Privacy model

The one unavoidable hole, stated plainly: **the serving node sees the
plaintext prompt and the full response.** No cryptography fixes this on
consumer hardware today — FHE runs transformers orders of magnitude too
slow, MPC requires the multi-hop choreography this design avoids, and
confidential-compute TEEs exist only on datacenter silicon, not on a
4090. Petals hit the same wall and answered with "private swarms among
people you trust" — a hint about where the real answer lives.

Who sees what, by default:

| Party                       | Sees                                                     |
| --------------------------- | -------------------------------------------------------- |
| Serving node                | full plaintext of prompt + response — *(the hole)*      |
| Guildhall (phase 0/1 relay) | plaintext while relaying — trusted-operator model        |
| Guildhall (phase 2)         | metadata only: who, when, model, counts, balances        |
| Relay (phase-2 fallback)    | ciphertext + packet sizes only                           |
| ISP / unrelated members     | nothing (TLS transport)                                  |
| Requester                   | the serving node's identity, tier, and declared policies |

Honest accounting: with the outbound-WebSocket relay, the hole is the
serving node *plus the guildhall operator* — a known, trusted member at
guild scale, like whoever runs the guild's chat server. The
metadata-only guildhall is the phase-2 graduation, not a phase-0
pretense. (The `local` sensitivity tier stays truly local either way.)

- **Privacy is a routing problem.** Requests carry a sensitivity tier:
  *local* (never leaves your machine — the gateway has a local-only
  mode), *trusted* (nodes endorsed by you or by members you endorse; at
  20–100 people, "I know Dana" *is* a trust system), *open* (anywhere
  in the guild). The guild never needs your secrets — it needs your
  casual inference.
- **The beadle is structurally hard to snoop with.** The default build
  has no content-logging code path at all — "no logs" is an absence in
  the code, not a promise in a config file. RAM-only handling,
  containerized, no outbound network beyond the guild transport,
  reproducible builds + signed binaries. Policy claims (no-log,
  diskless, single-tenant) are claims, not proofs — and the docs say so.
- **Enforcement is social, plus one test: canaries.** Real identity,
  retention = `sharpened` (expulsion), and periodic canary requests — a
  unique fake secret routed through a specific node; if the marker ever
  surfaces, the leak is identified. Symmetric transparency: nodes see
  your prompts; you always see who served you.
- **Client guard features, built early:** secret-scanning before send
  (entropy + pattern checks — people paste API keys into prompts
  constantly; the highest privacy value per line of code in the system)
  and local scrubbing for the paranoid tier (placeholder substitution,
  remapped on return).

What the build itself enforces (issue #23): the no-log claim is
tested, not merely stated. A source-discipline test fails the build
if a content-handling package names a write-capable file API. The
dialer, the engine supervisor, and the job runner are the
content-handling packages. The beadle's on-disk state stays what it
was: config, the token, engines, and models. A canary test runs a
full job with unique marker strings in the prompt and the completion.
The markers must reach the client. They must appear in no log line, on
no stderr, and in no file under the beadle's state directory. The
token rides the same assertions. The walk compares two snapshots. A
file created and deleted between them escapes it. The log capture
and the source scan carry the rest of the discipline. The engine
child launches with its own logging silenced. The beadle refuses an
engine config that points the engine at disk (`--log-file`,
`--slot-save-path` — the KV cache is prompt-derived content). The
beadle also refuses core dumps for itself: `RLIMIT_CORE` 0, plus
`PR_SET_DUMPABLE` 0 on Linux. The second matters because systemd's
core dump handler is a pipe, and the kernel does not consult
RLIMIT_CORE for pipes. The engine children inherit the rlimit, so
file-pattern cores stay blocked for them too. They do not inherit
the dumpable flag: execve resets it, and a parent cannot keep an
exec'd child non-dumpable. A crashing child on a
piped-`core_pattern` system can still reach systemd-coredump, and
closing that is the hardened install item's job (`coredump.conf`
`Storage=none`).

Beyond the beadle's code paths: swap can copy RAM to disk,
hibernation writes all of RAM to disk, and crash reporters outside
the kernel's core-dump path (macOS ReportCrash, Windows WER) write
where they please. Those are OS properties, not program behaviors.
A userland process cannot refuse them. A member
who wants them closed too encrypts swap and disables hibernation (the
hardened install item notes how). Policy claims (no-log, diskless,
single-tenant) are claims, not proofs. The caveat stays attached to
the claim.

Moderation vs. privacy: a node's local classifier gate sees the prompt,
but runs in the same trust domain that already sees everything — a human
never does, the output is a boolean, and it is never logged. It adds a
legal shield for operators, not new exposure.

### Deferred: closing the hole

If member hardware ever gains attested execution — confidential-compute
consumer cards, or one rented TEE node serving the trusted tier — the
serving-node hole starts to close for real. FHE may eventually matter
for tiny models. Written down, not pretended — same bucket as debt
settlement.

## Lawfulness

The privacy model makes the guild **private, not anonymous**: members
are protected from each other, not from lawful process. That is a
values decision, stated plainly: **the guild is not a shield against
the law and will not try to be.** Blinded identity, requester
anonymity, and untraceable credits would fail legally in most
jurisdictions, would recast the software's maintainers as facilitation
infrastructure, and would select for exactly the members who need the
shield. The honest pitch is independence from pricing and platform
power, not independence from society.

Three actors, three exposures:

- **The requester owns his request.** The guild adds nothing to his
capabilities — he could run the identical quantized model locally with
no witnesses. What the guild changes is that other people briefly see
the plaintext; the problem to solve is the bystander, not the asker.
- **The serving member is a bystander**, holding the intermediary
posture: no knowledge (the router chooses), no retention (RAM-only, no
content code path — nothing to hand over, nothing to later possess),
good-faith screening available (the moderation tier), and a lawful
interlocutor for investigators to talk to instead of him. The
sensitivity tiers double as **legal-risk tiers**: a nervous member
serves trusted-tier requests only — endorsed members whose traffic
they have vouched to tolerate.
- **The guildhall answers to a disclosure ladder:**

| Request                                  | Answer                                                       |
| ---------------------------------------- | ------------------------------------------------------------ |
| content of a member's requests           | "not retained" — streams are relayed transiently in phase 0/1, nothing stored; structurally never held once phase-2 direct transport lands |
| who made these requests, at these times  | comply, through counsel, per valid process; notify the member where permitted |
| emergencies (imminent-harm claims)       | a written policy the assembly sets *before* it is needed          |
| everything else                          | a transparency report — publish the count, even when it is zero |

A responsive, boring, lawful guild is precisely what keeps
investigations at the guildhall instead of at volunteers' doors.

**The categorical wall: CSAM.** One narrow class has no shades of gray
— CSAM above all — where transient processing is criminally
radioactive in most jurisdictions and volunteers get no philosophical
exemptions. The beadle's categorically-illegal classifier defaults
**on**: a hard-coded narrow list (not politics, not weapons, not
drugs), boolean output, refuse and never log content. A match *event*
is recorded; content is not. The reporting mechanism is *the* thing
real counsel writes. Weapons text is not in this class: lawful speech
in most jurisdictions, the requester's own affair — and the guildhall
can identify him when lawfully asked.

This is the second, independent argument for the debt-settlement
section's phase gate: ~20 friends is a shared rig with an AUP everyone
read; ~300 members needs a legal entity, a counsel-written AUP, and
the ladder as actual policy.

*Design analysis, not legal advice — US-flavored and
jurisdiction-specific; get counsel at the phase gate.*

## Client integration — a guild is a provider

The guild speaks the OpenAI-compatible API, so every existing client
works — including coding agents such as pi. The mapping is one-to-one:

| guild concept                     | client concept                                       |
| --------------------------------- | ---------------------------------------------------- |
| the guild                         | a provider entry (base URL + member token)           |
| the Book of Rates                 | the model list — `GET /v1/models`                    |
| model + quant + queue class       | the model ID (`qwen3-32b-q4`, `qwen3-14b-q4-spot`)   |
| interactive vs. spot queues       | sibling entries; spot ranked below interactive       |
| groat pricing                     | the model's cost metadata                            |

**Day one, zero client code** (pi's `models.json`; the same shape works
for any OpenAI-compatible client):

```json
{
  "providers": {
    "inferguild": {
      "baseUrl": "https://guildhall.yourguild.org/v1",
      "api": "openai-completions",
      "apiKey": "$GUILD_TOKEN",
      "models": [
        { "id": "qwen3-32b-q4", "name": "Qwen3 32B Q4",
          "contextWindow": 32768, "maxTokens": 8192,
          "cost": { "input": 0.06, "output": 0.6 } },
        { "id": "qwen3-14b-q4-spot", "name": "Qwen3 14B Q4 · spot",
          "cost": { "input": 0.02, "output": 0.2 } }
      ]
    }
  }
}
```

**The live version** is a small provider extension with `refreshModels`
polling the guildhall: the catalog republishes every time the model
picker opens. Conventions for `GET /v1/models` — the Book of Rates as
an API:

- **IDs are the routing contract** — boring on purpose: base model +
  quant, plus a `-spot` suffix for the preemptible queue class.
- **Labels leak live state** (clients that render them, e.g. pi's
  `label`): nodes hot, queue depth — `Qwen3 14B Q4 · 11 nodes hot ·
  queue 0s`.
- **Rank** places spot siblings below their interactive twins in
  pickers and search.
- **Cost is published at groat face value.** Clients that meter
  per-session cost (pi's footer) then display the running tab in real
  currency — watching your tab burn in the status line is a feature.
- Extra `x-guild-*` fields (rates, queue metadata) are ignored by
  standard clients and free for guild tooling.

What the model picker will *not* show, and where it lives instead:

| Concern                                  | Surface                              |
| ---------------------------------------- | ------------------------------------ |
| balance, floor, earnings, serving state  | `guild status` (beadle CLI or account page) |
| sensitivity tier (local/trusted/open)    | client policy, per request           |
| who served you                           | the receipts log, post hoc           |
| membership in several guilds             | several providers — a longer picker  |

### When guilds peer

Federation is nearly invisible to client config: peering happens behind
the guildhall, and `/v1/models` just changes shape. The rendering rules:

- **Merge by ID.** A model both guilds serve is one entry, deeper — the
  router gains a source policy (local first, then peer by price and
  queue), and the label tells the truth:
  `Qwen3 32B Q4 · 2 local + 9 via Northguild · queue 0s`.
- **Distinct entries only when terms differ** — a model only the peer
  has, or a different price or queue class. This is the real prize:
  **capability union, not capacity sum** — a 20-person guild gains the
  peer's long tail (their dual-5090 member's 70B) without merging,
  buying hardware, or sharing governance. Provenance lives in labels;
  IDs stay boring.
- **Provenance marks the trust boundary.** Federated capacity serves
  the *open* tier and only the open tier, unless peering carries
  cross-guild endorsement. `via Northguild · open tier` is the client
  seeing the boundary it is about to cross; local and trusted requests
  never route to federated capacity.
- **The member experience stays single-guild.** One token, one ledger,
  debited in your own groats at your own Book of Rates — the session
  footer still meters *your* tab. Behind the peering link it is
  wholesale: treasuries settle between themselves on their own schedule
  (the deferred debt-settlement design, reappearing at the guild
  boundary).
- **The list stays alive.** When the peer link drops, federated entries
  vanish — the catalog is a reachability signal, not a brochure. A
  session pinned to a federated model degrades to local capacity (or
  fails honestly) rather than hanging.
- **Direct membership overlaps cleanly.** A model reachable both ways
  appears once per provider; prefix addressing disambiguates and rank
  demotes the worse deal. Direct membership stays interesting for
  price arbitrage or trust; federation covers the casual case.

The peering itself is an assembly decision — which guilds, what trust level,
what exchange rate — and `x-guild-*` fields carry the result
(`"x-guild-peer": "northguild"`) for guild tooling. Standard clients
ignore them, exactly as designed.

## Roadmap

- **Phase 0 — the spike (weeks):** a fresh **Go** build — decided:
  the beadle's single-static-binary distribution, the cross-platform
  backend bundles, and the aisathome reference stack all point one
  way; `docs/PROTOCOL.md` remains the portability guarantee for any
  future port — **guildhall and
  beadle from the first commit, in our own
  vocabulary** — nodes run
  llama.cpp and dial out to the guildhall over WebSocket/TLS (no VPN
  overlay, no open ports), one OpenAI-compatible endpoint plus
  `GET /v1/models` (every existing client, including coding agents,
  works day one), and **the mutual-credit ledger with spend-into-debt**
  (append-only **SQLite** journal — `modernc.org/sqlite`, pure Go, no
  cgo; WAL mode, a single serialized writer, nightly `VACUUM INTO` or
  litestream). aisathome's `protocol/PROTOCOL.md` and `docs/credit.md` are
  the **reference spec, not a dependency**: lift the patterns
  (delivery-based credit, self-dealing denial, throughput plausibility
  checks, gateway-authoritative token counting, account-linking device
  flow, N−1 protocol versioning), write our own code. 5–20 friends,
  curated model list, manual trust. Kill criterion: if usage doesn't
  stick after ~3 months, archive with pride.
- **Phase 1:** beadle maturation — heartbeats, capacity ads,
   local-first preemption; router with locality, placement policy, and
   interactive/spot queues, sensitivity-tier routing, torrented signed
   weights, receipt credits, replay spot-checks, canary leak tests,
   moderation tier, client secret-scanning before send.
- **Phase 2:** direct client↔node QUIC with hole punching — the
  guildhall graduates to metadata-only + blind relay fallback, session
  pinning, popularity-based model replication, node trust scores.
- **Phase 3 (optional):** multi-node sharding for 70B+, embeddings/vision
  workloads, federation between guilds.

## Prior art to study

The three designs of the same consumer hardware:

|                    | [aisathome](https://github.com/aisathome/aisathome) | [inference.club](https://inference.club) | inferguild |
| ------------------ | ---------------------------------------------------- | ----------------------------------------- | ---------- |
| model of the world | BOINC for LLMs — charity + reputation               | a service you join                        | a co-op you *are* |
| economics          | earned credit, unspendable                          | paid service                              | mutual credit, spend-into-debt |
| who runs it        | one operator, one network                           | a company                                 | any group of friends, BYO |

- [aisathome/aisathome](https://github.com/aisathome/aisathome) — **the
  closest cousin, and the engineering spike already built**: a Go
  gateway and node agent, OpenAI-compatible, NAT traversal via
  outbound WebSocket (no VPN), queueing with preemption, and a metering
  anti-fraud regime worth studying closely — gateway-counted tokens,
  credit only for value that reached the client, **no credit for
  self-served answers** (kills the colluding-pair mint), throughput
  plausibility checks. A working anchor tenant (prove2me, Lean theorem
  proving). Apache-2.0, non-commercial. Its credit is BOINC
  cobblestones — a *thermometer* (a physics-anchored measure of work),
  not a *currency*: unspendable, no floors, no spend-into-debt. That
  difference is inferguild's thesis. Read `docs/credit.md` and
  `protocol/PROTOCOL.md` first.
- [inference.club](https://inference.club) — the commercial cousin;
  its [node agent](https://github.com/inference-club/inference-club-agent)
  is open source.
- [Credit Commons Society](https://creditcommonssociety.org/mutual-credit) —
  protocols for federated mutual credit between trusted groups: the
  prior art for the deferred inter-guild settlement.
- [Nathan Schneider: an inference cooperative for academic AI](https://nathanschneider.info/2026/06/an-inference-cooperative-for-academic-ai) —
  the closest thing to a founding document for the co-op model.
- [Trac-Systems/openmayhem](https://github.com/Trac-Systems/openmayhem) —
  decentralized inference router for consumer hardware (Rust).
- [b4rtaz/distributed-llama](https://github.com/b4rtaz/distributed-llama),
  [evilsocket/cake](https://github.com/evilsocket/cake),
  [llm-d](https://github.com/llm-d/llm-d) — engines and sharding to
  wrap, not write.
- [bigscience-workshop/petals](https://github.com/bigscience-workshop/petals) —
  dormant; the cautionary tale (charity supply, chained-stranger
  reliability). Read its wiki on privacy failure modes.
- Lineage: time banks and babysitting co-ops (the monetary design),
  BOINC, Folding@home, Tailscale/Headscale, llama-swap,
  [NVIDIA/Personal-AI-Router](https://github.com/NVIDIA/Personal-AI-Router).

*Empty-lane note: GitHub searches for the concept itself — "gpu
friends sharing", "mutual credit compute", "compute time bank" —
return zero repositories. The engineering exists; the economics and
the guild-in-a-box packaging do not. That is the project.*
