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

Then restart pi and run `/login inferguild`.

The login asks for this hall's address and your member token (the
one signup showed you), then mints pi's own key at the hall — the
same act `guild issue --label pi` performs — and stores it in pi's
credential store (`~/.pi/agent/auth.json`). Pi writes the hall into
pi's `settings.json`, so you log in once and never type it again.
The member token is used once and never stored; pi holds the
minted app key and nothing else. Pi's TUI does not mask login
prompts: the token shows while you paste it. That is pi's behavior
for every provider. The key is the app's, not the member's. It spends your tab and nothing
else. The ledger row carries the label `pi`, and `guild revoke`
still works: the stored key is an ordinary app key. After a
revoke, chat fails with the hall's 401 until you `/login
inferguild` again, which mints a fresh key.

You never have to configure the hall by hand — `/login inferguild`
asks for it and remembers it. A hall that is already configured is
used as-is and never overridden, so fixing a wrong hall means
editing the config that carries it. You can also set the hall
yourself in one of three places, in this order: the `inferguild`
block in pi's global `settings.json` (`~/.pi/agent/settings.json`),
the `hall` key in the guild config file
(`~/.config/guild/config.yaml`, optional — the same file the guild
CLI reads), and the `GUILD_HALL` variable. If the guild config carries a `token` (or `tokenfile`),
the login reads the member token from it and asks for nothing at
all. `/v1` is appended when it is absent. The settings block is
configuration, not a secret: no key lives in it.

```json
{
  "inferguild": {
    "hall": "https://your-guildhall.example"
  }
}
```

The older key forms still work, for setups that predate `/login`.
`apiKeyFile` is the path to a file whose contents are an API key.
`apiKey` embeds the key directly in the block, with no separate
file. When both are present, `apiKey` wins. `GUILD_TOKEN` and
`GUILD_HALL` work too, as a fallback for setups that predate
`settings.json` configuration. The settings block wins over the
matching variable, field by field. A key stored by `/login` wins
over all of the ambient forms: pi resolves the stored credential
first, so chat and the model catalog use one key. After
`/logout`, the ambient key takes over again. An `apiKeyFile`
that is unreadable or empty is an error. The provider registers
without a key and does not fall back to a different key. The
error line goes to pi's stderr, and pi's fullscreen TUI hides
it; the visible signal is `/login`'s "not configured" entry.
Run `/login inferguild`, or fix the file. A block that still carries the old `tokenFile` key is
refused by name, not read.

No `hall` anywhere? The extension still registers: `/login`
lists it as not configured, and a first install shows no models.
`/login inferguild` is the door — it asks for the hall and the
member token, mints the key, and remembers the hall. A restored
snapshot still lists its models; picking one fails as not
configured until a key arrives.

## How it works

The extension registers the `inferguild` provider in code, with
auth that `/login` can drive: the login asks for the hall when
none is configured (and writes it back to pi's `settings.json`),
reads the member token from the guild config or asks for it, mints
the app key at the hall's `POST /tokens`, and hands the minted key
to pi's credential store.
The provider hangs a `refreshModels` hook on the catalog. Every
time the model picker opens, pi re-reads `GET /v1/models` and
republishes the catalog, with the same credential chat uses. Each
entry maps: the id verbatim (a row whose id carries a terminal
escape drops — the picker renders the id as raw text, and no
routable id carries one), the hall's label verbatim with the declared
context window appended (`· 256K`; a hall that publishes no window
gets no suffix), rank clamped for pi's search scale, zero cost,
`reasoning` on for models with a reasoning budget hint, and the
context window from `x-guild-context`. Every mapped model declares
`compat` with `maxTokensField: "max_tokens"`. Pi's compat detection
defaults a base URL it does not recognize to the
`max_completion_tokens` alias. The declaration makes pi send the
field the engine reads.

Every successful fetch persists the catalog through pi's models
store. If pi starts with the network off, the extension restores
that snapshot instead, so pi always starts with the last-known
catalog rather than an empty provider. A refresh that fails — the
hall unreachable, the key refused, or the answer not a served set —
restores the same snapshot and then reports the failure: the model
picker states `Could not refresh inferguild` and shows the cached
catalog instead of claiming a refresh that never happened. An
empty served set — no hot nodes — empties the live picker but
leaves the snapshot standing, and is not a failure.

A session that has a stored key but no hall configured (the
config that carried the hall is gone) still restores the snapshot,
and each restored model keeps the base URL it was persisted with —
the address that catalog was actually served from — so chat keeps
working instead of failing on a model with no base URL at all.

The provider disappears from `models.json` entirely: if an
`inferguild` entry is still there, delete it.

## What the picker will not show

Balance, floor, and earnings live in `guild status`. The receipts
log — who served each request — arrives with phase-2 and is not
built yet. The extension is the picker, nothing more.
