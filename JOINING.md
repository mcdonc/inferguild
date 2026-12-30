# Joining a guild — the member journey

Written for the member, not the engineer: this is the experience the
software must deliver. The machinery behind each step lives in
[PROTOCOL.md](PROTOCOL.md), [DESIGN.md](DESIGN.md), and
[ENGINES.md](ENGINES.md), with pointers at the bottom. Commands and
URLs are the target shape, not yet real.

---

## 1. You get invited

The guild is a private club. Nothing is open to strangers.

An invitation is two members' word. A member who has been in for a
while writes it down: who you are, the mailbox the invite will go
to, and one line saying why you belong here. A second member vouches
for it with their own signature. Only then does the guild mint your
invite code and mail it to that mailbox. The mail tells you who
invited you and who vouched, and repeats the reason.

You answer for who you bring. The house rules say it, and the
software enforces it: no invite code exists until two members have
signed.

The mail can fail. The code also lives with your sponsor, who reads
it to you by hand in that case. Whoever holds the code becomes the
member, so treat it like a key.

One more door: the guild can bring a member into its founding cohort
late, by assembly decision. The founder marks the member, the ledger
records the decision, and the member can invite and vouch from that
day. Everyone who invites came in through one of these doors.

## 2. You sign up and read the rules

Open the link from your invite mail. The page shows who invited
you, who vouched, and why, beside the one-page house rules (the
short version: "be fair, don't be a creep, nobody here gets paid,
contribute hardware, not accounts, the models you serve are not
yours to listen to"). Your mailbox is already on
the invitation, shown read-only; you type your display name — the
one your sponsor attested — tick the agreement, and press join.
The page prints your **member token**. It shows once. The guild
cannot re-issue it, so store it now. The page hands over the
one-file config that carries it: the `hall` URL and the `token`,
for `~/.config/guild/config.yaml`. Save the file, then `chmod 600`
it. That's it. You're a member.

The same page points you at the next steps. Section 3 is using the
guild: it needs no hardware. Section 4 is sharing a machine with a
graphics card: optional, and you might never do it.

Rather do it in a terminal? `guild join <your-invite-code>` drives
the same mint: the attestation prints, a prompt offers your name,
and the key prints once. Both doors run one credential space — the
guild cannot tell which one you walked in through.

The member verbs take their settings as flags on every call, or from
one config file. The file lives at `~/.config/guild/config.yaml`, or
at `$XDG_CONFIG_HOME/guild/config.yaml` when that variable is set.
It holds three lowercase keys. `hall` is the hall's URL. `tokenfile`
is the path to a file holding your member token. `token` carries the
member token itself, so the config is the one file. A config that
carries `token` belongs at mode 600. The verbs warn when they read
one that is not owner-only. The verbs read the key from
`$GUILD_TOKEN`, then the config's `token`, then its `tokenfile`,
then a pipe, then the prompt.
An explicitly set flag still wins over the file, and the file wins
over `$GUILD_HALL`. With no file, nothing changes: the flags and the
environment keep working as before. `--config <path>` names another
file.

## 3. If you just want to use AI

Your apps get their own credential: an **API key**. The keys come
from the `guild` binary, so fetch it first if you do not have it.
Section 4 below has the download with its checksum check, and the
agent recipe at `https://<your guildhall>/guild-recipe` walks it
end to end. With the binary in hand, mint one
key per app, with your member token:

```
guild issue --label laptop-openai
```

Paste the token into the app that accepts a custom
OpenAI-compatible provider, and you're off. It works exactly like
the AI services you already know. Same apps, same screens. The
difference is that the computers answering you belong to your
friends.

Using pi? Copy the guild's provider extension into pi's
extension directory and restart pi. The file is
`pi/extensions/inferguild.ts` in this repo:

```
mkdir -p ~/.pi/agent/extensions
cp pi/extensions/inferguild.ts ~/.pi/agent/extensions/
```

The extension adds your hall's models to pi's model list
automatically. Pi's footer hard-codes a `$` glyph and has no
currency field, so the extension supplies no cost rate and shows
no cost tab. The ledger's groats stay on the guild side.

Then run `/login inferguild`. It asks for the hall's address and
your member token, mints a key for pi, and stores the key itself.
The hall's address is remembered, so you log in once. The member
token is used once and never stored. No `models.json` editing,
ever.

The token is the app's key, not yours. It can spend your tab, and
that is all. It cannot sign in as you, approve a machine, change
your account, or read your balance. If your laptop leaks the token
(a dotfile landed in a repo, or you pasted it into a support
question), revoke that one token yourself (`guild revoke`),
mint a fresh one, and reconfigure the one app. Nothing else moves:
your account, your machines, and your other apps stand. Each app
carries its own label, so the ledger shows which app spent what.

Your member token is different, and it stays yours. It approves your
machines and opens your tab. It never goes into an app config.
Give an app an API key, always.

Your address is where the club's mail finds you. It starts as the
mailbox your sponsor attested, the one shown on the signup page.
When that mailbox dies, re-point it:

```
guild address set you@newplace.example
```

The change lands in your tab's ledger record. The club's mail will
use the newest word on file. Nobody confirms the change. Nothing else
moves: your key, your machines, and your tokens stand.

You run a tab, like at a bar: you start at zero, using the club takes
you slightly negative, and there's a limit to how far negative you can
go. That limit is your fairness line.

Some models think before they answer. The model list marks them: the
label ends in `thinks`, and `x-guild-reasoning` is true for them.
Thinking burns tokens, so budget your `max_tokens` accordingly —
`x-guild-max-output-tokens` names the ceiling one reply may spend,
and a cap below the model's thinking leaves no room for the answer.
The gateway forwards your `max_tokens` untouched: what you ask for
is what runs. Thinking that cannot fit produces an empty reply. The
worst-case check on your tab prices the cap you sent. A request
without a cap is priced at the hall's configured budget. A large
cap near your floor can be refused where a smaller one would have
passed. The refusal message states the worst case.

## 4. If you have a computer with a graphics card, you can also help

One install, your engine, the club's daemon. Attach-only (#110): the
club ships the `guild` command, you bring the engine. Helping means
running one small background program on that machine — the
**daemon**. That is the machine's role, not a second command:
`guild serve` is how the daemon runs, and the same `guild` binary
carries the member verbs you already used to join.

Your daemon connects to your guild's hall. It looks for the hall at
`127.0.0.1:8093` by default, the hall's dedicated port. Nothing
writes the hall's real address for you: pass `--hall` on the
member verbs (`guild attach`'s mint included) or set
`$GUILD_HALL`, and put the hall's port in the URL — a URL with no
port uses the scheme's standard port (443 for https, 80 for
http).

### You already run an AI server — attach it

Attach-only (#110): this is the one path. There is no bundle to
install instead — the club ships the guild command, you bring the
engine.

Maybe you serve your own models with vLLM, Radiance, Ollama, or
llama-server. Keep it exactly as it is, and point the club's daemon
at it:

```
/tmp/inferguild-setup/guild attach \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b \
  --container gguf --path /srv/models/qwen3-32b \
  --quant q4_k_m --context 32768 --hall https://guildhall.example
```

The command reads your member token from
`$GUILD_TOKEN`, the config's token or tokenfile, or a pipe, mints this
machine's node identity, writes the engine config, and pins the
club's catalog trust root from the hall's public release route.
One command takes a bare machine to a serving node. Nothing here
needs root. The daemon runs as you, on a state directory you own.
Attach runs as the same user (you, or the account you made for
the daemon). The state directory lives in your home:
`~/.local/state/guild` on Linux and
`%USERPROFILE%\.local\state\guild` on Windows. It is the daemon's whole
configuration after attach: `node.json` holds the identity,
`engine.json` the engine config, and `catalog.pub` the pinned
trust root. The pin stands once: a re-run keeps it. Upgrading
from an earlier release? The state dir is `guild` now. Older
builds used `inferguild`. Your identity still lives at the old
path: `~/.local/state/inferguild` on Linux,
`~/Library/Application Support/inferguild` on macOS, or
`/var/lib/inferguild` on the oldest builds. Point `--state` at
the old directory, or move it to the new name. A bare
`guild attach` under the new default finds nothing to adopt
and mints a second identity. Re-run `guild attach --state
<old dir>` instead. It keeps the config and the identity and
fetches the pin. An older state dir holds no `catalog.pub`,
and the bare serve line needs it. The re-run fetches it. Or
place the hall's key at `<state>/catalog.pub` yourself.

The serve line the command prints is the one the daemon runs
with — no engine or key flags, because the state directory holds
all three files:

```
guild serve --hall https://guildhall.example --state ~/.local/state/guild
```
On a machine with no guild binary yet, fetch it first:

```
goos=$(uname -s | tr '[:upper:]' '[:lower:]')
case $(uname -m) in \
  x86_64) goarch=amd64 ;; aarch64|arm64) goarch=arm64 ;; esac
mkdir -p /tmp/inferguild-setup && cd /tmp/inferguild-setup
curl -fsSL https://guildhall.example/release/guild-$goos-$goarch.tar.gz \
  -o guild-$goos-$goarch.tar.gz
curl -fsSL https://guildhall.example/release/SHA256SUMS -o SHA256SUMS
sum="sha256sum -c -"
command -v sha256sum >/dev/null 2>&1 || sum="shasum -a 256 -c -"
if grep "guild-$goos-$goarch.tar.gz$" SHA256SUMS | $sum; then
  tar -xzf guild-$goos-$goarch.tar.gz
  ./guild attach \
    --engine-url http://127.0.0.1:8000 --model qwen3-32b \
    --container gguf --path /srv/models/qwen3-32b \
    --quant q4_k_m --context 32768 --hall https://guildhall.example
else
  echo "checksum failed: the download is tampered — nothing was extracted"
fi
```

The `if` gates everything: a checksum that fails extracts nothing
and runs nothing — the attach sits in the then-branch, so a
tampered download cannot fall through to it. macOS ships
`shasum`, not `sha256sum`; the `sum` line handles both. One file
is checked, not the whole set.

On Windows the same fetch and the same gate, in PowerShell. The
Windows tarball holds `guild.exe`, and an ARM machine swaps every
`amd64` for `arm64`:

```powershell
curl.exe -fsSL https://guildhall.example/release/guild-windows-amd64.tar.gz -o guild-windows-amd64.tar.gz
curl.exe -fsSL https://guildhall.example/release/SHA256SUMS -o SHA256SUMS
$sum = (Get-FileHash guild-windows-amd64.tar.gz -Algorithm SHA256).Hash.ToLower()
$m = Select-String -Path SHA256SUMS -Pattern 'guild-windows-amd64\.tar\.gz$'
$want = ""
if ($m) { $want = $m.Line.Split(' ')[0] }
if ($sum -eq $want) {
  tar -xzf guild-windows-amd64.tar.gz
  .\guild.exe attach `
    --engine-url http://127.0.0.1:8000 --model qwen3-32b `
    --container gguf --path C:\models\qwen3-32b `
    --quant q4_k_m --context 32768 --hall https://guildhall.example
} else {
  Write-Output "checksum failed: the download is tampered — nothing was extracted"
}
```

Windows 10 from the April 2018 update on ships `curl.exe` and
`tar.exe`, and the block uses them. PowerShell's `Get-FileHash`
stands in for `sha256sum`.
The attach is the same four facts; only the path separators
change.

One requirement sits here. The daemon speaks plain HTTP to your engine.
An engine that demands an API key can join. Name the key with
`--engine-api-key-env <VAR>`, where the variable holds the key in
the engine's launcher. Or the attach config may carry `api_key_file`,
a path whose contents are the key. The daemon resolves the key at
boot and stamps it on every engine call. The secret never enters the
advertisement. A variable name or a file path keeps it out of the
config as well. An engine with no key needs nothing.

The one-liner runs on Linux, on Apple Silicon Macs, and on
Windows. An Intel Mac
gets no serving mode: the club's engines build for Apple Silicon
only. (The member verbs — join, tokens, the tab — run anywhere Go
builds.)

- Your engine stays yours. The daemon never starts, stops, restarts,
  or updates it. It probes health, runs one speed test through the
  engine, meters the club's jobs, and honors `guild pause`.
- Your engine keeps its own formats. A vLLM server keeps serving
  safetensors, AWQ, and GPTQ. Nothing is converted to the club's GGUF.
- Repeat `--model` once per model your server should offer the club,
  each followed by its `--container`, `--path`, `--quant`, and
  `--context` (#147): the club routes on proven bytes and on the
  serving facts you claim, so a model with no container is a config
  the daemon refuses, at install and at boot. The models sit
  behind the `--engine-url` their run named. A server that keeps
  a separate process per model (vLLM) needs its own port per model:
  give each model's run its own port. The first run's port becomes
  the config's shared URL. Each later run writes its model's own
  `url` in the config. Radiance keeps a fleet of models behind
  one port: one URL, several `--model` flags. A model the fleet has
  not loaded yet can still be
  offered. The daemon's own speed test is what loads it first, and
  the load never falls on a guild job.
- Label the engine so the club knows what it is talking to:
  `--engine-identity "vllm 0.8"`. The name's first word is what the
  club records as the engine family.
- An id offered by `--model` alone serves only a model the club's
  catalog already carries. A new model needs four facts one way or
  another: the container your engine loads, the folder that holds
  it, the quant you are serving, and the context window. A locked
  appliance box has no folder to read, so its model states the
  quant, the context, and the box's gpu instead (the appliance
  lane below). The
  daemon's setup verbs collect them — see the agent recipe at
  `https://<your guildhall>/guild-recipe`.
  The daemon measures the weights where they lie, drafts the catalog
  entry itself, and sends it to the club. Nobody asks you for a
  file hash in chat; nobody types your model's numbers by hand.
- Your model goes live when the founder blesses it. The draft sits
  in the founder's queue with every technical field pre-filled.
  The tier and the price are derived too, from the weights your
  daemon measured and the window it will serve. The founder
  approves, and your model arrives with the next catalog update.
  No restart, no round trip. If the founder declines, the reason
  is recorded and you see it: until a model is blessed, it is not
  in the offer, and `guild status` shows exactly that. The
  verdict arrives by mail as well. Blessed means your node starts
  serving on its own. A denial carries the founder's reason and
  the doors that follow from it.
- Your weights never leave your hands. Nothing is uploaded — the
  daemon checks the files in place, byte by byte, against the
  entry the founder signed. The same pass compares your claimed
  serving facts against the entry's (#147): a config whose quant
  or context window contradicts the signed entry refuses the
  model, and the journal names both words. Only the names in the
  club's catalog are offered at all, and the bless is the only
  step between your draft and your model serving. Two ways a
  blessed model's standing rises further:
    - The blessing itself carries the byte guarantee. The entry is
      signed against the exact hashes the daemon measured on your
      disk, and the same check runs again before your model
      serves. A file that does not match refuses the model.
    - Keep answering the club's test questions. From time to time
      the club sends your engine a signed question and compares the
      answer against the real model's reference answers. A model
      that answers like itself carries the club's behavioral
      guarantee.
- The identity is minted by the command itself: your member token
  authorized the mint, the machine holds only its own scoped
  credential, and the club knows that computer is yours the moment
  the command returns. Nothing to approve, nothing to click.
  Nothing mints before this command. The setup verbs read the
  engine and write the config only — rehearse the intake in a
  scratch state directory if you like. `attach` is the one command
  that mints.

### The agent recipe — or, do it by hand

The agent recipe lives at one canonical place:
`https://<your guildhall>/guild-recipe`. The recipe is versioned
with the guild it installs. The invite mail carries a pointer to
that URL, never the recipe itself, so the steps age with the
software. Accept the invitation, then point your coding agent at
the recipe and follow it end to end.

The recipe in short: fetch the binary, probe, locate, check,
attach with the four facts. An appliance box skips locate and
check and attaches with no path. Each verb prints JSON and exits
nonzero on failure. A wrong path fails at intake, not days later.
The verbs run as the user who will run the daemon. That user owns
the state dir, and nothing needs sudo.

1. **Fetch the binary** — no install yet. The setup verbs live in
   the guild binary, and `guild attach` demands the facts they
   discover, so run the verbs from a temp copy first:

       goos=$(uname -s | tr '[:upper:]' '[:lower:]')
       case $(uname -m) in \
         x86_64) goarch=amd64 ;; aarch64|arm64) goarch=arm64 ;; esac
       mkdir -p /tmp/inferguild-setup
       curl -fsSL https://<your guildhall>/release/guild-$goos-$goarch.tar.gz \
         | tar -xz -C /tmp/inferguild-setup

   An Intel Mac stops here: the club serves Apple Silicon, Linux
   amd64/arm64, and Windows amd64/arm64. Nothing was installed.
2. **Probe** asks the engine what it serves:
   `/tmp/inferguild-setup/guild setup probe --engine-url …`. The
   ids arrive with best-effort weights-path hints, and a context
   hint where the engine states one. A hint this machine does not
   hold is labeled the engine's own view. A running container's
   volume mounts translate it into the host path. When the URL
   refuses on loopback, probe scans the common engine ports
   (8000, 8080, 8081, 11434, 1234) and reports the one that
   answers.
3. **Locate** finds the weights on this machine:
   `/tmp/inferguild-setup/guild setup locate --id <id>`. It scans
   the usual roots — the Hugging Face cache, LM Studio, `~/models`,
   `/opt/models`, `/var/lib/models`, and the per-service
   directories under `/var/lib/*/models`. Nothing there? The
   engine's own launcher says where it loaded from; pass that path
   with `--path`. A path this machine does not hold may be the
   engine's own view. A running container's volume mounts translate
   it, and the host directory becomes the candidate. The weights
   must live on this machine for the hash lane: byte validation
   is the trust floor. A model whose weights live on another host
   serves from that host instead, or attaches through the
   appliance lane below when that host is a box you cannot
   install on.
4. **Check** reads one directory and names the set:
   `/tmp/inferguild-setup/guild setup check --container
   <gguf|rad|safetensors|exl2|exl3|nvfp4> --path <dir>`. The file
   names and their byte total come back, or a structured error.
5. **Attach** with the four facts — a model with local weights
   needs them all:
   `guild attach --engine-url http://127.0.0.1:8000 --model <id>
   --container <c> --path <dir> --quant <q> --context <n>
   --hall <guildhall>`. Context is the one fact that derives: omit
   `--context` and attach reads `max_model_len` from the engine's
   model list where the engine states one.
   The member token is read from `$GUILD_TOKEN`, the config's
   token or tokenfile, or a pipe; the machine's identity is minted
   and the config written through the same validators the daemon
   boots with. Idempotent; a re-run is safe, and an existing
   config's models are kept. One model per run — a machine serving
   several runs it again per model. Each run's `--engine-url` names
   the engine that serves that model. A URL that differs from the
   config's shared URL becomes the model's own. The other models
   keep the URLs they have. One machine can serve models from
   several engine processes this way. The node carries one engine
   label in its advertisement, so the processes should run the same
   engine software. A model the catalog does not
   carry yet is drafted and sent to the founder automatically —
   quant and context are what the draft carries, so name both.

An appliance box takes another lane. A locked box (an Olares One)
serves models through an OpenAI-compatible endpoint and takes no
installs. Skip locate and check: there are no local weights. Run
the daemon on any machine that can reach the box, point
`--engine-url` at it, and attach without `--container` and
`--path`:

    guild attach --engine-url http://box.local:8080 \
      --model <id> --quant <q> --context <n> \
      --gpu-name "Radeon 780M" --gpu-backend vulkan \
      --gpu-memory-model unified \
      --hall <guildhall>

The gpu flags state the serving box's hardware, and this lane
requires them: the daemon cannot see the box, and left alone it
would label your node with the machine the daemon runs on. The
memory model is `discrete` or `unified`. Add `--gpu-vram` when
you know the box's VRAM. Give the box's address without `/v1`.
The model then serves on the declared rung: the club takes the
box's word that it serves the model, and the draft the founder
sees carries no files.

### Either way

More than one computer? Run the same command on each one. Every
machine mints its own identity into the same account. All your
machines earn into the one tab, and each one is paused, updated, or
uninstalled on its own.

Changed engines later? Point each model at the new one: run
`guild attach` with the new `--engine-url` and the model, once per
model. Each run points its model at the new engine. A run with no
`--model` moves the config's shared URL instead, and the old URL's
models leave the offer. That run refuses when it would drop every
model. It says so and names the fix.

## 5. Then… nothing

The program sits quietly in the background. While it is active, it
answers other members' requests, and your tab earns credit
back. The credit pays for your own usage later. When you start a
game or real work, tell it to step aside: `guild pause`. Your engine
keeps its memory, and the daemon stops sending it club work.
`guild resume` brings it back when you are done.

Your own use of your own machine never touches the club: the engine
serves you at localhost. The club's work only reaches your node
while the node is active. `guild pause` is the off switch, and it
works on every engine. The daemon does not watch your GPU or step
aside on its own; automatic step-aside is a later feature (#310).

One more thing the silence means. Serve nothing for a week and the
club nudges you once, by mail. Pausing is normal and never mails;
silence is the only thing the club checks. One mail per quiet
spell, and one per day at most.

## 6. Checking in

One command shows it all: `guild status` for the machine you stand
on, `guild tab` for the whole record — balance, limit, entries,
proposals, and your invitation standing. If you ever run your tab down to the limit, the choices are
simple: wait, help more, or (in some guilds) chip in a few dollars a
month like club dues.

## 7. Leaving

One command uninstalls everything the club put on your machine. No
residue. On the attach path that means the daemon and its account
link go. Your engine was never the club's, and it keeps running
untouched.

---

That's the entire experience: invite, sign up, paste one command,
approve one code, forget it exists. From then on your AI usage costs
roughly your electric bill, requests you mark private stay on your
own machine, and the "AI company" that serves you is a club your
friends run on hardware they already own.

## What each step is, mechanically

| Step | The machinery (for builders) |
| ---- | ---------------------------- |
| invite + house rules | two signatures before a code exists — [PROTOCOL §10](PROTOCOL.md#10-invitations--the-attestation-lifecycle); private guild, real identity, AUP — [DESIGN: lawfulness](DESIGN.md#lawfulness) |
| use-only membership | an API key per app + the floor — [DESIGN: economics](DESIGN.md#economics-v1--mutual-credit-spend-into-debt) |
| one path at install | attach your engine — [ENGINES: attach mode](ENGINES.md#attach-mode-an-engine-the-member-already-runs), [DESIGN: engine distribution](DESIGN.md#engine-distribution) |
| `guild attach` | validation before writes, the engine config, the member-token mint — [PROTOCOL §2](PROTOCOL.md#2-node-identity--the-attach-command) |
| "yes, that's my machine" | `guild attach`'s member-token mint — [PROTOCOL §2](PROTOCOL.md#2-node-identity--the-attach-command) |
| your model goes live | the proposal queue: the daemon drafts, the founder blesses — [PROTOCOL §11](PROTOCOL.md#11-model-proposals--daemon--guildhall) |
| adding another computer | one node per box by convention, all owned by the one member account — [DESIGN: node anatomy](DESIGN.md#node-anatomy) |
| a model the guild vouches for | the assurance ladder: in-place container hashing (#89), the words the config claims checked against the entry (#147) — [PROTOCOL §4](PROTOCOL.md#4-catalog--guildhall--daemon) |
| named weights on an attached model | in-place hashing against the catalog's artifact set — [ENGINES: attach mode](ENGINES.md#attach-mode-an-engine-the-member-already-runs) |
| the club's test questions | signed, rotating challenges and spot checks — [PROTOCOL §9](PROTOCOL.md#9-challenges--guildhall--daemon) |
| "offered only where your word is enough" | the assurance ladder and the dispatch floor — [PROTOCOL §3](PROTOCOL.md#3-capacity-advertisement--daemon--guildhall) |
| steps aside on your command | local-first pause — [PROTOCOL §3](PROTOCOL.md#3-capacity-advertisement--daemon--guildhall) |
| the tab and its limit | spend-into-debt, floors, delivery-based credit — [DESIGN: economics](DESIGN.md#economics-v1--mutual-credit-spend-into-debt) |
| `guild status` / `guild tab` | the guild command's surfaces — [DESIGN: client integration](DESIGN.md#client-integration--a-guild-is-a-provider) |
