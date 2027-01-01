# inferguild

Software for a small, private AI club: a few dozen friends pool the
GPUs they already own and share them fairly, through one
OpenAI-compatible API.

You run a small program on your machine. It offers your GPU's idle
hours to the club. When you want AI, you call a normal API, and a
member's machine does the work. A ledger keeps track of who has helped
whom. No money changes hands.

> **Status:** phase 0 — building the spike. The plan is a
> checklist in
> [issue #1](https://github.com/mcdonc/inferguild/issues/1).
> The member's guide: [the docs site](https://mcdonc.github.io/inferguild/).
> Building and the dev loop: [HACKING.md](HACKING.md).
> The member's joining story: [JOINING.md](JOINING.md). After you
> join, a coding agent can set up the machine: the hall's agent
> recipe lives at `/guild-recipe`.
> Full design notes: [DESIGN.md](DESIGN.md).
> The wire protocol: [PROTOCOL.md](PROTOCOL.md).
> Engines (bring your own — the attach contract): [ENGINES.md](ENGINES.md).

## Status

Go rationale: a single binary is easier to distribute to club members
than a Python distribution. Go is not necessarily a hard requirement.

Most problematic issues right now:

- balancing and fairness (the common box, drafts, earning groats,
  gifting groats, reliability).
- reliability
- complexity

## The spirit: a gift economy

The guild runs on the rules of a gift economy, not a market.

- **A group of friends, not a business.** There is no operator, no
  payment processor, and no legal department.
- **Less beholden to the labs.** Frontier inference is consolidating
  into a few companies. A guild depends on none of their prices,
  their payment processors, or their product decisions.
- **No hardware necessary.** A member doesn't need to serve up a model
  to be a guild member. He can draw from the common box or accept a
  gift of groats from a friend so as not to drop to his floor.
- **Local and guild hardware first.** Do the heavy, everyday work on
  local or guild GPUs. Reach for frontier models sparingly, when the
  job truly needs them.
- **Efficiency through difference.** Members' idle hours often
  coincide with each other's demand hours. My GPU sleeps while you
  work; yours serves while I sleep. Pooling across time zones and
  machines keeps more silicon busy than any one owner could — the
  babysitting-co-op trick, applied to silicon.
- **Electricity, not margin.** The real cost is electricity on
  machines people already own — roughly $0.30 per million tokens, at
  parity with the cheapest hosted APIs, with no margin and no capital
  to pay off.
- **Lend what is spare.** You may offer your GPU and the models on it
  to the club. When your own work needs it, `guild pause` removes the
  offering transparently. Members lend dead hours, never live ones.
- **No request goes unserved.** Availability allowing, the guild aims
  to answer every request from some member's hardware.
- **Membership is personal.** A current member invites a newcomer,
  and a second member cosigns. The total number of members is capped,
  so the group keeps knowing each other.
- **Privacy as far as technology allows, and no farther.** The honest
  limits are written down rather than promised away.

## How it works

1. **One API.** Anything that speaks the OpenAI chat API can use the
   guild — curl, apps, coding agents like Claude Code or pi. You ask
   for a model by name, like on any hosted service. Each app gets its
   own API key: `guild issue` mints one, `guild revoke` kills a leaked
   one. A pi extension ships with the project. It discovers the
   served model list live from the guildhall, so the picker never
   rots.
2. **Member machines do the work.** On a machine with a GPU, `guild
   serve` runs the daemon: it meters an OpenAI-compatible engine the
   member already runs — llama-server, vLLM, Radiance, Ollama, oMLX —
   and nothing else needs installing. It phones home to the club's
   server (the **guildhall**), offers spare GPU hours, and streams
   answers back. It connects *out* — no open ports, no VPN, works behind
   any home router.
3. **The hall routes.** A request arrives at the guildhall, and the
   hall routes it to a member's machine. Members' copies of the same
   model wind up together in a pool, and the hall sends each request
   to the first machine in the pool with room for it. The hall also
   prefers to send a conversation back to the machine that already
   holds its model in memory, so a hot model keeps answering without
   a reload.
4. **Your own computer always wins.** The daemon never holds your GPU
   hostage. When your own work needs it, tell the daemon to step
   aside (`guild pause`): it stops taking guild work within moments,
   and `guild resume` brings it back. The daemon does not watch your
   GPU or pause on its own; automatic step-aside is a later feature
   (#310). The club nudges the
   quiet: serve nothing for a week and you get one mail. Pausing is
   normal and never mails.
5. **It runs a tab, not a market.** Every account starts at zero.
   Using the club takes your balance negative, down to a personal
   limit (your **floor**). Serving completions or doing club chores
   earns it back. No member can ever cash out — the ledger exists so
   sharing stays fair between friends, not to create income. Surplus
   sweeps into the club's account (the **common box**) each cycle, and
   members at their floor draw from it. At launch the club mints a
   small seed of groats into the box, so a new member at the floor has
   somewhere to draw before any surplus exists. Members can gift
   groats to one another. The leaderboard ranks members by the
   groats they released over the last ninety days, and `guild tab`
   shows your whole record: balance, limit, entries, and proposals.
6. **Only checked models are served.** The club keeps a signed catalog
   (the **Book of Rates**): which models, which quants, which tiers
   they fit, and the price. A machine may only serve catalog models.
   A new model starts as a proposal. The daemon drafts the entry from
   the facts the member states at attach: the id, the quant, the
   context window, the parameter count, and the box's VRAM. The
   founder blesses the draft, and the model joins the offer with the
   next catalog update. The club also checks that an engine answers
   like the model it claims
   to serve: the hall sends signed test questions now and then and
   compares the answers against the real model's reference answers.
   Each model holds a rung. **Declared** is the member's word for what
   their engine serves. **Challenge-verified** means the engine passes
   the test questions right now. The hall routes a model only when its
   rung meets the hall's floor, and an asker may demand a higher rung
   per request. So `qwen3-32b-q4` is a guarantee, not a label, and
   `guild status` shows which rung your model holds.
7. **Members set the rules.** Prices, floors, the catalog, and policy
   are decided at the members' meeting (the **assembly**). A trusted
   member runs the software that carries them out — the guildhall, a
   small server that costs about $5 a month to host.
8. **Leaving is one command.** It uninstalls everything the club put
   on your machine. No residue. Your engine was never the club's, and
   it keeps running untouched.
9. **Small on purpose.** All of this works because the group knows
   each other — at club size, a defaulted tab means losing your
   friends' trust. Tools for strangers — real money, an operator,
   lawyers at scale — are out of scope by design.

## The parts

```
  clients ── HTTPS, OpenAI-compatible ──┐
                                       ▼
┌────────── GUILDHALL (one trusted member, a $5 VPS) ─────────┐
│  member API · model catalog · routing · the ledger          │
└──────▲──────────────────────────────────────▲───────────────┘
       │ outbound WebSocket (no ports, no VPN) │
  ┌────┴─────┐                          ┌─────┴────┐
  │ node A │ ◄── later: direct ──────► │ node B │
  │ 4090 box │     peer-to-peer link     │ 4090 box │
  └──────────┘                          └──────────┘
```

| Part          | What it is                                              |
| ------------- | ------------------------------------------------------- |
| guild         | the member-side command: the member verbs and the serving daemon, one binary |
| daemon        | the serving mode: `guild serve` runs it on a member's machine |
| guildhall     | the club's small server — the member API, routing, the ledger, the release channel |
| groats        | the ledger's units — spend into debt, earn back         |
| floor         | how negative your balance may go, set by the assembly   |
| common box    | the club's account — surplus sweeps in, members at their floor draw out |
| Book of Rates | the signed model catalog: models, quants, tiers, prices |
| assembly      | the members' meeting — sets prices, floors, rules       |

## Privacy and law, honestly

- **The member whose machine serves your request can see it.** No
  encryption fixes that on home GPUs today. Phase 0 routes every
  request the same way. Sensitivity-tier routing is a phase 1 feature:
  each request would carry a *local* (never leaves your machine),
  *trusted* (only members you vouch for), or *open* (any member) tier,
  so you choose how far that view reaches.
- The daemon has no logging code at all. "No logs" is an absence in
  the program, not a promise in a config file. The tests keep it
  absent: a canary job's markers must never appear in a log line, on
  stderr, or in any file under the daemon's state directory, and the
  content-handling packages may not call file-writing APIs.
- The guild is **private, not anonymous**: members are protected from
  *each other*, not from lawful process. The guildhall never stores
  content — in its first version it relays streams without keeping
  them, and later it won't even see them — publishes a transparency
  report, and can identify a member under a valid court order, which
  is also what keeps investigators away from volunteers' doors.
- One hard line, no shades of gray: an always-on narrow classifier
  refuses and reports categorically illegal content (CSAM above all).

The full threat table, the disclosure ladder, and the deferred pieces:
[DESIGN.md — privacy](DESIGN.md#privacy-model) and
[DESIGN.md — lawfulness](DESIGN.md#lawfulness).

## Plan

- **Phase 0 — the spike:** a few weekends of Go — guildhall, daemon,
  and the ledger. 5–20 friends, two or three models, manual trust.
  [The checklist.](https://github.com/mcdonc/inferguild/issues/1)
- **Phase 1:** hardening — trust tiers, leak canaries. macOS support
  moves here too: the LaunchDaemon install path and the Mac pass over
  the docs (#107's installer work starts there).
  Phase 0's documented install path is Linux. The release set
  itself already carries Linux, Apple Silicon, and Windows
  builds (#418), and the download docs cover all three.
- **Phase 2:** direct peer-to-peer transport, so the guildhall stops
  relaying content.
- **Phase 3 (optional):** 70B+ models sharded across machines,
  federation between guilds.

**Kill criterion, agreed up front:** if real usage doesn't stick after
three months, archive the project with pride.

## Closest cousins

- [aisathome](https://github.com/aisathome/aisathome) — a working
  volunteer network for open models on home GPUs; our engineering
  reference. Their credit measures work done; ours trades work
  between members.
- [inference.club](https://inference.club) — the commercial version of
  the same hardware.
- [Petals](https://github.com/bigscience-workshop/petals) — the famous
  predecessor; dormant. The cautionary tale.
- As far as we can find, nobody has built the mutual-credit version.
  That's this project.

Full comparison and the empty-lane note:
[DESIGN.md — prior art](DESIGN.md#prior-art-to-study).

## Glossary

| Term           | Meaning                                     |
| -------------- | ------------------------------------------- |
| guild          | the member-side binary (#157): member verbs + `guild serve` |
| daemon         | the serving role a machine takes; `guild serve` runs the daemon |
| guildhall      | the control plane                           |
| groats         | credit units (mutual credit, spend-into-debt); from the fourpenny coin — "the big penny" that became the byword for a trifle |
| floor          | per-member credit limit, set by the assembly |
| common box     | the club's own account — opt-out surplus sweeps on the assembly's interval (daily by default), distributed floor-first |
| draw cap       | how much a member may draw from the common box per sweep interval, set by the assembly |
| foyer          | the club's front page |
| leaderboard    | the guild's one board — groats released, rolling 90 days, top ten places |
| Book of Rates  | the model catalog and price list            |
| sharpened      | a job flagged as delivering faster than its tier allows; the founder reviews it by hand |
| assembly       | a members' meeting / governance vote        |
| treasury       | where settled cash lands (deferred)         |
| canary         | fake secret routed to a node to test leaks  |
| personal node  | a member's own box hosting their own agent workspace |
| member token   | your credential as a member: approves your machines, opens your tab; never goes into an app |
| API key        | an app's credential, minted per app; it can spend your tab and nothing else |
| sponsor        | the member who writes your invitation                     |
| attestation    | an invitation's record: who drafted it, who signed, and why |
| cosign          | the second member's signature that makes an invite real    |
| node identity  | a machine's own credential, minted by `guild attach`       |
| state dir      | `~/.local/state/guild`: the daemon's identity, engine config, and pinned key |
| sweep          | the hall's periodic move of positive balances into the common box |
| slice          | the share of a surplus the sweep takes                    |
| keep-back      | the balance a member holds exempt from the sweep           |
| tier           | a model's performance class: a VRAM band and a speed band, with a price column |
| quant          | a model's quantization, the last part of its id (`-q4`)    |
| rung           | a model's assurance level: what the club stands behind when it routes to it |
| declared       | the rung every cataloged model starts at: the member's word for what their engine serves |
| challenge-verified | the rung where the engine passes the club's test questions now |
| founder        | the member who runs the hall and blesses the catalog; the first member |
| founding cohort | the members who can invite and vouch from day one    |
| tab            | your ledger record: balance, floor, and every entry   |
| proposal       | a model's draft entry, waiting for the founder's verdict |
| verdict        | the founder's approve or deny on a proposal           |

## License

TBD.
