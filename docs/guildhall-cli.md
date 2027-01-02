# The guildhall CLI

`guildhall` is the club's server. Run with no subcommand, it is
the daemon. The subcommands are one-shot acts for the operator.

The members' HTTP acts live in the `guild` command. See [The guild
CLI](guild-cli.md).

## The daemon

```bash
guildhall --addr 0.0.0.0:443 --tls-cert fullchain.pem --tls-key key.pem \
  --ledger /var/lib/guildhall/ledger.db --catalog-key /var/lib/guildhall/catalog.pem
```

A YAML config file can carry the settings instead: `--config
<path>`. An explicit flag wins over the file.

### Where it listens

| Flag          | Default            | What it is                     |
| ------------- | ------------------ | ------------------------------ |
| `--addr`      | `127.0.0.1:8093`   | the listen address             |
| `--tls-cert`  | none               | the TLS certificate chain, PEM |
| `--tls-key`   | none               | the TLS private key, PEM       |
| `--link-base` | `http://<addr>`    | the public base URL for links  |

With both TLS flags, one listener serves https and wss. Without
them, put a reverse proxy in front.

### The economy

| Flag                   | Default | What it is                                                           |
| ---------------------- | ------- | -------------------------------------------------------------------- |
| `--floor`              | -100    | the floor, in groats, for members with no row                        |
| `--rate`               | 1       | groats per thousand tokens                                           |
| `--sweep-interval`     | 24h     | how often the common box is fed                                      |
| `--sweep-slice-bp`     | 100     | the share of each surplus that is swept, in basis points (100 is 1%) |
| `--sweep-keepback`     | 0       | groats kept exempt from the sweep                                    |
| `--draw-cap-default`   | 0       | the draw cap, in groats, per sweep interval                          |
| `--max-tokens`         | 2048    | the worst case a request with no `max_tokens` is priced at           |
| `--max-tok-s`          | 1e6     | the tokens-per-second ceiling for uncataloged models (0: unjudged)   |

The assembly sets these numbers. The hall executes.

### The club

| Flag                | Default       | What it is                                                             |
| ------------------- | ------------- | ---------------------------------------------------------------------- |
| `--guild-name`      | `inferguild`  | the name on the front page                                             |
| `--founder`         | none          | the member who acts as founder                                         |
| `--max-members`     | 0             | the most enabled members. 0 is no cap.                                 |
| `--auth`            | true          | Bearer API keys on the OpenAI surface                                  |
| `--invite-since`    | 10            | the share of guild lifetime a member needs to draft an invite, percent |
| `--invite-max-wait` | 2160h         | the most a member ever waits to draft                                  |
| `--cosign-since`    | 50            | the share of guild lifetime a member needs to sign                     |
| `--cosign-max-wait` | 4320h         | the most a member ever waits to sign                                   |
| `--on-redeem-cmd`   | none          | a command the hall runs after a redeem (#573), passing the member, the email, and the code as argv entries |

### Mail

| Flag              | What it is                                       |
| ----------------- | ------------------------------------------------ |
| `--smtp-addr`     | the SMTP relay, as `host:port`                   |
| `--smtp-from`     | the address invite mail sends from               |
| `--notify-email`  | the founder's inbox for notices                  |
| `--notify-from`   | the address founder mail sends from              |

Without SMTP, invite codes fall back to hand delivery.

The verdict mail and the cosign notices go over the notify
transport. A hall with `--notify-email` unset mails neither, and
the queues stay the record.

### Absences

| Flag                     | Default | What it is                           |
| ------------------------ | ------- | ------------------------------------ |
| `--absence-sweep`        | 15m     | how often the hall checks            |
| `--absence-owner-after`  | 168h    | the quiet hold that mails an owner   |
| `--absence-model-after`  | 72h     | the hold that mails the founder      |

Zero disables a mail.

### Challenges

| Flag                   | Default  | What it is                                    |
| ---------------------- | -------- | --------------------------------------------- |
| `--challenges`         | none     | the probe file                                |
| `--challenge-interval` | 1h       | how long one answer stays fresh               |
| `--challenge-rotate`   | 24h      | how often the set id rotates                  |
| `--assurance-floor`    | declared | the dispatch floor, `declared` or `challenge-verified`, a node's model must meet to route |

Challenges need `--catalog-key`.

### Storage

| Flag                | Default | What it is                                  |
| ------------------- | ------- | ------------------------------------------- |
| `--ledger`          | none    | the SQLite ledger                           |
| `--catalog`         | none    | the founder-curated catalog file            |
| `--catalog-key`     | none    | the ed25519 key that signs the catalog      |
| `--release-dir`     | none    | the staged release files                    |
| `--backup-dir`      | none    | where nightly snapshots go. Empty is none.  |
| `--backup-interval` | 24h     | time between snapshots                      |
| `--backup-keep`     | 14      | snapshots kept                              |

Three flags seed the pre-#232 credential files into the ledger:
`--node-tokens`, `--member-tokens`, and `--api-keys`. The seed lands
once.

## One-shot acts

Each reads the ledger directly. `--ledger <path>` is required.
`catalog keygen` is the exception. It takes `--output <path>` and
never opens the ledger.

| Command                                         | What it does                                     |
| ----------------------------------------------- | ------------------------------------------------ |
| `catalog keygen`                                | mint the catalog's ed25519 signing key           |
| `token issue --member <name>`                   | mint a member token, or repair one               |
| `member list`                                   | one line per member, the founding cohort tagged  |
| `member disable <name>`                         | sweep a member out of the credential stores      |
| `member elevate <name> --reason "<why>"`        | record a late founding-cohort elevation          |
| `member opt-out <name> --reason "<why>"`        | exempt a member from the sweep                   |
| `member opt-in <name> --reason "<why>"`         | end the exemption                                |
| `member draw-cap <name> <cap> --reason "<why>"` | set the per-cycle draw cap                       |
| `sweep --dry-run`                               | preview the sweep with the books open            |
| `sweep --day YYYY-MM-DD`                        | backfill a missed day                            |
| `box`                                           | the common box's depth                           |
| `gift`                                          | move groats between members                      |
| `leaderboard`                                   | the board, read from the ledger                  |
| `flagged`                                       | the review queue of flagged jobs                 |
| `reverse`                                       | reverse a flagged job's credit                   |

The assembly's reason is recorded verbatim. The hall can stay up
while you run one.

`sweep` also takes `--interval`, `--slice-bp`, and `--keepback`, the
sweep's numbers for this run. `gift` takes `--note` for the journal
entry and `--floor` for a giver with no floors row. Run
`guildhall <command> --help` for every flag.

## Next

- [Running a guildhall](running-a-guildhall.md)
- [The REST API](rest-api.md)
