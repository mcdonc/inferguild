# Credit rules

Groats are the club's credit units. This page explains how you earn
them, how they move, and where the limit is.

## You start at zero

Every account starts at zero. You do not need credit to spend. You
need the club's trust. The limit is your **floor**.

## Spending

Using the club takes your balance negative. Each request is priced
at the model's rate. The price goes on your tab when the answer
finishes.

## Earning

Earning brings you back toward zero.

- **Serving** earns credit. When your machine answers a request,
  the request pays you.
- **Club chores** earn credit too. Catalog curation, spot-check
  audits, docs, and onboarding all count. You do not need a GPU to
  earn.

## The floor

The floor is how negative your balance may go. The assembly sets
it. At the floor, a request that would take you past it is
refused.

## The common box

The common box is the club's own account.

### Sweeps

The hall sweeps positive balances into the box on an interval. The
interval is daily by default. The assembly sets the interval, the
slice, and the keep-back.

- The **slice** is the share of your surplus that goes to the box
  each sweep.
- The **keep-back** is the balance you hold exempt from the sweep.

Every member contributes by default. An opt-out is an assembly
decision. Each sweep writes one entry per member and appends to
the public sweep log. The books stay open.

### Draws

A draw needs a cap. The assembly grants the cap per member, and
the hall's `--draw-cap-default` sets it for members with no row.

With a cap, when you are at the floor and ask to spend, the hall
draws the shortfall from the box. The box is debited, you are
credited, in one entry. You draw only up to the cap. The cap
resets on the sweep interval. The cap bounds what a leaked key can
take.

With no cap, the hall refuses the request instead. With a cap, the
hall still refuses when your cap is spent or the box is dry. The
refusal is a 402.

The design calls for a founding mint to seed the box at launch, so
a new member at the floor has somewhere to draw. The software does
not mint yet. Until it does, the box holds only what the sweeps and
the gifts put there.

## Gifts

A member with credit can give some to another member. The ledger
writes one entry. The giver's balance goes down and the receiver's
goes up. The total does not change.

A gift passes your claim on the club. It does not promise your
GPU. Gifts are free. Selling groats for cash is not a gift and
breaks the club's one rule.

## No money in or out

Groats never convert to cash. Dues are a per-guild option. Paying
into a club is fine. Cashing out never is.

## The leaderboard

The club has one board. It ranks members on **groats released**:
everything that left a member's balance for the guild without
buying inference. Sweeps count. Gifts count. The window is rolling,
ninety days.

Status comes from releasing, not from keeping. A quiet month where
your surplus swept is the honored thing.

See the board with [the foyer](the-foyer.md).

## Next

- [Checking your balance](checking-your-balance.md)
- [Assemblies](assemblies.md)
- DESIGN.md in the repository holds the full economics chapter.
