# inferguild pi extension

A [pi](https://pi.dev) provider extension that discovers your
guild's models live, from the guildhall's `GET /v1/models`.

With this extension installed, pi shows the served Book of Rates
in `/model`: every model at least one member node is serving right
now, with live labels ("11 nodes hot · queue 0"), spot twins ranked
below their interactive siblings, and the footer's running tab at the
manifest's own rates. Pi prints its cost figures behind a `$` sign;
read the number as groats. No `models.json` editing, no
stale catalog: a node dropping a model removes it from the picker on
the next refresh, and a lane adding one shows it.

## Install

Copy the extension into pi's discovery directory:

```bash
mkdir -p ~/.pi/agent/extensions
cp pi/extensions/inferguild.ts ~/.pi/agent/extensions/
```

Or install the whole package from a checkout, with an absolute path:

```bash
pi install /path/to/inferguild/pi
```

Then set two environment variables and restart pi:

```bash
export GUILD_HALL=https://your-guildhall.example   # the hall's base URL
export GUILD_TOKEN=<serving token>                  # guild token issue --label my-pi
```

`GUILD_HALL` is the same value the guild CLI reads. `/v1` is
appended when it is absent. `GUILD_TOKEN` is a serving token, minted
with `guild token issue` — the app's key, not the member's. It spends
your tab and nothing else.

Neither variable set? The extension stays silent and pi starts as if
it were not installed.

## How it works

The extension registers the `inferguild` provider in code and hangs
a `refreshModels` hook on it. Every time the model picker opens, pi
re-reads `GET /v1/models` and republishes the catalog. Each entry
maps: id and label verbatim, rank verbatim, cost from the manifest's
groat prices, `reasoning` on for models with a reasoning budget
hint, and the context window from `x-guild-context`.

Every successful fetch persists the catalog through pi's models
store. If the hall is unreachable, or pi starts with the network
off, the extension restores that snapshot instead, so pi always
starts with the last-known catalog rather than an empty provider.
An empty served set — no hot nodes — empties the live picker but
leaves the snapshot standing.

The provider disappears from `models.json` entirely: if an
`inferguild` entry is still there, delete it.

## What the picker will not show

Balance, floor, and earnings live in `guild status`. The receipts
log — who served each request — arrives with phase-2 and is not
built yet. The extension is the picker, nothing more.
