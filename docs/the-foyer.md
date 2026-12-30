# The foyer

The foyer is the club's front page. Open the hall's URL in a
browser to see it.

## What it shows

- The guild's name. The founder picks the guild's name.
- The model catalog. Every entry in the Book of Rates.
- The signup door. An invite code opens it.
- The docs. A link to the project docs at mcdonc.github.io/inferguild.

## The leaderboard

The club has one board. `guild leaderboard` reads it:

```bash
guild leaderboard
```

A browser reads it too. Open the hall's `/leaderboard` in a
browser and the hall asks for your member token once. A good
paste logs the browser in, and a session cookie carries the login
from there on. The token itself never reaches the browser again.
The log-out button on the board page ends the session.

The board ranks members on **groats released**. That is everything
that left a member's balance for the guild without buying
inference. Sweeps count. Gifts count. The window is rolling, ninety
days.

The board shows the top ten places. Members past the cut are
counted, not listed. Voided entries count nowhere.

A reliability column stands beside the circulation figure. It
shows how much of the time a member advertised was really on
offer. It covers a rolling thirty days. The column is for reading.
The daemon behaves the same either way.

Only members read the board. The route answers the member token,
not the public internet.

## The fleet

`guild fleet` shows the nodes online and the models they serve:

```bash
guild fleet
guild fleet --by-model
```

## Next

- [Credit rules](credit-rules.md)
- [The REST API](rest-api.md)
