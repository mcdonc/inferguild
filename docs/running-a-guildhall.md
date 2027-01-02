# Running a guildhall

This page is the operator's runbook. One trusted member runs the
hall. A small VPS is enough.

## What you need

- A Linux server with a public address.
- A domain name.
- A TLS certificate.
- An SMTP relay, if you want mail.

This page walks a Linux host. Windows builds of the guildhall
binary ship in the release set (#418), but the steps below are
the Linux ones.

## First boot

Run the hall as its own user. Every step below runs as that user,
so the ledger and the key belong to it.

1. Make the user and the state directory, owned by the user:

   ```bash
   sudo useradd --system --home-dir /var/lib/guildhall guildhall
   sudo install -d -o guildhall -g guildhall -m 750 /var/lib/guildhall
   ```

2. Mint the catalog key into it. The private key goes to the file,
   at mode 600. The public half prints to stdout:

   ```bash
   sudo -u guildhall guildhall catalog keygen --output /var/lib/guildhall/catalog.pem
   ```

   Keep the private key in the state directory. Give the public half
   to the members who set up a machine by hand.

3. Mint your own member token. You become the first member when you
   first use it:

   ```bash
   sudo -u guildhall guildhall token issue --member <your-name> \
     --ledger /var/lib/guildhall/ledger.db
   ```

4. Start the hall as the `guildhall` user:

   ```bash
   guildhall --addr 0.0.0.0:443 \
     --tls-cert /etc/guildhall/fullchain.pem --tls-key /etc/guildhall/key.pem \
     --ledger /var/lib/guildhall/ledger.db \
     --catalog-key /var/lib/guildhall/catalog.pem \
     --founder <your-name>
   ```

   Run it under systemd, with `User=guildhall`. The service file is
   yours to write on a plain Linux host.

On NixOS, the `services.guildhall` module writes the unit for you
and owns the directory the same way. [The guildhall CLI](guildhall-cli.md)
lists every flag.

## The state directory

Everything the hall owns lives under one directory. Keep it on the
server's own disk.

- `ledger.db` is the ledger. It is the club's memory.
- `catalog.pem` is the private signing key. Whoever holds it can sign
  the catalog.
- The backups, if you set `--backup-dir`.

Back this directory up. The ledger cannot be rebuilt.

## The economy

Set the assembly's numbers at boot: `--floor`, `--rate`, the three
sweep flags, and `--draw-cap-default`. Change them at an assembly
and restart.

Preview a sweep before you let it run:

```bash
guildhall sweep --dry-run --ledger /var/lib/guildhall/ledger.db
```

## Backups

Set `--backup-dir` and the hall snapshots itself every
`--backup-interval`. Each snapshot is a consistent copy, even under
live writes. It keeps `--backup-keep` snapshots.

Prove a backup before you trust it. The repo has a restore drill:

```bash
make restore-drill
```

## Mail

Without `--smtp-addr`, invite codes fall back to hand delivery.
The sponsor reads the code to the invitee.

With mail on, set `--notify-email` too. The proposal queue, the
verdict mail, and the cosign notices go there.

## Inviting the first members

You are the founder. Your invitations need no second signature
while you hold `--founder`.

1. Draft an invite:

   ```bash
   guild invite draft
   ```

2. The hall mints the code and mails it. Without mail, `guild invite show`
   reads the code to you.

3. The invitee joins at the front page or with `guild join`.

Every member after the first needs two signatures. A member must
have been in for a share of the guild's lifetime to sign. The
`--invite-since` and `--cosign-since` flags set the shares.

When a draft enters the queue, the hall mails every member
eligible to cosign. The mail carries the invitation and the
commands to read and sign it. The cosign mail uses the notify
config. With mail off it sends nothing, and `guild invite
pending` stays the way to hear of drafts.

## On-redeem hooks

`--on-redeem-cmd` configures a command the hall runs after every
successful invite redemption. It lets a deployment wire up side
effects without the hall knowing any particular service. A
deployment might use it to invite new members to a chat service.

The hall passes three arguments, each as its own argv entry:

- `--member NAME`: the member's display name.
- `--email EMAIL`: the invitee's address.
- `--code CODE`: the invite code that just redeemed.

The hall runs the command directly, with no shell. A name or
address carrying shell characters cannot inject. The hook fires on
either redeem path: the signup page and `guild join`. The command
runs once per redeem, after the membership commits. A failing hook
never fails the redeem. The hall logs the outcome. A failure also
logs the command's stderr. Put retries in the command, not the hall.

The boot check refuses a command that is not executable. A typo
fails at startup instead of the first redeem.

## Upgrades

1. Stop the hall.
2. Replace the binary.
3. Start the hall with the same flags.

The ledger migrates on boot. Read the release notes first.

## Watching the club

- `guildhall box --ledger <path>` shows the common box's depth.
- `guildhall member list --ledger <path>` shows every member.
- `guildhall flagged --ledger <path>` shows the review queue.
- `guild catalog proposals` shows the model queue.

Review flagged jobs and proposals regularly.

## The catalog

The catalog starts empty. It fills through the proposal loop:
members attach models, the daemon drafts the entries, and you
approve them.

`guild catalog proposals` shows the queue. Each draft is a member
and a model:

```bash
guild catalog approve <member> <model>
guild catalog deny <member> <model> --reason "<why>"
```

The reason goes to the member. Keep the catalog key private. It is
the club's trust root. The hall derives the public half from this
key and serves it at `/release/guild-engine-signing.pub`. That is
the file `guild attach` pins.

## Next

- [The guildhall CLI](guildhall-cli.md)
- [Assemblies](assemblies.md)
- HACKING.md in the repository holds the restore drill.
