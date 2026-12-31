# Sharing your GPU

You can offer your machine's idle hours to the club. This page is
for the member who has a computer with a graphics card.

Helping is optional. You might never do it.

## What you need

- A Linux machine, an Apple Silicon Mac, or a Windows machine. An
  Intel Mac cannot serve.
- An AI server you already run. vLLM, Radiance, and llama-server
  work. Ollama cannot attach today.
- The `guild` binary. [Getting an invite](getting-an-invite.md)
  shows the download.
- Your member token, in the config file or `$GUILD_TOKEN`.

## What helping means

You run one small background program on that machine. It is the
**daemon**. The same `guild` binary carries it.

The daemon connects to the hall. It answers other members'
requests through your AI server. Your tab earns credit.

Your AI server stays yours. The daemon never starts, stops, or
updates it. It never converts your models. It meters the club's
work and honors `guild pause`.

## Attach your engine

One command takes a bare machine to a serving node:

```bash
guild attach \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b \
  --container gguf --path /srv/models/qwen3-32b \
  --quant q4_k_m --context 32768 --hall https://guildhall.example
```

Each flag is a fact about your model:

- `--engine-url` is where your AI server listens.
- `--model` is the model id.
- `--container` is the format your engine loads. The table below
  helps.
- `--path` is the folder that holds the weights.
- `--quant` is the quantization.
- `--context` is the context window. Omit it and the daemon reads
  it from your engine when the engine states one.

The command mints this machine's identity. It writes the engine
config. It pins the club's catalog key. Nothing here needs root.
The daemon runs as you.

Run `guild attach` once per model. A re-run keeps the models
already in the config. Each model keeps the URL its run named. A
run whose `--engine-url` differs from the config's shared URL
writes that model's own URL. One machine can serve models from
several engine processes this way. The node carries one engine
label in its advertisement, so the processes should run the same
engine software.

### Which container is mine

Declare what your engine loads.

| Engine                    | Container      |
| ------------------------- | -------------- |
| llama-server, llama-swap  | `gguf`         |
| vLLM, oMLX                | `safetensors`  |
| ExLlamaV2                 | `exl2`         |
| ExLlamaV3                 | `exl3`         |
| vLLM, TensorFold (NVFP4)  | `nvfp4`        |
| Radiance                  | `rad`          |

Ollama cannot attach today.

A single-file format (gguf, rad, a bare safetensors file) in a
weights directory that holds two of them (an old model's weights
left beside the new one) needs the `file` fact: the bare name of
the container the engine loads, inside the path. Without it the
lane refuses, since which one the engine loads is not guessable.
Index-based sets already name their shards, so `file` does not
apply to them. `setup write` and `setup check` take the same
`--file` flag.

### Let the daemon find the facts

The `guild setup` verbs find the facts for you:

1. `guild setup probe --engine-url <url>` asks the engine what it
   serves.
2. `guild setup locate --id <id>` finds the weights on this
   machine.
3. `guild setup check --container <c> --path <dir>` reads the
   folder and counts the bytes.

Then attach with the four facts.

## Appliance boxes

Not every box can run the `guild` software. For instance, an Olares One
serves models through an OpenAI-compatible endpoint. It is managed only
through its web UI. You cannot install the daemon on it.

The daemon does not need to live on the box. Run it on another
machine that can reach the box. A laptop or a Pi on the same
network will do. Point `--engine-url` at the box. The box stays
untouched.

The example points at `toaster.local`, the mDNS name the box advertises
on your network. Plain DNS cannot resolve such names. The
daemon asks the mDNS group for it (#522) before the name server, and
connects to the address the box answers from.

Attach the box's models without `--path` and `--container`. There
are no local weights to hash. The club takes the box's word that it
serves the model.

```bash
guild attach \
  --engine-url http://toaster.local:8080 \
  --model qwen3-32b \
  --quant q4_k_m \
  --context 32768 \
  --gpu-name "Radeon 780M" \
  --gpu-backend vulkan \
  --gpu-memory-model unified \
  --hall https://guildhall.example
```

The daemon cannot see the box's hardware. Left alone, it would
label your node with the machine it runs on: the laptop's GPU, not
the box's. So this lane makes you declare the box's GPU. The name,
backend, and memory model always go out. Add `--gpu-vram` when you
know the box's VRAM. Without it the VRAM fields stay zero.

The memory model is `discrete` or `unified`. A box that shares one
pool of memory between CPU and GPU is `unified`.

Give the guild the box's address without `/v1`. The daemon appends
the rest of the path itself.

The model still needs the founder's blessing. The founder's queue
shows the proposal, and it carries no files: just the declared
facts. The box's gpu goes out in the node's advertisement, not the
proposal.

`guild status` shows the model with its rung. A box's model says
`declared` there.

## An engine that asks for a key

Some engines demand a credential. A key-protected engine answers
401 without one, and the node never advertises. Tell the daemon
where the key lives with `--engine-api-key-env <VAR>`:

```bash
guild attach \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b \
  --container gguf --path /srv/models/qwen3-32b \
  --quant q4_k_m --context 32768 \
  --engine-api-key-env LLAMA_KEY \
  --hall https://guildhall.example
```

The daemon records `$LLAMA_KEY` in the engine config, never the
secret itself. It resolves the variable when it loads the config.
Then it stamps the key as `Authorization: Bearer` on every engine
call. An unset variable refuses the boot.

You can also write the key into the config by hand. A top-level
`api_key` covers every model. A model may carry its own `api_key`
for a process that demands a different key. A value is an
environment variable (`$LLAMA_KEY`) or the literal key.
`api_key_file` is a path whose contents are the key. At the same
level `api_key` wins over `api_key_file`. A model's own entry wins
over the top-level one.

Auth is a property of the engine process, like the port: one URL,
one key. Two models on one URL that resolve to different keys
refuse the boot.

The key stays on the node. It appears in no advertisement, no
proposal, and no guildhall store.

## An engine that answers health somewhere else

The daemon probes `GET /health` by default. Some engines answer
health at a different path. Olares One apps are based on K8s, and
they answer `/healthz` while `/health` is a 404. A node whose engine
answers only `/healthz` never goes active.

Name the path with `--health-path`:

```bash
guild attach \
  --engine-url http://olares-box.local \
  --model qwen3-32b --quant q4_k_m --context 32768 \
  --health-path /healthz \
  --hall https://guildhall.example
```

The daemon records the path as `health_path` in the engine config
and probes it instead of `/health`. The path joins the engine's URL.
It must start with `/` and carry no whitespace, control character,
query, or fragment. One path covers every endpoint the config probes,
including a model's own URL. `setup write` carries the same flag. A
re-attach run that states a different path replaces the recorded one
and notes the change.

## Start the daemon

The attach command prints the line to run. For an https hall it
looks like this:

```bash
guild serve --hall https://guildhall.example --state ~/.local/state/guild
```

The state directory holds the identity, the engine config, and the
pinned key. Run the daemon under systemd so it starts at boot.

## How much the daemon takes

The daemon takes at most as many jobs at once as your engine
reports it can run. The rest are turned away. The hall routes
them to another machine when one serves the same model, and
otherwise the client is told to retry later.

Your engine's running concurrency is the number. Radiance and
vLLM call it `max-num-seqs`. llama-server calls it `--parallel`.
State it at attach with `guild attach --parallel N`. The write
path records it in the engine config as `parallel`. To change it
later, run attach again with no `--model`: `guild attach
--parallel N` over a standing config. The run notes the change.
The daemon reads the config at boot. Restart it for the new
number to gate. When your engine reports its own slots, the
daemon reads that instead. When the engine reports none and the
config sets no `parallel`, the daemon advertises two slots. An
engine that runs one sequence can pin `parallel: 1`. One engine
process is the common shape. There the daemon never over-sends
it. With several processes, each process gets its own limit. A
burst on one model can spend only that process's count.

## Pause and resume

Your machine is yours. Take it back whenever you need it.

```bash
guild pause
```

The daemon stops sending your engine club work. Your engine keeps
its memory. Your own use at localhost never touches the club.

When you are done:

```bash
guild resume
```

Pause lasts until you resume. The daemon does not save the pause
across a restart. After a reboot, or a restart of the service, the
daemon serves again. Check with `guild status` and pause again if
you need to.

Pausing is normal and never mails you.

The daemon does not watch your GPU. It does not step aside on its
own. You tell it.

## What you earn

Serving earns credit at the model's rate. All your machines earn
into one tab. [Credit rules](credit-rules.md) explains.

## Your model must be blessed

A model the catalog already carries serves right away. A new model
needs the founder's approval. The daemon measures your weights and
drafts the entry itself. The founder approves, and your model
arrives with the next catalog update. No restart.

If the founder declines, the mail says why. `guild status` shows
the state of each of your models. [Model proposals](model-proposals.md)
explains.

## The club checks your engine

The daemon checks your weights in place, byte by byte, against the
signed entry. Your weights never leave your machine.

From time to time the club sends your engine a test question. It
compares the answer against the real model. [Challenges](challenges.md)
explains.

## More than one machine

Run `guild attach` on each one. Every machine mints its own
identity. All earn into the one tab. Pause each one on its own.

`guild nodes` lists your machines. `guild nodes revoke <id>` kills
one.

## Change engines

Point each model at the new one. Run `guild attach` with the new
`--engine-url` and the model, once per model. Each run points its
model at the new engine.

To move the config's shared URL instead, run `guild attach` with
the new `--engine-url` and no `--model`. The models that URL
served leave the config. A model with its own URL keeps it. A
model whose URL is the old shared one leaves with it. The
run refuses when it would drop every model, and says what to do
instead.

## Next

- [Challenges](challenges.md)
- [The guild CLI](guild-cli.md)
- ENGINES.md in the repository holds the full contract.
