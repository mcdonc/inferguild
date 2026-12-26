# The guild CLI

`guild` is one binary with three kinds of command. This page is the
member's map of it.

Every member verb takes `--hall <url>`. You rarely need it: the
config file carries the hall's URL under `hall`, and every verb
reads it there. `--hall` overrides the file for one call, and
`$GUILD_HALL` fills in when the file has no `hall`. A URL with no
port uses the scheme's standard port.

## The config file

The member verbs read one file. It lives at
`~/.config/guild/config.yaml`, or at `$XDG_CONFIG_HOME/guild/config.yaml`.
It holds three keys:

```yaml
hall: https://guildhall.example
token: mtok_...
```

`tokenfile` is the third key. It is the path to a file that holds
your token.

The verbs read the token from `$GUILD_TOKEN`, then the config's
`token`, then its `tokenfile`, then a pipe, then the prompt. An
explicit flag wins over the file. `--config <path>` names another
file.

A config that holds `token` belongs at mode 600. The verbs warn
when it is not.

## Member verbs

| Command          | What it does                                    |
| ---------------- | ----------------------------------------------- |
| `join`           | redeem an invite. The member token prints once. |
| `issue`          | mint an API key for one app. `--label` names it. |
| `revoke`         | revoke one of your API keys by its plaintext.   |
| `address set`    | re-point the club's mail for you.               |
| `tab`            | your balance, floor, entries, and standing.     |
| `status`         | your ledger numbers and this machine's serving state. |
| `leaderboard`    | the guild's one board.                          |
| `fleet`          | the nodes online and the models they serve.     |
| `nodes`          | the machines holding identities on your account. |
| `attach`         | mint this machine's identity and configure the engine. |
| `invite`         | draft, cosign, list, and show invitations.      |

`--json` prints the hall's answer verbatim on `tab`, `leaderboard`,
`fleet`, and `nodes`.

## Serving verbs

| Command  | What it does                                    |
| -------- | ----------------------------------------------- |
| `serve`  | run the daemon.                                 |
| `pause`  | stop club work on this machine. Sticky.         |
| `resume` | start club work again.                          |
| `status` | the ledger numbers and the serving state.       |
| `catalog`| the Book of Rates as your daemon last accepted it. |
| `setup`  | the guided intake: `probe`, `locate`, `check`, `write`, `schema`. |

The serving verbs read the state directory, `~/.local/state/guild`
by default. `--state <dir>` names another.

## Invitations

`guild invite` has five subcommands.

- `draft` writes an invite. It takes the invitee, the mailbox, and
  the reason.
- `pending` lists the drafts waiting for a signature.
- `cosign` signs one. The mint and the mail follow.
- `list` reads the whole chain.
- `show` reads one back.

A member must have been in the guild for a share of its lifetime
to draft or to sign.

## Founder verbs

The founder uses the same binary. The founder's token from
`$GUILD_TOKEN` unlocks the extra acts:

- `guild catalog proposals`, `approve`, and `deny` work the
  proposal queue.
- `guild issue --member <name>` mints a key for another member.
- `guild revoke <member> <label>` revokes one by name, with no
  plaintext.

## Where each story lives

- [Getting an invite](getting-an-invite.md) for `join`.
- [Using the API](using-the-api.md) for `issue` and `revoke`.
- [Checking your balance](checking-your-balance.md) for `tab`.
- [Sharing your GPU](sharing-your-gpu.md) for `attach`, `serve`,
  `pause`, and `resume`.
- [The foyer](the-foyer.md) for `leaderboard` and `fleet`.
- [Leaving](leaving.md) for `nodes revoke`.

Run `guild <command> --help` for every flag.
