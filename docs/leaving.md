# Leaving

You can leave the club at any time.

## Before you go

- Revoke your API keys. One by one:

  ```bash
  guild revoke
  ```

- Revoke your node identities. One by one:

  ```bash
  guild nodes
  guild nodes revoke <node-id>
  ```

- Stop the daemon on each machine. Uninstall the `guild` binary.
- Delete your state directory, `~/.local/state/guild`. Delete your
  config file, `~/.config/guild/config.yaml`.

Your engine was never the club's. It keeps running untouched.

## What the hall keeps

The ledger is append-only. Your entries stay. The record of who
helped whom does not change when you leave.

Ask the founder to disable your account. The founder runs:

```bash
guildhall member disable <name>
```

This sweeps you out of the credential stores. A disabled member
frees a slot if the guild is at its cap.

## Your address

Tell the founder if you want your address removed. The hall keeps
the record of the change.

## Next

- [The guild CLI](guild-cli.md)
