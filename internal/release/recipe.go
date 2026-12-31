package release

// The agent recipe (#148): the canonical intake walkthrough the
// guildhall serves at /guild-recipe, versioned with the guild it
// deploys. The invite mail carries the pointer, never the recipe —
// the mail is minted once and read weeks later, and the recipe
// moves with the verbs. JOINING.md's intake section is the
// same text; a test pins the two together so they cannot drift.
//
// The recipe is written for the reader the intake actually has:
// the joiner's coding agent. It is a validate loop — fetch the
// binary, probe, locate, check, attach with the four facts — with
// the one human step marked (the member token, prompted once by
// attach itself), the escape hatch named (the engine's launcher
// says where the weights were loaded from), and the appliance
// branch carried (a locked box attaches with no path and states
// the serving box's gpu, #481). A human runs the same
// steps typed by hand. The facts come before attach because the
// byte floor (#147) leaves the command no other honest order: a
// model the arguments cannot state is a draft the proposal lane
// never sends.

import (
	"fmt"
	"net/http"
	"strings"
)

// RecipeText is the recipe body, one canonical markdown document.
// The {{VERSION}} placeholder is stamped with the served guild's
// version at render time.
const RecipeText = `# Attach your machine to the guild — the agent recipe

This recipe matches guild {{VERSION}}. The guildhall serves it
with the guild it deploys, so the verbs below are the verbs the
install puts on this machine.

You are setting up a member's machine to share its idle GPU hours
with the guild. The member knows two facts only: the engine URL
(the address of the AI server they run) and roughly what
model it serves. Everything mechanical below is yours. The
member's whole part is one prompt: ` + "`guild attach`" + ` asks for
their member token and mints the identity — stop there, hand them
the terminal, and the machine is theirs.

Work through the steps in order. Each verb prints its JSON answer
and exits nonzero on failure; read the exit code before the next
step. Nothing here starts, stops, or configures an engine — the
member's engine stays theirs. The verbs run as the user who will
run the daemon. That user owns the state dir, and nothing needs sudo (#248).

## 1. Fetch the guild binary — no install yet

The setup verbs live in the guild binary, and ` + "`guild attach`" + `
demands the facts they discover — so fetch the binary first and
run the verbs from it. The guildhall serves the release set its
recipe version names:

    goos=$(uname -s | tr '[:upper:]' '[:lower:]')
    case $(uname -m) in \
      x86_64) goarch=amd64 ;; aarch64|arm64) goarch=arm64 ;; esac
    mkdir -p /tmp/inferguild-setup
    curl -fsSL <guildhall>/release/guild-$goos-$goarch.tar.gz \
      -o /tmp/inferguild-setup/guild-$goos-$goarch.tar.gz
    curl -fsSL <guildhall>/release/SHA256SUMS \
      -o /tmp/inferguild-setup/SHA256SUMS
    # Verify the tarball against its line of the sums — one file
    # checked, not the whole set (only this platform's was
    # downloaded). macOS ships shasum, not sha256sum; the sum line
    # picks the tool once, so a failed check is not re-read into
    # the other one.
    cd /tmp/inferguild-setup
    sum="sha256sum -c -"
    command -v sha256sum >/dev/null 2>&1 || sum="shasum -a 256 -c -"
    grep "guild-$goos-$goarch.tar.gz$" SHA256SUMS | $sum \
      || { echo "checksum failed: the download is tampered —" \
        "nothing was installed"; exit 1; }
    cd /
    tar -xzf /tmp/inferguild-setup/guild-$goos-$goarch.tar.gz \
      -C /tmp/inferguild-setup

An Intel Mac stops here — the guild serves Apple Silicon, Linux
amd64/arm64, and Windows amd64/arm64. Nothing was installed.

### Windows

The same fetch and check in PowerShell. The Windows tarball holds
guild.exe, and an ARM machine swaps every amd64 for arm64:

    $t = "guild-windows-amd64.tar.gz"
    curl.exe -fsSL <guildhall>/release/$t -o $t
    curl.exe -fsSL <guildhall>/release/SHA256SUMS -o SHA256SUMS
    $sum = (Get-FileHash $t -Algorithm SHA256).Hash.ToLower()
    $pat = [regex]::Escape($t) + '$'
    $m = Select-String -Path SHA256SUMS -Pattern $pat
    $want = ""
    if ($m) { $want = $m.Line.Split(' ')[0] }
    if ($sum -eq $want) {
      tar -xzf $t
    } else {
      Write-Output "checksum failed: the download is tampered"
      Write-Output "nothing was installed"
    }

Windows 10 from the April 2018 update on ships curl.exe and
tar.exe, and the block uses them. PowerShell's Get-FileHash stands
in for sha256sum. A hall serving a set older than this one has no
windows line in the sums, and the check answers with the same
failure message. The verbs below run as .\guild.exe from the same
directory, and the state dir default is
%USERPROFILE%\.local\state\guild.

## 2. Probe: what does the engine actually serve?

    /tmp/inferguild-setup/guild setup probe --engine-url <engine-url>

The answer lists the ids the engine serves, each with a context
hint where the engine states one. Engine ids are aliases. When the
URL refuses on loopback, probe scans the common engine ports
(8000, 8080, 8081, 11434, 1234) and reports the one that answers.
Pass the context hint as step 3's ` + "`--context`" + ` — or leave
` + "`--context`" + ` out and step 3 derives it from the engine.

## 3. Attach with the declared facts

    /tmp/inferguild-setup/guild attach --engine-url <engine-url> \
      --model <id> --quant <q> --context <n> --hall <guildhall>

The proposal drafts from the declared facts (#539): id, quant,
context, and — when you know them — ` + "`--params <millions>`" + `
and the serving box's gpu. Nothing is measured and nothing is
hashed; the model the catalog does not carry yet is drafted and
sent to the founder with these facts alone. Context is the one
fact that derives: omit ` + "`--context`" + ` and attach reads
the engine's ` + "`max_model_len`" + ` where the engine states
one. The command asks
for the member token (or reads it from $GUILD_TOKEN, the config's
token or tokenfile, or a pipe), mints this machine's identity, writes
engine.json, and writes node.json into the state dir — one
command, no code, no waiting phase (#242). Idempotent: a re-run in
your loop is safe, and an existing config's models are kept. One
model per run; a machine serving several runs it again per model.

The engine URL was asked for above — when the recipe cannot find
one, ask the member; it is their server's address.

## A remote engine box

Not every engine runs on this machine. An appliance box (an
Olares One) serves models through an OpenAI-compatible endpoint
and takes no software installs. The daemon does not need to live
on the box — run it on any machine that can reach the box, with
` + "`--engine-url`" + ` pointing at the box. The box stays
untouched. Steps 3 and 4 are the same commands; the gpu
declaration below matters most here.

    /tmp/inferguild-setup/guild attach --engine-url <box-url> \
      --model <id> --quant <q> --context <n> \
      --gpu-name "Radeon 780M" --gpu-backend vulkan \
      --gpu-memory-model unified \
      --hall <guildhall>

Declare the serving box's gpu whenever the engine runs on
another machine: the daemon cannot see the box's hardware, and
left alone it labels the node with the machine the daemon runs
on. Name the gpu: name, backend, memory model (` + "`discrete`" + `
or ` + "`unified`" + `). Add ` + "`--gpu-vram`" + ` when the box's
VRAM is known; without it the VRAM fields stay zero, the honest
unstated value. Give the box's address without
` + "`/v1`" + ` — the daemon appends the rest of the path itself.

Everything else about step 3 holds here: the member token prompt,
the idempotent re-run, one model per run. Every model serves at
the declared rung — the catalog's word is the whole claim (#539).
The proposal the founder sees carries the declared facts and no
files. The declared gpu goes out in the node's advertisement, not
the OS probe's label for the machine the daemon runs on.

## Key-protected engines

An engine that demands an API key joins the same way. Name the key
with ` + "`--engine-api-key-env <VAR>`" + `. The variable holds the key in the
engine's launcher. The config records ` + "`$VAR`" + `, so the secret stays
off the command line and out of the file. The config may also carry
` + "`api_key_file`" + `, a path holding the key. Where both stand,
` + "`api_key`" + ` wins.

The daemon resolves the key at boot and stamps it on every engine
call. The probe and the context derivation carry it too. Pass
` + "`--engine-api-key-env <VAR>`" + ` to the probe and to the attach,
and both stamp it on the engine's /v1/models.

## 4. Add or correct models

    guild setup write --id <id> \
      --quant <q> --context <n>

Write merges the facts into engine.json through the same
validators the daemon boots with, and compares them against the
guild's accepted catalog entry when one exists: a word
contradiction refuses. Exit 0 means the daemon will boot this.
` + "`setup schema`" + ` prints the config's whole shape when a field
is unclear. A new model reaches the daemon at its next restart —
Linux: systemctl restart guild; macOS: launchctl
kickstart -k system/guild; Windows: restart the task that runs
the daemon.

## 5. Run

The rest is the operator's platform: the service (systemd,
launchd, Task Scheduler, the NixOS module) runs the daemon with
the identity and config attach wrote. The daemon offers its
models and serves.
` + "`guild status`" + ` shows where it stands;
` + "`guild pause`" + ` gives the member's GPU back,
any time, in seconds.

A model the guild's catalog does not carry yet is drafted and sent
to the founder automatically once quant and context are named —
the member learns the verdict by mail (#126).
`

// Recipe renders the recipe with the served guild's version
// stamped in.
func Recipe(version string) string {
	return strings.ReplaceAll(RecipeText, "{{VERSION}}", version)
}

// RecipeHandler serves the recipe as text/markdown; markdown/plain
// keeps it readable in a browser tab and in a pipe alike. The
// stamped version is the deployed set's own (the guild.version
// the channel verified at Open), so the recipe an agent follows is
// the recipe for the guild it is about to download — never a
// newer verb set than the binary.
func (c *Channel) RecipeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !getOrHead(r) {
			http.Error(w, "GET or HEAD only", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		fmt.Fprintf(w, "%s", Recipe(c.version))
	})
}
