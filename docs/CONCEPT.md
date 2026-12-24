# inferguild — concept

> A high-level statement of intent, for people considering joining a
> guild. The full design record is [DESIGN.md](DESIGN.md). The member
> experience is [JOINING.md](JOINING.md). The wire protocol is
> [PROTOCOL.md](PROTOCOL.md). The engine contract is
> [ENGINES.md](ENGINES.md).

inferguild is software for a small, private AI club. A few dozen
friends pool the GPUs they already own, share them fairly through one
OpenAI-compatible API, and keep tabs on who has helped whom. No money
changes hands. This document explains the intent at a high level. It
is the short answer to "what are we building, and why?"

## Status

The current implementation is only a spike, not precious. It is phase 0: a few
weekends of Go, a handful of friends, two or three models, and manual
trust. The plan is a checklist in
[issue #1](https://github.com/mcdonc/inferguild/issues/1).

Go rationale: easier to distribute a single binary to club members (the "guild"
binary) than a Python distribution.  Go is not necessarily a hard requirement
though.

Most problematic issues right now:

- balancing and fairness (the common box, drafts, earning groats, gifting
  groats, reliability).
  
- reliability

- complexity

## The spirit: a gift economy

The guild runs on the rules of a gift economy, not a market.

- **A group of friends, not a business.** Members know each other. A
  defaulted tab means losing your friends' trust, and that is the
  enforcement. There is no operator, no payment processor, and no
  legal department.
- **Less beholden to the labs.** Frontier inference is consolidating
  into a few companies. A guild depends on none of their prices,
  their payment processors, or their product decisions.
- **No hardware necessary** A member doesn't need to serve up a model to
  be a guild member.  He can draw from the common box or accept a gift
  of groats from a friend so as not to drop to his floor.
- **Local and guild hardware first.** Do the heavy, everyday work on
  local or guild GPUs. Reach for frontier models sparingly, when the
  job truly needs them.
- **Efficiency through difference.** Members' idle hours often
  coincide with each other's demand hours. My GPU sleeps while you
  work; yours serves while I sleep. Pooling across time zones and
  machines keeps more silicon busy than any one owner could.
- **Lend what is spare.** You may offer your GPU and the models on it
  to the club. While your own work needs the GPU, the offering is
  removed transparently. Members lend dead hours, never live ones.
- **No request goes unserved.** Availability allowing, the guild aims
  to answer every request from some member's hardware.
- **Membership is personal.** A current member invites a newcomer,
  and a second member cosigns. The total number of members is capped,
  so the group keeps knowing each other.
- **Privacy as far as technology allows, and no farther.** Every
  request carries a sensitivity tier, and the honest limits are
  written down rather than promised away.

## The tab

Every member keeps a tab, like at a bar. The ledger's unit is the
**groat**. You start at zero. Using the club sends your balance
negative, down to a personal limit called your **floor**. Serving
completions and doing club chores earn it back. No one can cash out.
The ledger exists to keep sharing fair between friends, not to create
income.

A few moving parts:

- **The common box** is the club's own account. Surplus sweeps into it
  each cycle, and members who have run down to their floor draw from
  it.
- **Gifts** move groats between members, so one friend can cover
  another's balance.
- **The foyer** is the club's front page. Its leaderboard tracks
  groats released and reliability.
- `guild tab` shows your whole record: balance, limit, entries, and
  proposals.

## The machines

Helping means running one small program (`guild`) on a machine with a GPU. You
bring the engine you already run, such as llama-server, vLLM, oMLX,
Radiance, or Ollama, and the club's daemon meters it. The daemon
connects outward, so there are no open ports and no VPN.

Your own computer always wins. When your work needs the GPU, the
daemon notices within moments, stops taking guild work, and frees the
model's memory. `guild pause` and `guild resume` are the manual
switch. If your local use needs the memory a guild model holds, the
node shuts its offering down rather than fight you for the GPU. A
node that flaps between offered and withdrawn is debounced, so the
club's routing stays steady.

The club nudges the quiet: serve nothing for a week and you get one
mail. Pausing is normal and never mails.

## The models

The club keeps a signed catalog called the **Book of Rates**: which
models, which quantizations, which GPUs they fit, and what they cost.
A machine may serve only catalog models.

A member who wants a new model proposes it. The daemon on their
machine measures the weights, drafts the entry, and the founder
blesses it. The blessed model joins the offer with the next catalog
update. Weights never leave the member's hands; the daemon checks the
files in place, byte by byte, against the signed entry.

The club also sends periodic test questions. A model that answers
like itself carries the club's behavioral guarantee. A model standing
on its member's word alone is offered only where the asker accepts
that.

## Requests

A request arrives at the guildhall, and the hall routes it to a
member's machine. Members' copies of the same model wind up together
in a pool, and the hall spreads load across the pool. The hall also
prefers to send a conversation back to the machine that already holds
its model in memory, so a hot model keeps answering without a reload.

## Sensitivity tiers

Every request declares one of three tiers:

- **local** — never leaves your own machine.
- **trusted** — served only by members you vouch for.
- **open** — any member may serve it.

The member whose machine serves your request can see it. No
encryption fixes that on home GPUs today. The tiers exist so you
choose how far that view reaches. The guild is private, not anonymous:
members are protected from each other, not from lawful process.

## Governance

Members set the rules at the **assembly**: prices, floors, the
catalog, and policy. A trusted member runs the **guildhall**, the
small server that carries the rules out.

## Using the guild

Anything that speaks the OpenAI chat API can use the guild. You mint
an API key per app with `guild issue`, and revoke a leaked one with
`guild revoke`. Then you paste the key where you would paste a key
from any hosted service. Your apps work exactly as they do now; the
computers answering you belong to your friends.

A pi extension ships with the project. It discovers the served model
list live from the guildhall, so the picker never rots.

## Leaving

One command uninstalls everything the club put on your machine. No
residue. Your engine was never the club's, and it keeps running
untouched.

