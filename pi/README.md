# inferguild pi extension

A [pi](https://pi.dev) provider extension that discovers your
guild's models live, from the guildhall's `GET /v1/models`.

With this extension installed, pi shows the served Book of Rates
in `/model`: every model at least one member node is serving right
now, with live labels ("11 nodes hot · queue 0"). Pi's footer
hard-codes a `$` glyph and offers no currency field, so the
extension supplies no cost rate. The groat figures stay on the
guild side, where the currency is known. No `models.json` editing,
no stale catalog: a node dropping a model removes it from the
picker on the next refresh, and a lane adding one shows it.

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

Then add an `inferguild` key to pi's global `settings.json`
(`~/.pi/agent/settings.json`) and restart pi:

```json
{
  "inferguild": {
    "hall": "https://your-guildhall.example",
    "apiKeyFile": "/run/agenix/your-guild-api-key"
  }
}
```

`hall` is the same value the guild CLI reads. `/v1` is appended when
it is absent. The key has two forms. `apiKeyFile` is the path to a
file; the file's contents are an API key. `apiKey` embeds the key
directly in the block, with no separate file. When both are present,
`apiKey` wins. Mint the key with `guild issue`. The key is the app's,
not the member's. It spends your tab and nothing else. Reading the
key from a file keeps the secret out of `settings.json` and out of
the process environment, where it would be world-readable; `apiKey`
trades that for convenience.

The `GUILD_HALL` and `GUILD_TOKEN` environment variables still work,
as a fallback for setups that predate `settings.json` configuration.
The `settings.json` block wins over the matching variable, field by
field. An `apiKeyFile` that is unreadable or empty is an error. The
provider does not register, and it does not fall back to a different
key. A block that still carries the old `tokenFile` key is refused
by name, not read.

Configured nowhere? The extension stays silent and pi starts as if
it were not installed.

## How it works

The extension registers the `inferguild` provider in code and hangs
a `refreshModels` hook on it. Every time the model picker opens, pi
re-reads `GET /v1/models` and republishes the catalog. Each entry
maps: id verbatim, the hall's label verbatim with the declared
context window appended (`· 256K`; a hall that publishes no window
gets no suffix), rank clamped for pi's search scale, zero cost,
`reasoning` on for models with a reasoning budget hint, and the
context window from `x-guild-context`. Every mapped model declares
`compat` with `maxTokensField: "max_tokens"`. Pi's compat detection
defaults a base URL it does not recognize to the
`max_completion_tokens` alias. The declaration makes pi send the
field the engine reads.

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
