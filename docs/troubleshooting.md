# Troubleshooting

## No answer, or a long wait

**No node serves the model right now.** `GET /v1/models` lists only
the models a node is serving. Pick one from the list. A model that
dropped off returns when a node serves it again.

**Every node is busy.** The hall queues your request. Wait.

## A 401

**Your API key is wrong or revoked.** Mint a new one with `guild
issue --label <app>`. Update the one app.

**You sent your member token to the OpenAI route.** That route
needs an API key, not your member token.

## A 403 on a founder route

Your token is a plain member token. Only the founder's token opens
the proposal queue and the member mints.

## A 402

Your balance is at the floor, or the request's worst case would
take you past it. The refusal states the worst case.

- Send a smaller `max_tokens`.
- Serve for a while. [Sharing your GPU](sharing-your-gpu.md).
- Ask the assembly for a draw cap, if the common box has depth.

## An empty reply

**A thinking model with a small `max_tokens`.** The thinking used
the whole cap. Send a bigger cap. [Choosing a model](choosing-a-model.md)
explains.

## Your daemon will not attach

**The engine URL refuses.** Your engine may demand an API key. Name
it with `--engine-api-key-env <VAR>`. The daemon records `$VAR` in
the attach config and stamps it on every engine call. An open
engine needs nothing.

**The model has no container.** Every model needs `--container`,
`--path`, and `--quant`. `--context` is read from your engine when
it states one. [Sharing your GPU](sharing-your-gpu.md) has the
table.

**The weights fail the check.** The daemon checks every file
against the signed entry. A mismatched folder means the model never
serves. The journal says which file.

**Ollama.** Ollama cannot attach today.

## Your node never becomes active

**The health probe gets a 404.** The daemon probes `/health` by
default. Some engines answer health at another path: K8s-based
engines answer `/healthz`. Attach with `--health-path /healthz`.
[Sharing your GPU](sharing-your-gpu.md) has the details.

## Your model is not in the offer

The founder has not blessed it yet. `guild status` shows the
state. [Model proposals](model-proposals.md) explains.

## You got an absence mail

Your node was quiet for seven days. Resume it with `guild resume`,
or pause it on purpose and the mail stops. [Absences](absences.md)
explains.

## `guild` cannot find the hall

Put the hall's URL in your config file, under `hall`:

```yaml
hall: https://guildhall.example
```

Every verb reads it there. `--hall <url>` overrides the
file for one call. `$GUILD_HALL` fills in when the file has no
`hall`.

## Your config warns about its mode

A config that holds `token` belongs at mode 600:

```bash
chmod 600 ~/.config/guild/config.yaml
```

## Ask a person

Your sponsor can read your invite details and your node state. The
founder can see the ledger and the review queue.
