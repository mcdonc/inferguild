# Introduction

Inferguild is software that allows you to run a small, private AI club: a few
dozen friends pool the GPUs they already own and share them fairly, through one
OpenAI-compatible API.

If you wish to share your resources, you run a small program on your
machine. It offers your GPU's idle hours to the club. When you want AI, you
call a normal API, and a member's machine does the work. A ledger keeps track
of who has helped whom. No money changes hands.

## A gift economy, not a market

The guild runs on the rules of a gift economy.

- **A group of friends, not a business.** There is no operator, no
  payment processor, and no legal department.
- **Less beholden to the labs.** Frontier inference is
  consolidating into a few companies. A guild depends on none of
  their prices, their payment processors, or their product
  decisions.
- **No hardware necessary.** A member does not need to serve a
  model to belong. A member can draw from the common box or accept
  a gift of groats from a friend so as not to drop to the floor.
  [Credit rules](credit-rules.md) covers the floor, the box, and
  the gifts.
- **Local and guild hardware first.** Do the heavy, everyday work
  on local or guild GPUs. Reach for frontier models sparingly, when
  the job truly needs them.
- **Efficiency through difference.** Members' idle hours often
  coincide with each other's demand hours. My GPU sleeps while you
  work. Pooling across time zones and machines keeps more silicon
  busy than any one owner could. It is the babysitting-co-op trick,
  applied to silicon.
- **Electricity, not margin.** The real cost is electricity on
  machines people already own. That comes to roughly $0.30 per
  million tokens, at parity with the cheapest hosted APIs. There is
  no margin and no capital to pay off.
- **Lend what is spare.** You may offer your GPU and the models on
  it to the club. When your own work needs it, `guild pause`
  removes the offering transparently. Members lend dead hours,
  never live ones. [Sharing your GPU](sharing-your-gpu.md) covers
  the daemon.
- **No request goes unserved.** Availability allowing, the guild
  aims to answer every request from some member's hardware.
- **Membership is personal.** A current member invites a newcomer,
  and a second member cosigns. The total number of members is
  capped, so the group keeps knowing each other.
  [Getting an invite](getting-an-invite.md) covers the process.
- **Privacy as far as technology allows, and no farther.** The
  honest limits are written down rather than promised away.
  [Privacy and the hall](privacy-and-the-hall.md) lists them.

## The parts

```
  clients ── HTTPS, OpenAI-compatible ──┐
                                       ▼
┌────────── GUILDHALL (one trusted member, a $5 VPS) ─────────┐
│  member API · model catalog · routing · the ledger          │
└──────▲──────────────────────────────────────▲───────────────┘
       │ outbound WebSocket (no ports, no VPN) │
  ┌────┴─────┐                          ┌─────┴────┐
  │  node A  │                          │  node B  │
  │ 4090 box │                          │ 4090 box │
  └──────────┘                          └──────────┘
```

A client sends an OpenAI-compatible request over HTTPS. The
guildhall routes it to a member's machine. The member's machine
connects out on a WebSocket. No open ports and no VPN are needed.
The [glossary](glossary.md) defines the parts by name.

## Privacy and law, honestly

[Privacy and the hall](privacy-and-the-hall.md) covers who sees
what and how the daemon keeps no logs. This chapter carries the
rest of the honest limits.

### Process, not anonymity

The guild is private, not anonymous. Members are protected from
each other, not from lawful process. Under a valid court order the
guild can identify a member. That is also what keeps investigators
away from volunteers' doors.

The full threat table, the disclosure ladder, and the deferred
pieces live in DESIGN.md, in the repository.

## Next

- [Getting an invite](getting-an-invite.md)
- [Privacy and the hall](privacy-and-the-hall.md)
