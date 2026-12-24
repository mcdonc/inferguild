# inferguild — design notes

> The [README](../README.md) is the short, human version. This document
> is the full design record: positioning, economics, architecture,
> routing, privacy, lawfulness, client integration, federation,
> roadmap, and prior art. Vocabulary (daemon, guildhall, groats, floor,
> assembly) is defined in the
> [README glossary](../README.md#glossary).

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
  minting sink, no float to reserve, nothing to back. The founding mint
  below is the one stated exception.
- **Balances are giftable.** A member with credit can give some of it to
  another member. The ledger writes one entry: the giver's balance goes
  down and the receiver's goes up. The total is unchanged, and no floor
  moves. A gift passes the giver's claim on the club to the receiver. It
  does not promise the giver's own GPU. Gifts are free, and the assembly is
  the usual place to make one. Selling groats for cash is not a gift.
  That line is drawn in the [settlement notes](#debt-settlement-deferred).
- **The common box is the club's own account.** A member can gift into
  it like any other gift. The guildhall sweeps positive balances into
  the box on an interval: daily by default. The assembly sets the
  interval, the slice, and the keep-back, the balance a member holds
  exempt from sweeping. The guildhall executes. Each sweep gives up a
  slice of the surplus above the keep-back. Each interval is swept
  once: the sweep is idempotent across restarts, deduped by interval. Each
  sweep writes one journal entry per member and appends to the public
  sweep log. The books stay open, every day. A member contributes by
  default. Opting out is an assembly decision, recorded per member.
  The exemptions are public: the sweep log names them, and the
  assembly's review asks who was exempted. The opt-out keeps the
  default a norm rather than a tax. The assembly's monthly job is review: last
  month's sweeps, the totals, who was exempted, the box's depth
  trajectory. Anomalies get discussed. The slice gets adjusted for
  the next month. Distribution is a standing rule, not a
  vote per gift: members at their floor draw first. When a member at
  the floor asks to spend, the floor gate automatically draws the
  shortfall from the box instead of refusing: the box is debited, the
  member credited, in one journal entry. A member draws only up to a
  cap the assembly grants. The cap resets on the sweep interval. It
  bounds what a compromised key or a runaway client can take. The
  first refusal of a member's cycle is recorded as a member event.
  Later refusals in that cycle fold into the same record, so the
  events table does not grow at request rate. Opting a member out of
  draws is an assembly decision, like the sweep opt-out. When the box
  is rich and
  nobody is at the floor, the assembly spends it on Book of Rates
  labor (audits, curation). A box that keeps growing is the
  sign that supply outruns demand. Swept groats reach members who will
  spend them, and that spending is what suppliers earn from. A member
  with cash can donate to the box once the treasury exists. See the
  [settlement notes](#debt-settlement-deferred). Phase 0: the
  guildhall runs the sweep, and the founder replays a day by hand
  with the books open.
- **A founding mint seeds the box at launch.** On the first day, the
  guild mints a set of groats into the common box. No member earned
  them. The assembly invents them as seed capital. A new member who
  reaches their floor then has somewhere to draw, before any swept
  surplus exists. This is the one stated exception to the zero-sum rule
  above. The minted groats carry no cash backing. The community's trust
  backs them. The deferred donation mint in the
  [settlement notes](#debt-settlement-deferred) is cash-backed. This
  mint is not. The assembly sets the amount, and the mint is one
  recorded journal entry. Keep the seed modest. It caps the guild's
  total unearned spending until the gift economy circulates on its own.
  Over-seed and groats lose their meaning: everyone sits positive, and
  nobody needs to serve. Distribution needs no new rule: the box pays
  out floor-first by its standing rule. Phase 0: a hand-written mint
  entry at assembly night.
- **No money in or out** in v1 — groats never convert to cash. Dues are
  a per-guild option (money *into* a club is fine; cash-out never is).
  Cash settlement of tabs is [deferred](#debt-settlement-deferred).
- **Earning does not require a GPU.** The Book of Rates prices what a
  guild actually needs: CPU-class work (moderation tier, embeddings,
  the small-model tier), and labor (catalog curation, replay
  spot-check audits, docs, onboarding). (Weight seeding — the
  distribution era's GPU-less earning channel — retired with #110:
  the guild moves no weights.)
- **Status comes from releasing, not from keeping.** One leaderboard
  ranks the guild on **groats released**: everything that left a
  member's balance for the guild without buying inference. Sweeps,
  gifts into the common box, and gifts to other members are one
  circulation figure. Swept groats count. Membership is passive by
  design, and the honored virtue is letting surplus circulate by
  default. Counting only active gifts would reward performative
  gifting. Counting sweeps makes the quiet month the honored thing,
  and an assembly-night handout cannot outshine it. Gifts in cancel
  gifts out, so round-trip gifting between two members nets to zero.
  The window is rolling, ninety days. Status is re-earned, and an
  all-time board would be a tenure list. A guild of ten or fewer
  lists its whole membership, the weak places included, and the cut
  arrives as members join: the overtaken fall past it. The board
  shows the top ten places in ranking order, and the members beyond
  the cut are counted, not listed. Voided entries count nowhere. A
  reliability side column (#270) stands beside the circulation
  figure. It measures the capacity ad as a commitment. It reports,
  per member, how much of the advertised time was really on offer.
  It also reports how much of the finished work the member's own
  session ends cut. Both cover a rolling thirty days, summed across
  the member's nodes. The measure is the overclaim, not the
  take-back. The column is display only. The daemon behaves the same
  either way. The board is the members' read: the
  route answers the member token, not the public internet. Phase 0:
  the guildhall serves `GET /leaderboard` behind the member-token
  gate, and the `guildhall leaderboard` verb reads the ledger file
  for the operator.
- **Verification:** receipts signed by both parties, plus random replay
  spot-checks. No blockchain, no ZK — boring accounting plus sampling.
- **Nobody hands their GPU over:** the daemon is local-first, the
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
  │ node A │ ◄── phase 2: direct ───► │ node B │
  │ 4090 box │     QUIC + hole punch    │ 4090 box │
  └──────────┘                          └──────────┘
```

- **Nodes connect out.** The daemon connects to the guildhall over
  outbound WebSocket/TLS — no open ports, no VPN overlay, NAT-proof
  (the aisathome pattern, adopted natively; Headscale/WireGuard
  dropped). In phase 0/1 the guildhall relays token streams — the
  trusted-operator model: a known member, like whoever runs the guild's
  chat server. Token streams are small (a guild's day fits in a few
  hundred MB), so relay bandwidth is trivial. The metadata-only
  guildhall with direct client↔node QUIC is the phase-2 graduation.
  Either way the control plane is a registry, a router, and a ledger —
  it runs on a $5 VPS.
- **Node agent** ("the daemon"): a single binary that *meters* the
  member's own engine — attach-only (#110): it never ships or spawns
  one (see [Node anatomy](#node-anatomy)) — advertises capacity (GPU,
  backend, measured throughput, served model ids, queue depth), runs
  only catalog models at an assurance rung the member earned
  (declared, or hash-verified over a declared container, #89), and
  is local-first.
- **Router:** model → node matching with locality (hot models stay
  loaded, sessions pin to the node holding the KV cache),
  credit-weighted queueing — see [Routing](#routing).
- **Model catalog** (the "Book of Rates"): guild-approved models with
  performance-class quantization profiles (e.g. qwen3-14b-q4 for any
  16–24GB card), published as signed container manifests (#89) — see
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
bytes**. A Book of Rates entry is a set of manifests: exact file
hashes of every container the guild stands behind for the model
(gguf, rad, safetensors — #89), the quant profile, performance
tier, context limit, and price, signed by the guild. Catalog
changes are assembly actions (phase 0: the founder curates, the
guildhall holds the key); nodes auto-update to the signed,
versioned catalog.

Attach-only (#110) reshaped what the bytes are for. The guild does
not fetch, move, or store weights — the member's engine already
holds them. What the signature buys is verification **in place**:

- **The container lane (#89) is the byte guarantee.** A member
  declares which signed container their engine loads and the
  directory it lies in; the daemon hashes every file the set names
  where it lies — never fetched, because fetched bytes would vouch
  for weights the engine never loaded. The ad then claims
  hash-verified with the set's manifest digest. Cost is trivial:
  hashing tens of GB takes a minute, once per container, cached —
  never per request. The cache persists in the state dir, so a
  restart re-hashes only files that changed.
- **The word check polices what the bytes cannot (#147).** The
  founder blesses an entry with serving facts, and the daemon
  holds the signed entry: a config whose quant or context
  contradicts the entry refuses the model, the journal naming both
  words. Context is exact match at every rung — the bytes pin the
  weights, not the window the engine serves them through, and the
  entry's number is the routing contract the relay's token bands
  derive from. Quant is checked only where bytes cannot arbitrate
  (the declared rung, kept in the protocol for future shapes):
  verified weights serve against a stale entry quant word, and the
  entry is the founder's to correct. An id attached by name alone
  is refused at config load — the declared rung is not produced at
  launch.
- **Attestation before routing (#44):** capacity ads carry the
  digest of the exact hashed set; the guildhall recomputes the
  digest from the signed entry and routes only when they match —
  and only to models the catalog lists at all (#79's intersection
  rule, now enforced at pickNode). Unverifiable claim → no routing,
  no credit.
- **The entry's own floor (#118):** a catalog entry can carry an
  `assurance_min` rung, and a slot routes only when its minted rung
  reaches it. A founder who sets every entry to `hash-verified`
  keeps a weights-less engine out of the surface, whatever it
  advertises. A proxy fronting a commercial subscription holds no
  cataloged artifact. No daemon can hash one in place. The
  refusal is structural, not personal: it does not depend on the
  founder's vigilance. Weakening an entry's requirement is a new
  signature and a version bump, a loud visible edit.
- **Against a modified daemon** (signatures stop bad weights, not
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
- **The bless derives the band from the bytes (#150).** The founder's
  recurring act is the bless, not a hand edit of the Book of Rates,
  so the suggestion does the thinking. It sums the draft's measured
  file sizes, adds a cache allowance for the context window, and
  takes the smallest tier class whose VRAM band holds the total. A
  high-precision quant family climbs one class. The tier table
  carries each class's price column, so the suggestion reads the
  same table the plausibility check does. The founder keeps the
  override. The tier and price flags correct a suggestion that
  looks wrong, and that is the only time the founder thinks about
  tiers at all.

### Guild distribution

The guildhall serves the guild binary itself: it is already the trust
anchor and already has TLS. The served set carries checksums, and the
hall's own boot check proves them coherent (#168). (GitHub Releases
becomes a mirror if the software goes public; it is never a member
dependency.) Attach-only (#110): the release unit is a
**guild bundle per platform** — linux/amd64, linux/arm64,
darwin/arm64 — and nothing else. There is no darwin/amd64. Intel
Macs get no serving mode. The engine matrix agrees: the flake builds
for aarch64-darwin only. There is no engine bundle to choose,
download, or trust: the daemon meters an engine the member runs.

One binary, two scopes (#157): the member verbs (`guild join`,
`guild attach`, `guild address`, `guild issue`, `guild revoke`,
`guild tab`) and the serving daemon (`guild serve`) are the same
download. A member who
only uses AI installs nothing and has no way to act; a member who
serves runs the same command as the daemon. The member token never
travels to a node: it authenticates the member verbs against the
hall's Bearer API, typed or piped per act — never argv, never a
store. The serving daemon holds only its node identity.

`guild attach` (#242) is the install — the guild binary the member
fetches from the release set runs it, and the curl|sh script it
replaced served the same binary again. It:

- **Fetches the set**: the channel's boot check proves the hall's
  copy against its SHA256SUMS before it serves a byte. The
  member-side check guild.sh performed died with the script; the
  recipe's fetch step tells the member to verify the download
  against the same sums by hand.
- **Demands an engine.** `--engine-url` points the daemon at an
  OpenAI-compatible server the member runs (llama-server, vLLM,
  Radiance, Ollama, oMLX, llama-swap). Attach-only (#110): there is
  nothing to attach without it, by design — the engine is the
  member's. Each `--model` carries its full intake (#147): the
  container and its directory, plus the quant and context the
  member claims. A model with no container is refused at attach,
  because the daemon refuses it at boot.
- **Mints the identity, not a ceremony.** The member token
  authenticates one POST /nodes. The reply's node identity lands
  in the state dir (0600). The ledger's row holds the token's
  SHA-256 fingerprint, not the plaintext (#244). No code, no poll,
  no approval step — the device flow's waiting phase existed to
  ask a human who was already at the keyboard.
- **Gates on a self-benchmark, not the nameplate**: a 50-token
  measured run decides the node's throughput class (and rejects
  too-slow cards, aisathome-style). Measured reality also feeds the
  capacity ad.
- Runs as the operator's own account, the one that ran the
  attach. That account owns the state dir. Nothing needs sudo, and
  the daemon forces no mode onto the dir (#248). Attach then hands
  the daemon to the operator's platform: the NixOS module's
  hardened unit, or the member's own systemd/launchd service. The
  Linux module's sandboxing (`ProtectSystem=strict`,
  `NoNewPrivileges`, read-only except the state directory) makes
  the RAM-only privacy claims kernel-enforced facts. The running
  daemon never has root.
- Updates by re-running: an existing config's models are kept
  (**token, settings, and engine facts**), and `--adopt` re-uses a
  standing identity.

The NixOS module (#76) writes the same shape declaratively: the
dedicated user, the hardened unit, and the attach config rendered
into the store — no engine derivation in the closure at all.

Local-first signals, for the auto pause and beyond (phase 0 ships
`guild pause` + engine slot pressure, both portable):

| Signal | NVIDIA | AMD | Intel | Universal |
| ------ | ------ | --- | ----- | --------- |
| GPU presence | `nvidia-smi -L` | `lspci` | `lspci` | `lspci -nn` (VGA/3D) |
| Utilization (local-first) | `nvidia-smi --query-gpu=utilization.gpu` | amdgpu sysfs: `/sys/class/drm/card*/device/gpu_busy_percent` (kernel-maintained, no ROCm needed) | `intel_gpu_top` if present | contention probe (TTFT collapse) + `guild pause` |
| VRAM | nvidia-smi query | sysfs `mem_info_vram_total` | vulkaninfo memory heaps | llama-server slot/KV headroom — the actual admission signal |

Principle: **driver queries are for local-first signals; the truth is
the self-benchmark and the engine's own slot reporting.**

### Engine distribution

There is none (#110). The engine never links into the daemon —
**no cgo, ever**: the daemon stays a single static binary
(`CGO_ENABLED=0`) — and it never ships or spawns one. The member
runs the engine; the daemon attaches to it, probes it, benchmarks
it, meters the guild's work against it, and pauses when the member
needs the machine. The guild's word is about models, prices, and
assurance rungs — never about engine bytes. What the guild stands
behind is the assurance ladder (#84): the container hash (#89)
raises a member's own rung by hashing their declared weights in
place, and the challenge (#9) tests whatever the engine actually
does.

```
/usr/local/bin/guild                 # the member command (one binary, #157)
~/.local/state/inferguild/           # Linux (the member's XDG state dir, #248); macOS: ~/Library/Application Support/inferguild
  engine.json                        # the attach config: identity, url, models
  tokens.json, models/...
```

The retired shape — a pinned llama.cpp matrix, per-backend bundles
carrying their own loader and glibc, `engine_build_min` flooring
guild-built nodes — lives in the issues (#19, #64, #83, #110) and
the git history. The one distribution-era artifact with a future is
the behavior lane (`guild/e2elane`): the engine contract's checks
run against a locally-run llama-server wherever a maker wants to
test one.

### Configuring the hall

The guildhall reads its settings from one YAML file. Point `--config`
at the file and the hall boots from it. The file is the portable
surface. The NixOS module renders it. Another host writes it by hand
or renders it with its own config management.

The shape is flat. Each line is one setting: a key, a colon, and one
scalar value. The keys are the flag names that `guildhall --help`
lists. The file's vocabulary is the command line's.

```yaml
addr: 127.0.0.1:8093
ledger: /var/lib/guildhall/ledger.db
auth: false
rate: 1
max-tokens: 2048
backup-interval: 24h
```

A value is a string, an integer, a float, a duration, or a bool.
Write a duration the way the command line takes it, like `24h` or
`30m`. A bool is `true` or `false`. `yes`, `no`, `on`, and `off` do
not parse. Quote a value that could be misread, such as a number you
mean as a string. The hall refuses a value it cannot parse. The
error reports the offending key, not just a line number.

One precedence rule. An explicitly set flag wins over the file. The
file wins over the default. With `--config` unset, the hall boots on
flags alone, so the dev loop is unchanged.

The file carries paths, never secret material. Every credential
lives in the ledger the `ledger` key names (#232); the seed flags
name old store files, read once at boot. A world-readable config is
fine because it holds no secrets.

### Development environment and builds

**Nix is for makers; tarballs are for members.** No volunteer machine
 ever needs Nix — artifacts stay plain, static, and checksummed, and
 Nix/devenv lives entirely on the build side.

- **devenv for the dev environment.** One declarative file: the Go
  toolchain, pre-commit hooks, and `processes` for guildhall + daemon
  + a mock engine — `devenv up` runs the entire phase-0 inner loop.
  No database service to start: the ledger is embedded SQLite, so
  there is nothing to boot. The official
  GitHub Actions integration reuses the same environment in CI, with
  binary caching built in. (devenv 2.0's `machines` is a possible
  future home for the guildhall VPS itself.)
- **Go artifacts stay boring.** With the no-cgo rule,
  cross-compiling the daemon and guildhall is plain `GOOS`/`GOARCH`
  from Linux. Phase 0: `go build` in the devenv shell plus a
  checksum index; GoReleaser later, when releases get frequent.
- **Engines are not built, pinned, or shipped** (#110): the guild
  distributes serving nodes; the member's engine is theirs. (The retired
  plan — a pinned llama.cpp matrix in Nix, per-backend archives,
  cachix-cached CUDA closures — lives in the git history.)
- **Optional gift for NixOS friends:** a flake output
  `packages.guild` for a declarative install — convenience, never a
  requirement.

### Node anatomy

One daemon per *node*, not per model-serve — a hierarchy the protocol
already encodes. Attach-only (#110): the engine processes are the
member's; the daemon owns none of them.

```
one daemon                identity, token, WS connection, local-first, secrets
  └── the member's engines    one or more OpenAI-compatible servers, already running
        └── M slots            the engine's own concurrent-session headroom
```

- The capacity ad's `models[]` array and `slots_free` mean exactly
  this: every id the map (#81) names resolves to an engine URL, and
  its slots are that engine's own (#82) — the `/slots` answer when
  the engine speaks it, the configured `parallel` when it does not.
- The daemon is a singleton per box on purpose: one token and one
  `hello`, one local-first pause authority (two serving nodes would each
  read the other's work as foreign load), one systemd unit, one set
  of checksums.
- The local constraint is VRAM arithmetic — the same check the
  guildhall cross-examines in capacity ads: a 24GB card holds one
  32B, or two 14Bs, or a 14B plus an 8B. Choosing what stays loaded
  is the member's and their engine's (llama-swap and friends are
  the on-demand layer); the daemon meters whatever the engine
  serves and keeps the arithmetic honest in the ad.
- **Who decides what loads phases cleanly.** Phase 0 is static —
  the map's ids, chosen at install. Phase 1 is dynamic: the
  member's engine gains ids (llama-swap's fleet, a vLLM reload) and
  the config's map grows by edit; the guildhall's placement policy
  requests loads via `model.load` / `model.unload` (reserved
  fields, no version bump) against whatever the member's engines
  can hold.

The daemon wraps **"a local OpenAI-compatible inference server"** —
the *class*, not the instance, so the engine stays swappable by
construction. Attach-only (#110): every daemon meters an engine the
member runs, and the engine abstraction is the whole design — there
is no spawn path to prefer llama.cpp with. The member picks the
engine that fits their card and their patience: llama-server,
vLLM, Radiance, Ollama, oMLX, llama-swap. The catalog lists model
ids, not engines; the member declares which of their engine's ids
the guild may route.

One strictness rule survives, reshaped: **guild-routed serving runs
at the rung the member honestly earned.** The assurance ladder
(#84) is the trust model: declared is the catalog's word and the
member's; hash-verified (#89) is the byte guarantee the daemon
earns by hashing the member's declared container in place; and
challenge-verified (#9) is the guildhall's own behavioral verdict.
The model-ID-is-a-guarantee rule outranks convenience — what
changed is where the guarantee comes from.

**Engine compatibility is the member's fact, not the guild's.** The
guild pins no engine and floors no build (#110): what an engine
supports is what the member runs, and the self-benchmark doubles as
the engine health check — a broken engine flips the node to
`unhealthy` and alerts the member instead of failing mid-job.

**Local-first, stated honestly: the outcome is universal, the trigger
speed is not.** The daemon never holds the GPU hostage. Stopping new
guild work is instant on every shape: the queue is the daemon's own.
The engine is the member's, so a pause is the advertisement alone:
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
the auto pause, and a manual `guild pause` stays down until the
member lifts it. A reclaimed node does not re-advertise at once. It
waits out a cooldown of idleness (#268). Every take-back of the GPU
then costs a cooldown's worth of advertising. Advertised capacity
converges to capacity that is actually on offer.
Driver-sourced triggers (`nvidia-smi`, amdgpu sysfs
`gpu_busy_percent`) are phase-1 accelerators where they exist, not the
mechanism. The command itself speaks to the running daemon over a
Unix-domain socket in the state dir, opening no port (the connect-out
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
they break the daemon's never-execute-unapproved-code property and put
strangers' workloads on volunteer home machines; they put user files at
rest on nodes, widening the privacy hole from "the node sees your
plaintext" to "the node stores your life" (and hitting disk, which the
hardened daemon forbids); they pin state, killing the spot queue's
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

## The member tier

Every member-facing act follows one charter (#130): **every credential
maps to a scope, and scope is decided at the endpoint, not in the
caller.** The tier's browser half is retracted (#158): the pages are
out of the tree, and the `guild` command (#157) is how a member acts.
This charter governs every surface that remains. The static front
page stays the only public lens (#115, #158), and it shows the honest
pulse and nothing more. The invitation keeps one public door of its
own (#120): the signup page redeems the code in a browser, beside
the rules. The scope table names that redemption the one capability
mail carries.

The scope table:

| Credential | Scope |
| --- | --- |
| Founder key | Hall administration: bless/deny (#119), elevation (#117), token issue, member disable (#186). CLI with Bearer, as today |
| Invite code | One redemption: the member token minted for the attested invitee (#120). The one capability mail ever carries (#158) |
| Member token | That member's own facts and acts (#157): links, address, API keys, the tab |
| Node token | One beadle's hub session (#20), plus the bound member's account reads on the status route |
| API key (#133) | One labeled app's `/v1` calls. Scoped, revocable alone |

The member tier's credential set is the invite code, the member token,
the node token, and the API key. The set is closed. No fifth
credential, ever.

The shape of every member act is **verb → Bearer endpoint →
self-scoped handler → ledger row**. The credential varies with the
act: the invite code drives the one public route (join, #120), and
the member token drives the rest of the member API's routes. The
member API's shipped verbs hold the scope discipline route by route:
every handler reads the member from the key, never from a parameter. The ledger row is the standard the
charter sets, and the address act (#128) is its worked example. The
shipped token and link acts predate the row discipline and record in
their own stores.

A new surface adds one verb, one endpoint, and one ledger row when it
changes state. Built to the shape and the checklist below, it is safe
to add.

Four invariants hold across the tier:

1. **Self-scope is mechanical.** The handler reads the member from
   the key, never from a parameter. A handler that takes a member
   name as input is a bug, and the parameter must not exist (#128:
   "a member can change only their own"). A key cannot address
   another member's objects because no verb can refer to them.
2. **Founder power never enters the member tier.** A member token
   authorizes member-scope acts only. Founder verbs stay in
   `guildhall` (#157's split: one command per side of the wire). A
   bless act answerable to a member token would be a new decision with
   its own issue, never an extension of this charter.
3. **Every state change lands in the ledger.** The posture is
   self-executing but fully visible (#117): a new row, not an edit
   (#128). The address act is the pattern. A new surface writes its
   row and gets the audit trail for free. The shipped acts predate
   this rule and keep their own records.
4. **No new credential types.** The table above is the whole set.
   Mail stays a doorbell (#121): nothing a mail contains causes an
   effect anywhere (#158). Spent or expired capabilities answer
   honestly through #117's lifecycle statuses, with no oracle.

The refusal posture every surface inherits is one fixed 401, no
oracle (#158). Refusal is the fixed status and the CLI's honest text.
The browser refusal pages die with the pages (#158).

The charter refuses these outright:

- Founder-privilege acts from a member token (invariant 2).
- Cross-member reads. One member's verbs never return another
  member's facts, nodes, or addresses.
- Address- or mail-gated anything (#127, #128). The address is a
  label, and no verb's availability depends on a mailbox.
- Member tokens on machine surfaces. The hub takes node tokens and
  `/v1` takes API keys, however many verbs arrive.
- Config intake in the member tier. `engine.json` lives on the
  beadle's machine, where no member token can reach it. Intake is the
  beadle's own guided setup (`guild setup`).

A new surface passes #157's gates, applied per act:

- The route decides the scope. The handler reads the member from the
  key, never from a parameter.
- A state change writes a ledger row.
- The reply carries only the authenticated member's own facts.
- No new credential, no mail dependency, no founder power.
- The key travels in the Authorization header alone. Never argv,
  never a query string, never a log line.
- Refusal is honest and fixed: one 401, no oracle.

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

Placement also weighs the node's reliability (#269). The commitment
tracker (#270) measures uptime while advertised, the interruption
rate, and ad churn over a rolling thirty-day window. The fresh pick
discounts each node's claimed bench by that measure, so interactive
traffic favors the node that keeps its promises. The discount is a
placement input, not a gate: a heavily discounted node still routes
when it is the only candidate. Spot work will soak up the capacity
the discount pushes off interactive traffic, when the spot queue
lands.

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

  The mechanics (#275): the chat request carries the tier as the
  `x-guild-sensitivity-tier` header, beside `x-guild-assurance-min`;
  absent reads as `open`. The gateway refuses `local` requests and
  never dispatches them. That refusal is the local-only mode. A
  `trusted` request considers only the nodes whose owner the requester
  endorses. Phase 0 ships direct endorsements only. The second-order
  reading is a later phase. The router's gate is where its closure
  would attach. The vouch is `guild endorse <member>`, a member_events
  row the router reads into a set at dispatch. A member may endorse
  themselves; their own nodes then take their trusted requests. A
  requester with no vouches routes trusted requests nowhere, and the
  hall answers model-not-found. Open routes as it always has.
- **The daemon is structurally hard to snoop with.** The default build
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
if a content-handling package references a write-capable file API. The
daemon's connect loop, the engine supervisor, and the job runner are the
content-handling packages. The daemon's on-disk state stays what it
was: config, the token, and models. A canary test runs a
full job with unique marker strings in the prompt and the completion.
The markers must reach the client. They must appear in no log line, on
no stderr, and in no file under the daemon's state directory. The
token is subject to the same assertions. The walk compares two snapshots. A
file created and deleted between them escapes it. The log capture
and the source scan carry the rest of the discipline. The daemon also refuses core dumps for itself: `RLIMIT_CORE` 0,
plus `PR_SET_DUMPABLE` 0 on Linux. The second matters because
systemd's core dump handler is a pipe, and the kernel does not
consult RLIMIT_CORE for pipes. The member's engine is their own
process — its logging flags, cache-to-disk choices, and core
behavior are theirs to configure; the daemon's discipline covers
the daemon.

Beyond the daemon's code paths: swap can copy RAM to disk,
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

**Contributions are hardware and weights, not accounts.** A member
may offer the guild a completions URL that fronts their personal
commercial subscription. The guild refuses that shape, in these
rules and in the router. Four seams break under it:

- **Custody.** Guild keys and node tokens grant access. A commercial
  API key spends cash. Routing guild traffic through one hands the
  guildhall a credential that drains a member's bankroll if the
  guildhall is compromised.
- **Metering.** The bar tab prices guild compute in tokens against
  the guild's own tiers. A subscription-backed model has real cash
  costs the ledger cannot carry honestly. Members could spend to
  their fairness line while draining the sponsor's actual
  subscription. Fixing that means cash metering, which makes the
  guild a payment service and collides with "nobody here gets
  paid."
- **Consent.** Members joined expecting their prompts to land on
  friends' hardware. Behind a subscription URL, every prompt transits
  a commercial provider's logging and abuse systems under the
  sponsor's identity and billing. One member's contribution choice
  would silently change the data path for everyone.
- **Provenance.** The guild cannot verify anything behind the URL.
  The sponsor could serve a cheaper model than advertised, log
  everything, or swap the backend mid-flight, and no check would
  notice. A proxy forwards challenges, so even the challenge rung
  proves nothing here.

ToS exposure is the member's own contract, not the guild's
enforcement problem. The structural backstop is the catalog entry's
`assurance_min` (#118): an entry set to `hash-verified` routes only
where the weights hashed in place on the serving node. A
weights-less proxy can never reach that rung, and weakening an
entry's requirement is a loud, visible catalog edit. The closing
principle: **the guild only vouches for compute it can verify.** A
contribution is the member's hardware and weights, both verifiable
in place. A subscription is neither.

**The categorical wall: CSAM.** One narrow class has no shades of gray
— CSAM above all — where transient processing is criminally
radioactive in most jurisdictions and volunteers get no philosophical
exemptions. The daemon's categorically-illegal classifier defaults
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
| the guild                         | a provider entry (base URL + API key)          |
| the Book of Rates                 | the served model list — `GET /v1/models`             |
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

The `cost` figures are optional metadata. A client whose cost display
hard-codes a `$` and has no currency field would render groats as
dollars, so pi's provider extension supplies no rates (#223).

**The live version** ships in this repo, at `pi/`: a small provider
extension with `refreshModels` polling the guildhall, so the catalog
republishes every time the model picker opens and no member
hand-edits `models.json` (`pi/README.md` covers install).
Conventions for `GET /v1/models` — the served Book of
Rates as an API:

- **The list is the served set** (#179). Every entry is a catalog
  model at least one connected node is serving right now, so a
  listed model has a node holding it. Unserved entries are absent,
  and a disconnect drops a model from the list until a node serves
  it again. Serving is not the same as dispatchable: a fully
  booked guild lists its models and queues at dispatch. The full
  catalog still reaches members: each daemon receives the whole
  signed Book of Rates through §4's `catalog.update`, and the
  front door's table shows every entry.

- **IDs are the routing contract** — boring on purpose: base model +
  quant, plus a `-spot` suffix for the preemptible queue class.
- **Labels leak live state** (clients that render them, e.g. pi's
  `label`): nodes hot, queue depth — `Qwen3 14B Q4 · 11 nodes hot ·
  queue 0s`. A thinking model's label ends with `· thinks` (#236).
- **The output cap travels with the entry** (#236):
  `x-guild-max-output-tokens` carries the tokens one reply may
  spend, the catalog's own ceiling beside `x-guild-context`. The
  entry's `reasoning` flag marks a thinking model. Clients send the
  cap as `max_tokens` and never guess it; the gateway forwards what
  the client chose (#114's raise retired — the published number is
  the one owner of the budget).
- **Rank** places spot siblings below their interactive twins in
  pickers and search.
- **Cost is published at groat face value.** The rates are the
  ledger's own numbers, in the guild's currency. A client that meters
  per-session cost can display the running tab from them. Pi's footer
  hard-codes a `$` glyph and has no currency field, so the pi
  extension supplies no rate and shows no cost tab (#223).
- Extra `x-guild-*` fields (rates, queue metadata) are ignored by
  standard clients and free for guild tooling.

What the model picker will *not* show, and where it lives instead:

| Concern                                  | Surface                              |
| ---------------------------------------- | ------------------------------------ |
| balance, floor, earnings, serving state  | `guild status` (the guild CLI) |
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
  debited in your own groats at your own Book of Rates — the ledger
  still meters *your* tab. Behind the peering link it is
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
  the guild's single-static-binary distribution, the aisathome
  reference stack, and the attach-only engine story (#110) all point
  one way; `docs/PROTOCOL.md` remains the portability guarantee for any
  future port — **guildhall and
  guild from the first commit, in our own
  vocabulary** — nodes run
  llama.cpp and connect out to the guildhall over WebSocket/TLS (no VPN
  overlay, no open ports), one OpenAI-compatible endpoint plus
  `GET /v1/models` (every existing client, including coding agents,
  works day one), and **the mutual-credit ledger with spend-into-debt**
  (append-only **SQLite** journal — `modernc.org/sqlite`, pure Go, no
  cgo; WAL mode, a single serialized writer, nightly `VACUUM INTO` or
  litestream). aisathome's `protocol/PROTOCOL.md` and `docs/credit.md` are
  the **reference spec, not a dependency**: lift the patterns
  (delivery-based credit, self-dealing denial, throughput plausibility
  checks, gateway-authoritative token counting, member-minted node
  identity, N−1 protocol versioning), write our own code. 5–20 friends,
  curated model list, manual trust. Kill criterion: if usage doesn't
  stick after ~3 months, archive with pride.
- **Phase 1:** the daemon matures — heartbeats, capacity ads,
   local-first preemption; router with locality, placement policy, and
   interactive/spot queues, sensitivity-tier routing, receipt credits,
   replay spot-checks, canary leak tests, moderation tier, client
   secret-scanning before send.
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
