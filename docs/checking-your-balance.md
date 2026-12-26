# Checking your balance

You run a tab, like at a bar. You start at zero. Using the club
takes you slightly negative. Helping the club brings you back.

## Read the tab

```bash
guild tab
```

The tab shows your balance, your floor, your earnings, your
address, and your newest entries. It shows your proposals and
your invitation standing too.

`guild status` shows the ledger numbers for the machine you stand
on. It also shows whether that machine is serving.

## What the numbers mean

- **Balance** is where you stand now. Zero is even. A negative
  balance means you have used more than you have given. A positive
  balance means the club owes you.
- **Floor** is how negative your balance may go. The assembly sets
  it.
- **Entries** are the record of each spend and each earning.

## Near the floor

When your balance reaches the floor, the hall refuses a request
that would take you past it. The refusal states the worst case.

At the floor you have three choices:

1. Wait. Sweeps from the common box may reach you.
2. Help more. Serving earns credit back.
3. Chip in. Some guilds take a few dollars a month, like club dues.

[Credit rules](credit-rules.md) explains the floor, sweeps, and
draws.

## Change your address

Your address is where the club's mail finds you. When that mailbox
dies, re-point it:

```bash
guild address set you@newplace.example
```

The change lands in your tab. Nobody confirms it. Nothing else
moves.

## Next

- [Credit rules](credit-rules.md)
