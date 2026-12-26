# Absences

The club notices when a machine goes quiet. It mails you once.

## What counts as absence

- Your node disconnects and stays away.
- A model you serve vanishes while your node stays up.

A paused node is not absent. It keeps advertising. **Pause is
presence.**

## The mail

The hall checks on a timer. A node quiet for seven days mails its
owner once. One mail per quiet spell. One per day at most.

The founder gets a mail too. A cataloged model with no serving
node for three days mails the founder once.

## Pausing is normal

Going away? Pause first:

```bash
guild pause
```

You will get no mail. The club checks silence, not pause.

## Come back

```bash
guild resume
```

## Next

- [Sharing your GPU](sharing-your-gpu.md#pause-and-resume)
