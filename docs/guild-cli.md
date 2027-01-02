# The guild CLI

`guild` is one binary with three kinds of command. This page is the
member's map of it.

Every verb that talks to the hall finds its URL the same way.
`--hall <url>` wins for one call. Next is the config file's `hall`
key, then `$GUILD_HALL`, then the dev hall. A URL with no port uses
the scheme's standard port. `serve`, `status`, and `attach` also
take `--state`, the daemon's own state directory. `serve` connects
to the hall's `/node` socket: it derives the URL from the base,
http to ws and https to wss.

## The config file

Every verb that talks to the hall reads one file. It lives at
`~/.config/guild/config.yaml`, or at `$XDG_CONFIG_HOME/guild/config.yaml`.
It holds three keys:

```yaml
hall: https://guildhall.example
token: mt_...
```

`tokenfile` is the third key. It is the path to a file that holds
your token.

The verbs read the token from `$GUILD_TOKEN`, then the config's
`token`, then its `tokenfile`, then a pipe, then the prompt. An
explicit flag wins over the file. `--config <path>` selects another
file.

A config that holds `token` belongs at mode 600. The verbs warn
when the file is not owner-only.

## Member verbs

| Command          | What it does                                              |
| ---------------- | --------------------------------------------------------- |
| `join`           | redeem an invite. The member token prints once.           |
| `issue`          | mint an API key for one app. `--label` is the app's name. |
| `revoke`         | revoke one of your API keys by its plaintext.             |
| `address set`    | re-point the club's mail for you.                         |
| `tab`            | your balance, floor, entries, and standing.               |
| `leaderboard`    | the guild's one board.                                    |
| `box`            | the common box's depth — the club's account.              |
| `fleet`          | the nodes online and the models they serve.               |
| `members`        | the guild's current members — names and who vouched.      |
| `nodes`          | the machines holding identities on your account.          |
| `catalog list`   | the hall's accepted Book of Rates.                        |
| `catalog delist` | pull a model out of the Book of Rates (yours; the founder's: any). |
| `attach`         | mint this machine's identity and configure the engine.    |
| `invite`         | draft, pending, cosign, list, and show invitations.       |

`--json` prints the hall's answer verbatim on `tab`, `leaderboard`,
`box`, `fleet`, `members`, `nodes`, and `catalog list`.

## Serving verbs

| Command   | What it does                                                                |
| --------- | --------------------------------------------------------------------------- |
| `serve`   | run the daemon.                                                             |
| `pause`   | stop club work on this machine.                                             |
| `resume`  | start club work again.                                                      |
| `status`  | the ledger numbers, the serving state, and each model's rung. `--hall <url>` for the hall. |
| `catalog` | the Book of Rates as your daemon last accepted it.                          |
| `setup`   | the guided intake: `probe`, `write`, `schema`.                      |

The serving verbs read the state directory, `~/.local/state/guild`
by default, or `$XDG_STATE_HOME/guild` when that variable is set.
`--state <dir>` selects another. Serve and status also read the
config file's `hall`, the way the member verbs do.

## Invitations

`guild invite` has five subcommands.

- `draft` writes an invite. It takes the invitee, the mailbox, and
  the reason.
- `pending` lists the drafts waiting for a signature.
- `cosign` signs one. The mint and the mail follow.
- `list` reads the whole chain.
- `show` reads one back.

A member must have been in the guild for a share of its lifetime
to draft or to sign. The hall's `--invite-since` and
`--cosign-since` flags set the shares.

A draft mails every member eligible to cosign. The mail carries
the invitation's id, sponsor, invitee, mailbox, and reason, and
the two commands that read and sign it. A hall with mail off
sends nothing, and `pending` stays the way to hear of drafts.

## Founder verbs

The founding cohort uses the same binary. A founder's member token
unlocks the extra acts. The hall knows the founder as the
`--founder` name or the ledger's founding-cohort mark:

- `guild catalog proposals`, `approve`, `deny`, and `list` work the
  proposal queue and the catalog.
- `guild issue --member <name>` mints a key for another member.
- `guild revoke <member> <label>` revokes one by name, with no
  plaintext.
- `guild member elevate`, `opt-out`, `opt-in`, and `draw-cap` carry
  the assembly's decisions: the late founding-cohort elevation, the
  sweep exemption and its end, and the per-cycle draw cap. Each
  takes `--reason`, recorded verbatim in the member's history.
- `guild gift <from> <to> <amount>` moves groats between members.
  The hall's own `--floor` gates the giver; `--note` carries the
  journal entry's one-liner.

## Where each story lives

- [Getting an invite](getting-an-invite.md) for `join`.
- [Using the API](using-the-api.md) for `issue` and `revoke`.
- [Checking your balance](checking-your-balance.md) for `tab`.
- [Sharing your GPU](sharing-your-gpu.md) for `attach`, `serve`,
  `pause`, and `resume`.
- [The foyer](the-foyer.md) for `leaderboard` and `fleet`.
- [Model proposals](model-proposals.md) for `catalog delist`.
- [Leaving](leaving.md) for `nodes revoke`.

Run `guild <command> --help` for every flag.
