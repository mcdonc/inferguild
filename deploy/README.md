# The Book of Rates

The catalog is the founder-curated price list the guildhall signs
and publishes. Nodes receive it as `catalog.update` (PROTOCOL §4);
an edit reaches connected nodes without a guildhall restart: the
service watches the file and re-signs on change.

The catalog starts from scratch (#195): a fresh hall runs with
version 1 and no models. Entries are not carried over from an old
file and are not written by hand ahead of the members — they
arrive through the proposal loop below, and the founder blesses
each one into the signed document.

## Where the catalog lives

Five entries, and two of them think. `glm-4.7-flash` is an
interleaved reasoner: it spends hundreds of tokens in
`reasoning_content` before any user-visible answer (~700 measured
for one sentence). Its entry carries the thinking flag and an
output cap (#236): `reasoning` marks it on `/v1/models` as
`x-guild-reasoning`, and `max_output_tokens` (32768) names the
ceiling a client sends as `max_tokens`. A cap that leaves no room
for the answer buys an empty reply at full price — the engine stops
at length with the whole budget spent thinking.
`qwen4-35b-a3b-iq4r-v4-df2`
thinks too (measured thinking runs ~80 tokens for a one-line ask
but 256+ for ordinary prompts, so the cap has to clear the thinking
plus the answer).
The other three are
straight instruct models: no flag, no cap. The gateway meters
every token either way, and `reasoning_content` bills like content —
the cap exists so the metered tokens produce an answer, not silence
the client never asked to read. Licenses: Apache-2.0 (the Qwen
pair), the Llama community license (the Meta model).

After the first boot the state copy is the source of truth. The
repo holds no production catalog anymore: the committed
`deploy/catalog.json` is gone, and `dev/catalog.json` stays only
as the test fixture. An operator who wants a backup policy
commits the hall's blessed copy somewhere themselves.

Two options steer the shape:

- `catalogSeedFile`: the bootstrap content, copied into the state
  copy exactly once. A flake-input store path works — it is read
  one time. Leave it unset to start from scratch.
- `catalogFile`: pins the live file at a given path instead of the
  state copy. The module seeds nothing there, and an approve
  merge into a path the service cannot write (a `/nix/store`
  path, for one) fails loudly at the merge. This is the
  immutable-input discipline, kept for operators who want it.

Both require `catalogKeyFile`: the seeded catalog is served
signed, and nothing republishes without the key.

## Deploying

On the module, the scratch start is the default — name the key,
and everything else follows:

```nix
services.guildhall = {
  enable = true;
  catalogKeyFile = "/var/lib/guildhall/catalog.pem";
};
```

The first boot seeds `/var/lib/guildhall/catalog.json` empty, the
watch signs version 1, and `/v1/models` serves the honest empty
list until the first blessing lands.

To carry an existing catalog across instead, name it as the seed —
any JSON document the operator holds, a store path included:

```nix
catalogSeedFile = "/srv/guildhall-bootstrap/catalog.json";
```

By hand, the same shape is two flags:

```
guildhall catalog keygen -o keys/catalog.pem   # once; 0600
guildhall --catalog /var/lib/guildhall/catalog.json \
  --catalog-key keys/catalog.pem ...
```

## Prices and tiers

Prices are the founder's assembly (DESIGN: catalog changes are
assembly actions): integer groats per 1,000 tokens, the out half
at twice the in half. An entry can carry two per-entry knobs the
proposal flow takes from the draft or the founder sets at the
bless: `max_output_tokens` names the ceiling a client may send as
`max_tokens` (#236 — the entry owns the output budget), and the
thinking flag with its minimum-thinking hint keeps a budget under
the thinking floor from buying an empty answer. Tier floors follow #61's shape, and a tier
no node can serve is a model `/v1/models` advertises and nobody
can answer — bless a tier only when a connected node can hold it.
A measured serving band that disagrees with the table is a
catalog edit, not a code change.

## Intake: entries arrive as proposals (#119)

A new entry no longer starts with the founder's CLI and a hash
pasted over chat. A member's daemon measures its own weights and
sends `model.propose` (PROTOCOL §11); the draft lands in the hall's
queue with every technical field pre-filled. The founder reads the
queue, adds the two fields that are guild policy — tier and price,
with defaults derived from the draft's claims — and blesses it:

```
guild catalog list                                     # the current price list
guild catalog proposals
guild catalog approve <member> <model>                # defaults
guild catalog approve <member> <model> --tier t2 --price 2:4
guild catalog deny <member> <model> --reason "..."
```

`guild catalog list` renders the hall's accepted snapshot — the
price list the founder is blessing into — with the same fields the
member-side `guild catalog` prints from the daemon's persisted
copy. `--json` carries the whole signed shape.

Approval merges the draft into the hall's catalog file — the
state-dir copy on the module (#195) — as a new version, and the
watch re-signs and republishes: the same file, the same key, no
hand-written numbers, no rebuild. The proposing node re-hashes its weights
against the now-signed entry and serves after the next
`catalog.update`. A deny records the reason in the ledger and the
member's model simply stays out of the offer.

Two rules the founder keeps in mind. A proposal requires a
container and a path, so every blessed entry is hash-rung eligible
from birth. And a collision — a proposal whose bytes disagree with
a cataloged id, or two members proposing one id differently —
refuses the approval: resolve by deny, or bless under a namespaced
id with `--as`. Nothing routes without the signature; the queue
never blesses itself.

The founder still writes entries by hand when a model should exist
before any member serves it (a mirror URL, an answer key, per-rung
rates): the file is the same file, and proposals never remove that
path.

## The tripwire: the local engine rule (#123)

The intake carries one allow rule, and it ships in the build. The
daemon refuses a remote engine url at config load. A url whose
host is not local (loopback, an RFC1918 or unique-local address,
link-local) stops the daemon with the honest error. A genuinely
remote engine needs an exception: `--allowed-hosts FILE` reads a
file whose `engine_host_exceptions` array allows one host per
entry. The flag is optional; the rule stands without it.

The rule stops the honest accidents: a pasted subscription url, an
engine on someone else's box. A shim on the member's own loopback
is deliberate fraud on hardware the guild never controls. The
plausibility ceiling (#36) and the admission floor (#62) are its
economic answer: a forwarded model answers too fast for its tier
and earns nothing. The founder's approval is the rest.

## The doorbell: pending blessings email the founder (#121)

The queue above is pull: the founder reads it when they think of
it. A waiting draft deserves push. Start the hall with
`--notify-email founder@your.domain` and every queued proposal
emails the founder one notice: who proposed what, the claimed
quant and context, the measured files with their digests, and the
approve line.

```
Subject: inferguild: catalog blessing pending — daemon / qwen3-14b-q4

A catalog proposal waits for your blessing.

  member     daemon
  node       n_daemon
  model      qwen3-14b-q4
  container  gguf
  quant      q4_k_m
  context    32768

Bless it:
  guild catalog approve daemon qwen3-14b-q4
```

The real mail also carries the engine, the per-file digests with
sizes, the whole set's digest, and the deny line.

Three flags govern the mail, all empty by default:

- `--notify-email ADDR`: the founder's inbox. Empty keeps hall
  mail off. Nothing sends and nothing logs at boot. The member
  verdict mail (#126) uses the same switch.
- `--notify-from ADDR`: the From: header. Empty sends From the
  inbox itself.
- `--smtp-addr HOST:PORT`: the relay. Empty falls back to
  `127.0.0.1:25`, the loopback MTA on the hall's own host. The
  invite mail (#117) sends over this relay when `--smtp-from`
  names its sender. Without that sender, mints fall back to
  hand-delivery. The founder's notices, the absence doorbell
  (#122), and the verdict mail (#126) all send over this relay.

The mail is a doorbell, not a workflow. The queue stays the
source of truth: the proposal is durable before the mail
composes. A failed send costs one warning line in the hall's log.
A hung relay fails inside a 40-second bound (a 10-second connect
timeout plus a 30-second session budget), the same one warning line. A
missed doorbell delays a blessing. It never loses
one.

A re-proposal rings the bell again: each arrival sends one mail,
and the queue still holds one row per member and model. A proposal
whose model id carries a line break cannot travel in a subject
header. The send refuses, the warning line carries the member and
model, and the queue still lists it.

The NixOS module exposes the same three knobs:
`services.guildhall.notifyEmail`, `notifyFrom`, and
`smtpAddress`.

## The verdict mail: the outcome emails the member (#126)

The doorbell tells the founder a draft waits. The verdict mail
tells the member how the draft ended. The same three flags carry
it; there is nothing to configure. When the founder approves, the
hall emails the member at the address on file:

```
Subject: inferguild: blessed — qwen3-14b-q4

Your catalog proposal is blessed.

  member     daemon
  model      qwen3-14b-q4
  tier       t3
  price      3 in / 6 out groats per K-token

There is nothing for you to do. The approval signed the catalog;
your node receives the update, re-hashes its weights against the
signed entry, and starts serving on its own.

Where to look: guild status shows the model arrive with the next
catalog update, and the front door's Book of Rates carries the
entry.

This mail is a notice, not a workflow. The ledger holds the
verdict; a missed mail costs a confused afternoon, never a lost
blessing.
```

When the founder denies, the reason travels with the verdict:

```
Subject: inferguild: not blessed — qwen3-14b-q4

Your catalog proposal was denied.

  member     daemon
  model      qwen3-14b-q4

The founder's reason:

  that id names a model the guild does not stand behind

Three doors from here:

1. Serve a model the catalog already carries. No blessing is
   needed; your node advertises it on its own.
2. Fix what the reason names and re-propose. Once the corrected
   model is served, your daemon sends the proposal again, and the
   founder sees a fresh draft.
3. Let the denial stand. Your node and your account keep working;
   only this model stays out of the Book of Rates.

This mail is a notice, not a workflow. The ledger holds the
verdict, and guild status shows the honest state: until a model
is blessed, it is not in the offer.
```

The deny itself is one line, and the reason is required:

    guild catalog deny <member> <model> --reason "..."

A denied proposal leaves the queue and lands in the ledger with
its reason. The mail repeats that reason verbatim. Nothing else
changes for the member: the node keeps working, and only the
denied model stays out of the Book of Rates.

The verdict is one mail. Proposals are rare, so there is no
digest, no debounce, and no cap. Two silences are normal. A
member with no address on file gets no mail; the hall logs one
line, and the verdict stands. (The founder is that member today;
`guild address set` records one and ends the exception.) A dead relay
costs one warning line. The queue, the ledger, and the signed
catalog are the truth; a missed mail costs a confused afternoon,
never a lost verdict.

The record is also pull. `guild status` reads the ledger's
events, where the approve and the denial with its reason both
land.

## The absence doorbell: quiet nodes email their owner (#122)

The hall sweeps its registry on a timer and mails when a quiet
spell crosses its hold. Three states, three postures. Probe pause
never notifies: a paused node keeps advertising its models, so the
sweep reads it as presence. A node gone quiet mails its owner:
either its session is gone, or a cataloged slot vanished while the
node stayed up. A cataloged model with no serving node mails the
founder: the catalog promises the model, and no connected node
advertises it.

The holds are flags on the guildhall:

    --absence-owner-after 168h   # default: 7 days; 0s disables owner mail
    --absence-model-after 72h    # default: 3 days; 0s disables founder mail
    --absence-sweep 15m          # the check's cadence

The owner mail carries one line per quiet node or vanished slot,
and at most one mail reaches a member per UTC day, whatever fires.
The founder mail carries the model, the day it went unanswerable,
and the last serving node. It rings once per quiet spell, and no
cap applies to it.

A spell rings once. The episode opens when the condition crosses
its hold and closes when the subject reappears: the node
reconnects, the slot returns to the advertisement, or a serving
node comes back. Recurrence needs another full hold of a fresh
spell. The episode and its mail live in the ledger's absence
tables, so a restart loses nothing: an episode the daily cap held
overnight still sends the next day.

The mail is a doorbell, not a workflow. The registry and the
absence tables are the truth. A dead relay costs one warning per
failed send, and the sweep retries on its next tick. The owner
mail uses the same three flags as the founder's notices
(--notify-email, --smtp-addr, --smtp-from); a hall with no inbox
configured sweeps nothing.

Two silences are normal. A node the hall cannot name an owner for
— revoked, or linked before bindings existed — never rings an
owner; its rows only feed the founder's clock. And a hall
upgraded with already-quiet nodes hears nothing until each node
returns once and goes quiet again: the clock starts at the first
observation, and the first mail says the true day.

## API keys (#133)

The OpenAI surface authenticates API keys, one per app. The keys
live in the ledger (#232), so the hall needs no store file at
boot. The member mints one token per app, with their member token:

```
guild issue --label "laptop-openai"
```

The token prints once; the ledger holds its hash, never the
token. The label is the app's name, and it is required: the
ledger's metering row and the guildhall's dispatched-request log
carry it, so a leak is attributable to the app that held the
credential.

Revoke one app without touching the rest, by name — the founder
holds no plaintext to revoke by:

```
guild revoke alice laptop-openai \
  --hall https://your-hall.example.org
```

The revocation takes effect at the app's next request. The member
token, the account, and the member's other API keys are untouched. A
leaked token costs one revoke, one re-issue by the member, and one
app reconfigured. To cut a member off entirely — key, tokens, and
linked node — see `guildhall member disable`.

The member token never authenticates `/v1`. It drives the member API:
links, address, API keys, the tab (#157; #158 retracted the
pages, and the CLI is the only member act). An API key can do
one thing: spend the member's groats on completions.

The keys live in the ledger (#232), so the module names no store:
`services.guildhall.apiKeysFile` is only an optional seed for a
pre-#232 JSON store, read once and never again.

## Ledger backups (issue #56)

The ledger is money, so it survives disk death. Start the guildhall
with `--backup-dir /var/lib/inferguild/backups` and it snapshots
itself: a nightly `VACUUM INTO` (the `--backup-interval`, one day by
default) writes a consistent copy of the store to a timestamped file.
The copy is correct even while requests append to the journal. No
second process or timer is involved. The guildhall creates the
directory at boot if it is missing (0700) and refuses to boot if it
cannot write there. A directory that already exists is left as it
is, so check its permissions when you make it by hand. The first snapshot runs at boot, and the interval ticks after.

Retention keeps the newest `--backup-keep` snapshots (14 by default)
and prunes the rest after each snapshot. The newest snapshot always
survives a prune. Files in the backup dir whose names do not parse as
snapshot names are never pruned and never counted.

The snapshot is one plain SQLite file. The off-host copy is the
operator's existing tooling: a cron line is the whole setup.

```
17 3 * * * rclone copy /var/lib/inferguild/backups remote:guildhall-ledger
```

The guildhall writes and prunes the local snapshots. Moving them off
the VPS is the cron's job. `scp` works the same way. A failed
snapshot is logged and the guildhall keeps serving. Phase 0 has no
alarm path. Watch the log the way the guild's other logs are
watched.

A backup that has never been restored is a rumor, not a backup, so
the restore path is tested, not described. `make restore-drill` seeds
a store, snapshots it, restores the snapshot into an empty
directory, checks every balance against a journal replay, and serves
the account surface from the restored store. CI runs the same drill
on every push.

Run the target by hand before trusting a backup. For a real restore,
start from an empty data dir: the dead store's `-wal` and `-shm`
files must not sit beside the restored file. Copy the latest snapshot
onto the ledger's path and start the guildhall with `--ledger` on it
again.
