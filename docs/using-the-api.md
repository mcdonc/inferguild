# Using the API

Your apps talk to the guild through the OpenAI-compatible API. The
apps you already use work with it. The computers that answer you
belong to your friends.

## What you need

- The hall's URL. Your invite mail has it.
- An API key.
- A model id from the catalog.

## Get the guild binary

The member verbs come from the `guild` command.
[Getting an invite](getting-an-invite.md) shows the download and
its checksum check. The fetch line also shows on the page after
you join and on the hall's front page. Those one-liners skip the
checksum check. The checksum-checked fetch is the agent recipe,
served at `/guild-recipe` on the hall. If you run an engine and
want to help, [Sharing your GPU](sharing-your-gpu.md)
walks through the same download.

## Mint an API key

Mint one key per app. The label is the app's name, so your tab shows
which app spent what.

```bash
guild issue --label laptop-openai
```

The key prints once. Paste it into the app as the API key for a
custom OpenAI-compatible provider.

The base URL is the hall's URL plus `/v1`:

```
https://guildhall.example/v1
```

## A first request

```bash
curl https://guildhall.example/v1/chat/completions \
  -H "authorization: Bearer $GUILD_KEY" \
  -H "content-type: application/json" \
  -d '{
    "model": "qwen3-32b-q4",
    "messages": [{"role": "user", "content": "hello"}],
    "stream": true
  }'
```

The answer streams back as server-sent events. Set `stream` to
`false` for one JSON object.

## See the models

```bash
curl https://guildhall.example/v1/models \
  -H "authorization: Bearer $GUILD_KEY"
```

The list shows every model a node is serving right now. A model
with no node drops off the list. It returns when a node serves it
again.

## Thinking models

Some models think before they answer. Their label ends in `thinks`.
Thinking uses tokens. Set `max_tokens` with room for the answer.
The gateway sends your `max_tokens` as you set it. A cap too small
for the model's thinking gives an empty reply.

[Choosing a model](choosing-a-model.md) explains the output cap.

## Use pi?

The repo has a provider extension for pi. It adds your guild's
models to pi's model list on its own. See `pi/README.md` in the
repository.

## Keep your keys safe

An API key can spend your tab. It can do nothing else. It cannot
sign in as you, approve a machine, change your account, or read
your balance.

If a key leaks, revoke that one key and mint a new one:

```bash
guild revoke
```

Paste the key at the prompt. Then reconfigure the one app. Nothing
else moves. Your account, your machines, and your other keys
stand.

## Next

- [Choosing a model](choosing-a-model.md)
- [Checking your balance](checking-your-balance.md)
