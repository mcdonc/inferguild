# Joining a guild — the member journey

Written for the member, not the engineer: this is the experience the
software must deliver. The machinery behind each step lives in
[PROTOCOL.md](PROTOCOL.md), [DESIGN.md](DESIGN.md), and
[ENGINES.md](ENGINES.md), with pointers at the bottom. Commands and
URLs are the target shape, not yet real.

---

## 1. You get invited

The guild is a private club. A friend who's already in sends you a
link. Nothing is open to strangers.

## 2. You sign up and read the rules

The link takes you to the club's web page. You make an account with
your email, read the one-page house rules (the short version: "be
fair, don't be a creep, nobody here gets paid"), and agree. That's
it. You're a member.

## 3. If you just want to use AI

Copy your personal key from your account page, paste it into any app
that accepts a custom OpenAI-compatible provider, and you're off. It
works exactly like the AI services you already know. Same apps, same
screens. The difference is that the computers answering you belong to
your friends.

You run a tab, like at a bar: you start at zero, using the club takes
you slightly negative, and there's a limit to how far negative you can
go. That limit is your fairness line.

## 4. If you have a computer with a graphics card, you can also help

Helping means running one small background program on that machine:
the **beadle**. The beadle answers club requests through an engine,
and there are two ways to get one. Pick the path that matches what
your machine already has.

### Path one: you already run an AI server — attach it

Maybe you serve your own models with vLLM, Radiance, Ollama, or
llama-server. Keep it exactly as it is, and point the club's beadle
at it:

```
curl -fsSL https://guildhall.example/beadle.sh | sh -s -- \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b
```

- Your engine stays yours. The beadle never starts, stops, restarts,
  or updates it. It probes health, runs one speed test through the
  engine, meters the club's jobs, and honors `beadle pause`.
- Your engine keeps its own formats. A vLLM server keeps serving
  safetensors, AWQ, and GPTQ. Nothing is converted to the club's GGUF.
- Repeat `--model` once per model your server should offer the club.
  All of them sit behind the one `--engine-url`. A server that keeps
  a separate process per model (vLLM) needs its own port per model:
  a later hand edit gives each model its own `url` in the config.
  Radiance keeps a fleet of models behind one port: one URL, several
  `--model` flags. A model the fleet has not loaded yet can still be
  offered. The beadle's own speed test is what loads it first, and
  the load never falls on a guild job.
- Label the engine so the club knows what it is talking to:
  `--engine-identity "vllm 0.8"`. The name's first word is what the
  club records as the engine family.
- Your weights never leave your hands. By default the club takes your
  word for which model each name is. A model standing on your word
  alone is offered only to requests that accept that. Only the names
  in the club's catalog are offered at all. Two ways to raise a
  model's standing:
    - Name the weights folder in the config. The folder must hold
      the artifact set the club's catalog names for that model, and
      the beadle checks every file that set lists, in place. Nothing
      is uploaded, and the model then carries the same tamper-check
      the club's own downloads get. A file the set names but the
      folder lacks refuses the model.
    - Keep answering the club's test questions. From time to time the
      club sends your engine a signed question and compares the
      answer against the real model's reference answers. A model that
      answers like itself carries the club's behavioral guarantee.
- The installer prints a link. You click it, you're already signed in
  from step 2, you press "yes, that's my machine." Now the club knows
  that computer is yours.

### Path two: you have nothing yet — install the club's bundle

One command:

```
curl -fsSL https://guildhall.example/beadle.sh | sh
```

The installer does the rest, checking with you before each step:

- It looks at your machine: what graphics card, how much free disk.
  It picks the right build of the software for your hardware. The
  same flow whether your card is NVIDIA, AMD, Intel, or a Mac.
- It installs the beadle with the club's own engine inside. Nothing
  else to install. It asks for your admin password once and sets the
  program up as a system service running under its own limited
  account. It never opens your computer to the internet. It only
  makes outgoing calls, like a browser.
- It shows you a link. You click it, you're already signed in from
  step 2, you press "yes, that's my machine." Now the club knows that
  computer is yours.
- It downloads one or two of the models the club uses, a few
  gigabytes each. Every download is checked against tampering on
  arrival. That byte check is what vouches for every model you
  serve.
- It runs a quick speed test: *how fast is your card, really?* If
  your machine is too slow to help, it says so honestly and stops.
  No harm done. You can still use the club as in step 3.

### Either way

More than one computer? Run the same command on each one. Every
machine shows its own link, and clicking it adds that computer to
the same account. All your machines earn into the one tab, and each
one is paused, updated, or uninstalled on its own.

Changed your mind later? Re-run the installer. It refuses to mix the
two setups on one machine. The club's bundle does not land on a
machine that attached its own engine. An attach install does not
land on a machine running the bundle.

## 5. Then… nothing

The program sits quietly in the background. When your computer is
idle, it answers other members' requests, and your tab earns credit
back. The credit pays for your own usage later. When you start a
game or real work, it steps aside. On the bundle path it also frees
the model's memory. On the attach path your engine keeps its memory,
and the beadle stops sending it club work. You can always tell it to
knock it off: `beadle pause`.

The same rules hold on both paths. Your own use of your own machine
never touches the club: the engine serves you at localhost, and the
beadle adds club load only when you're idle. One difference: the
automatic step-aside listens through the engine's own slot reporting,
and some engines (vLLM) don't offer it. On those machines the manual
`beadle pause` is the off switch.

## 6. Checking in

One command shows it all: `guild status`, or your account page. You
see your balance, your limit, and what each of your machines has been
up to. If you ever run your tab down to the limit, the choices are
simple: wait, help more, or (in some guilds) chip in a few dollars a
month like club dues.

## 7. Leaving

One command uninstalls everything the club put on your machine. No
residue. On the attach path that means the beadle and its account
link go. Your engine was never the club's, and it keeps running
untouched.

---

That's the entire experience: invite, sign up, paste one command,
click one link, forget it exists. From then on your AI usage costs
roughly your electric bill, requests you mark private stay on your
own machine, and the "AI company" that serves you is a club your
friends run on hardware they already own.

## What each step is, mechanically

| Step | The machinery (for builders) |
| ---- | ---------------------------- |
| invite + house rules | private guild, real identity, AUP — [DESIGN: lawfulness](DESIGN.md#lawfulness) |
| use-only membership | API key + the floor — [DESIGN: economics](DESIGN.md#economics-v1--mutual-credit-spend-into-debt) |
| two paths at install | attach your engine, or install the guild bundle — [ENGINES: attach mode](ENGINES.md#attach-mode-an-engine-the-member-already-runs), [DESIGN: engine distribution](DESIGN.md#engine-distribution) |
| the installer | backend bundles, hardware detection, self-benchmark, sandboxed unit — [DESIGN: distribution](DESIGN.md#beadle-distribution) |
| "yes, that's my machine" | the account-link device flow — [PROTOCOL §2](PROTOCOL.md#2-linking-a-new-node-device-flow) |
| adding another computer | one node per box, all owned by the one member account — [DESIGN: node anatomy](DESIGN.md#node-anatomy) |
| checked model downloads | signed catalog, verify-before-load — [PROTOCOL §4](PROTOCOL.md#4-catalog--guildhall--beadle) |
| named weights on an attached model | in-place hashing against the catalog's artifact set — [ENGINES: attach mode](ENGINES.md#attach-mode-an-engine-the-member-already-runs) |
| the club's test questions | signed, rotating challenges and spot checks — [PROTOCOL §9](PROTOCOL.md#9-challenges--guildhall--beadle) |
| "offered only where your word is enough" | the assurance ladder and the dispatch floor — [PROTOCOL §3](PROTOCOL.md#3-capacity-advertisement--beadle--guildhall) |
| steps aside on its own | local-first pause — [PROTOCOL §3](PROTOCOL.md#3-capacity-advertisement--beadle--guildhall) |
| the tab and its limit | spend-into-debt, floors, delivery-based credit — [DESIGN: economics](DESIGN.md#economics-v1--mutual-credit-spend-into-debt) |
| `guild status` | the beadle CLI's status surface — [DESIGN: client integration](DESIGN.md#client-integration--a-guild-is-a-provider) |
