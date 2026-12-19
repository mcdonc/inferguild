# Engine builds

The guild builds its own llama.cpp. This chapter is the operator's
view of that pipeline: where the pin lives, what the lane builds, how
the bundles are laid out and signed, and where later items (install,
e2e, catalog) plug in. The design context is in
[DESIGN.md](DESIGN.md) ("Engine distribution", "Development
environment and builds"). The `engine_build_min` semantics are in
[PROTOCOL.md](PROTOCOL.md) §4.

## The pin

Engines are built by us, at a pinned upstream revision. The pin lives
in exactly one place: `nix/engines.nix`. CI, the archives, the
version map, and this chapter all read it from there. Moving the pin
is editing that file and nothing else.

The current pin is llama.cpp `v1.2.0` (commit
`7b923e60af99239b876f33c192b736623ab573cf`). The same commit carries
the build tag `b13368`, and that number is the build: the binaries
bake it, `llama-server --version` reports it, and the catalog floors
models at it. The build number is `engine_build_min`.

Upstream releases are a reference, never a dependency. The guild runs
bytes it built itself, reproducibly, from the pinned source and the
locked nixpkgs of `flake.lock`.

## The matrix

One Nix derivation per backend:

| Backend | System | Notes |
| ------- | ------ | ----- |
| `cpu` | x86_64-linux | CPU kernels with runtime dispatch (SSE4.2 through Zen 4 variants). BLAS is off: the bundle carries llama.cpp's own kernels only. |
| `vulkan` | x86_64-linux | SPIR-V is baked at build time. The bundle carries the Vulkan loader. The member machine supplies the driver (the ICD). |
| `cuda12` | x86_64-linux | CUDA 12.9 toolkit at build time, CUDA 12 runtime bundled, any 12.x-capable driver at run time. "No system CUDA, ever." |
| `metal` | aarch64-darwin | Apple's GPU API, the macOS runner builds it. Intel Macs are out of the matrix: they lack the GPU power the guild needs. |

rocm is deferred (the scaffold's plan, not this pipeline's gap).

A maker builds any of it locally:

```bash
nix build .#archive-cpu        # 24 MB
nix build .#archive-vulkan     # 29 MB
nix build .#archive-cuda12     # 1.0 GB: the CUDA runtime is bundled
nix build .#archive-metal      # on an aarch64-darwin machine
```

`go build ./...` needs none of this. The flake exists for engines
only. The Go side is Nix-free by design.

The cuda12 engine compiles with `nvcc -t0`. nvcc builds each `.cu`
file once per target architecture, and the pinned matrix has nine
targets. CI's nix leaves build-cores at the default of one. Both
the files and their per-architecture passes compiled one at a time.
`-t0` gives nvcc one thread per CPU and runs the per-architecture
passes on them. Measured on the pinned source at four threads,
`ggml-cuda.cu` went from 37.5s to 13.1s and `mmvq.cu` from 10:58 to
3:06. The flag changes only build scheduling. The lane's fatbin
check asserts every architecture of the pinned matrix is present in
the bundle.

## The archives

Each backend builds one tarball, laid out the way the beadle's
engines directory expects:

```
<backend>-b<build>/
  bin/
    llama-server               # the engine binary
    llama-server-run           # the wrapper the beadle execs
    libggml-*.so               # the dlopen'd ggml backends
  lib/                         # the runtime libraries
    ld-linux-x86-64.so.2, libc.so.6, libm.so.6, ...
    libllama-server-impl.so, libggml-base.so.1, ...
    libcrypto.so.3, libstdc++.so.6, libgomp.so.1, ...
    (cuda12 only: libcudart, libcublas, libcublasLt)
```

The build number in the directory name is the bundle's identity.
`engine_build_min` is a fact about directories like `cpu-b13368`,
never a floating number.

The engine and its backends live in `bin/` together: the pinned
ggml searches the executable's own directory for dynamic backends.
The builder rewrites the ELF runpaths (`$ORIGIN/../lib` for the
`bin/` members, `$ORIGIN` for `lib/`), and ships the load set the
binaries' DT_NEEDED entries compute. The `lib/` set is not the Nix
closure (which is a superset): the prune pass keeps exactly what
something loads, transitively.

**Hermetic libc.** The Linux bundles launch through their own
loader (issue #64). `bin/llama-server-run` execs
`lib/ld-linux-x86-64.so.2 --library-path lib` on
`bin/llama-server`. The process therefore loads the bundle's glibc
and libstdc++, never the host's. The wrapper drops any stray host
`LD_*` variable before the exec. `exec` keeps the PID, so the
supervisor's signal handling sees the engine, not the wrapper. A
bundle that passes the audit runs on a host of any vintage: the
host's glibc version is no longer a compatibility fact. The only
loads that resolve outside the bundle are the driver libraries.

**The driver allowlist and the audit.** What may resolve on the
host is a named list, per backend, enforced on every build:

- `cpu`: nothing — the bundle is self-contained.
- `vulkan`: `libvulkan.so.1` (the bundle ships the loader anyway;
  the member machine supplies the ICD).
- `cuda12`: `libcuda.so.1` — `libggml-cuda` links the driver API
directly, so it is a real DT_NEEDED edge.
- `rocm` (deferred): `libhsa-*`.

The ICD stack is the wider host surface. Mesa's Vulkan ICD pulls
host LLVM, libdrm, and the X11/Wayland libraries it was built
against. NVIDIA's ICD pulls the rest of the driver userland. Those
loads happen through runtime dlopen from the driver libraries
themselves, never as a DT_NEEDED of a shipped file, so they are
named here rather than enforced.

The audit (`engines/audit`, run by the lane on every extracted
archive) is the structural gate. Every DT_NEEDED of every shipped
ELF must resolve inside the bundle or appear on the allowlist. The
launch shape itself is pinned too: the loader and libc in `lib/`,
the engine and an executable wrapper in `bin/`. A violation fails
the audit, the audit fails the lane, and the release job needs the
lane green. An unhermetic build cannot be signed. The cpu job runs
the audit's `-selftest` before it judges the real bundle: a
deliberately broken bundle must fail the audit. The retired
glibc-floor measurement printed a version and hoped. The audit is
the stronger claim that replaces it.

The metal bundle keeps the flat macOS layout: dyld is the
platform's, and there is no loader to ship. The phase-1 mac pass
can audit it symmetrically.

The tarballs are deterministic: sorted names, zeroed mtime and
owner, gzip without a timestamp. The same derivation input produces
the same bytes, so a signed SHA256SUMS stays valid across rebuilds.
One caveat: the per-pin release tag is `engine-b<build>`. A change
to the archive *builder* that does not move the pin re-clobbers the
same tag with different bytes. The derivation hashes in the version
map move with it, so the map is the record of what the tag points
at right now.

## The version map

`engines/version.json` records backend → build number + archive
derivation hash, plus the pin itself:

```json
{
  "llama_cpp": {"tag": "v1.2.0", "commit": "7b923…", "build": 13368},
  "backends": {
    "cpu":    {"system": "x86_64-linux",   "build": 13368, "archive_drv": "…"},
    "vulkan": {"system": "x86_64-linux",   "build": 13368, "archive_drv": "…"},
    "cuda12": {"system": "x86_64-linux",   "build": 13368, "archive_drv": "…"},
    "metal":  {"system": "aarch64-darwin", "build": 13368, "archive_drv": "…"}
  }
}
```

The derivation hash anchors the build number to bytes the guild can
reproduce. Regenerate it with
`scripts/engine-versions.sh --write` after moving the pin. The verify
job regenerates it and fails on drift, so the committed map can never
lag the pin.

The catalog item floors models against the build number
(`engine_build_min` per model). `hello.daemon.engine` reports the
same number as the bundle's directory. The guildhall refuses to
route a guild-built node below it — the floor is a guild-built-node
fact (#83), and the capacity ad's `engine` object carries the mode
that scopes it.

## Signing

The same ed25519 key that will sign the catalog signs the engine
checksums. The public half is committed at
`keys/guild-engine-signing.pub`. The private half never lands in the
repository: it is the `ENGINE_SIGNING_KEY` secret on the repo, passed
to the lane as the PEM itself.

The release job runs `scripts/engine-sign.sh` over the verified
archives. It writes, next to the tarballs:

- `SHA256SUMS` — sha256 hex, two spaces, filename, one line per
  archive. `sha256sum -c` compatible.
- `SHA256SUMS.sig` — the key's ed25519 signature over `SHA256SUMS`.

A member verifies a download. The public key comes from the
repository (`keys/guild-engine-signing.pub`) or from a copy the
member already trusts. The key shipped inside the release is a
convenience copy. An attacker who can swap the archives can swap
that key too, so the in-release key cannot vouch for them.

```bash
openssl pkeyutl -verify -pubin -inkey guild-engine-signing.pub \
  -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig
sha256sum -c SHA256SUMS
```

The script verifies its own signature against the committed public
key before it finishes, so the lane cannot ship a set that does not
verify. Rotating the key is: generate a pair, commit the new public
half, update the secret, re-run the lane.

## The CI lane

`.github/workflows/engines.yml`. Cadence: nightly at 03:17 UTC, tags
matching `engine-v*`, or manual dispatch. Never per-PR: CUDA builds
are large and slow, and a PR that breaks `nix/engines.nix` is caught
by the next nightly.

DESIGN's caveat is the lane's order: **verify the matrix at the
pinned rev before trusting the pipeline.** The jobs:

1. `verify-linux` — builds `cpu` + `vulkan`, audits them (the
   structural gate: every DT_NEEDED resolves in-bundle or on the
   driver allowlist; the launch shape is whole), and smokes them.
   `--version` through the wrapper must report the pin. The
   runner's glibc is older than the build's, so that launch is the
   old-host proof itself. The cpu engine then loads the pinned
   stories260K model, answers `/health`, and generates a
   completion. The job checks the version map's freshness.
2. `verify-cuda` — builds `cuda12` (the long job), audits it, and
   asserts the version through the wrapper. No startup smoke: the
   runner has no NVIDIA GPU. The bundled CUDA runtime is checked
   structurally, and cuobjdump asserts the fatbin carries every
   architecture of the pinned matrix.
3. `verify-macos` — builds `metal` on the arm64 macOS runner. The
   runner has real Metal hardware, so this is a full startup smoke.
4. `release` — needs all of the above plus `mock-lane`. Builds the
   beadle tarballs for every served platform (linux/amd64,
   linux/arm64, darwin/amd64, darwin/arm64, through the flake's
   `.#go` toolchain), stages all eight archives with the version map
   and public key, signs the SHA256SUMS with the guild key, verifies
   the signature, and attaches the set to the per-pin GitHub
   release.

## The behavior lane

Issue #57's e2e harness is the test half of the signing gate. A
bundle is signed only when both lanes were green on exactly the
artifacts being signed.

The **mock lane** (`scripts/mock-lane.sh`, the `mock-lane` job in
both workflows) runs on every push. It runs again in the engines
workflow at the commit a release signs. Real guildhall, real beadle,
real supervisor, fake engine: the lane pins the dial → chat → meter
cycle. The pins are the SSE shape, the exact text, the usage counts,
survival of an abandoned stream, and the ledger's exact credits.

The **behavior lane** is the driver at `beadle/e2elane`, built and
run by `verify-linux`. It drives the pinned cpu bundle through the
real engine supervisor in spawn mode. The supervisor spawns the
bundle's wrapper (`bin/llama-server-run`, which launches the
engine through the bundled loader) and gates the spawn on a
freshly minted signed catalog. Only a benchmarked, healthy node
may serve the suite.
The checks:

- **Template** — `/apply-template` renders the pinned messages, and
  the render must equal `engines/lane/golden/template.txt` byte for
  byte. The goldens pin what the pinned GGUF's own chat template
  produces.
- **Completion** — greedy decoding must reproduce
  `engines/lane/golden/completion.txt` exactly. Temperature is 0, the
  seed is pinned, and `--threads` is pinned so core count cannot move
  the arithmetic. The stream and the non-stream body must agree.
- **Slots** — `/slots` reports one slot per configured session, ids
  in order, each with a context.
- **Reasoning** — a grammar-forced emission containing `<think>`
  markers must come back split. The inside of the tags arrives as
  `reasoning_content`, the rest as content, on both the stream and
  the non-stream path.
- **Prefill** — a fresh prompt must prefill above a generous floor.
  The measured rate is recorded in the lane report artifact, not
  asserted.

The lane fails a pinned build loudly. It also proves its own
detection. `-selftest` runs the same checks against a deliberately
broken engine stand-in, and every check must fail there. Two
supervisors pointed at the stand-ins must never reach active. A
check that passes against the broken stand-in fails the lane. The
pinned cpu archive is the only bundle the behavior lane executes;
vulkan and cuda12 are smoked structurally (see the GPU-less runner
caveat, issue #57).

Moving the pin regenerates the goldens. Run the lane with
`-write-golden`, review the diff, and commit it with the pin move.

The e2e real-engine lane points at that release: tag `engine-b13368`
on this repository, assets
`https://github.com/mcdonc/inferguild/releases/download/engine-b13368/<file>`
(the repo is private: download with a token, `gh release download`
handles it). The workflow run also carries the same set as the
`engine-release` artifact for 90 days. GitHub Releases is a mirror;
the channel members install from is the guildhall's, below.

## The release channel

The guildhall is the release channel (issue #54). With
`-release-dir <dir>` it serves CI's staged set at stable URLs:
`/release/<file>` for every artifact, `/release/manifest.json` for
the advertised bundle set, and `/beadle.sh` for the installer. The
flag needs `-catalog-key`. The same guild key that signs the catalog
must have signed the set's `SHA256SUMS`. One key, one trust root.

The guildhall verifies the whole dir at boot, before it serves a
byte. The signature must verify. Every listed artifact must hash
exactly. The dir may hold nothing unlisted. The staged
`guild-engine-signing.pub` must be this hall's own public half. Any
failure refuses the boot. What CI signed is byte-for-byte what
members download.

The set carries the engine bundles per backend
(`llama-engine-<backend>-b<build>.tar.gz`), the beadle tarballs per
platform (`beadle-<goos>-<goarch>.tar.gz`, staged by the release
job above), CI's `version.json`, and the `beadle.version` stamp.
The version files feed the manifest and every update check. A
current `engine-sign.sh` pins them in `SHA256SUMS`; a set signed by
an older one carries them unpinned, and the installer skips their
check. The manifest advertises the current bundle set: the beadle
version, the pinned llama.cpp build, and every bundle's file, hash,
and size. An update check compares a running beadle against that
frame. Old beadles keep serving meanwhile; the relay floors
dispatch with `engine_build_min` (PROTOCOL.md §4).

The installer is `beadle.sh`, served at `/beadle.sh` with the
hall's own URL stamped in. `curl -fsSL https://<guildhall>/beadle.sh | sh`
prints what it will do and asks first. It detects the hardware
through the probe the engine will actually run on (`nvidia-smi -L`,
`vulkaninfo --summary`, `/dev/kfd` plus `rocm-smi`, `cpu` as the
fallback), picks the bundle from the signed sums, verifies the guild
signature and the checksums, and only then installs: the binary to
`/usr/local/bin/inferguild-beadle`, the bundle to
`/var/lib/inferguild/engines/`, the public key to
`/etc/inferguild/guild.pub`, and the sandboxed systemd unit under
the dedicated `inferguild-beadle` user. It never asks for a vendor
SDK. Re-running it updates in place and keeps the token, settings,
and models.

`scripts/release-lane.sh` runs the whole story end to end against
scratch processes, and CI runs it as the release-channel job in
ci.yml.

Caching: the lane pulls from the founder's `mcdonc` cachix cache,
the public `devenv` cache, and `cache.nixos.org`. It pushes to
`mcdonc` through the repo's `CACHIX_AUTH_TOKEN` secret, in daemon
mode — each path uploads as it finishes building, so even a run that
dies mid-CUDA leaves its completed work cached. A second run of the
lane is fast: same pins, same hashes, cache hits, no rebuild.

Disk: the runner's stock ~20-25 GB free space cannot hold the CUDA
closure, so every verify job starts with
[wimpysworld/nothing-but-nix](https://github.com/wimpysworld/nothing-but-nix)
(`cleave`, synchronous purge, pinned by commit). It removes the
preinstalled software the lane never uses and pools the disk into a
compressed Btrfs `/nix` of about 120 GiB on the Linux runners (more
on macOS). Nix's `build-dir` points at the reclaimed volume on
Linux, so the builds themselves land there too.

## Attach mode: an engine the member already runs

Attach mode is the installer's second path (issue #80). The member
already runs an OpenAI-compatible engine: vLLM, Radiance,
llama-server, or Ollama. The beadle points at it instead of
installing a bundle:

```sh
curl -fsSL https://<guildhall>/beadle.sh | sh -s -- \
  --engine-url http://127.0.0.1:8000 --model qwen3-32b
```

The engine config carries both shapes. Command mode spawns the
guild's bundle. Attach mode points at a URL the beadle probes but
never owns. Its models are a map (#81): each id resolves to its own
`url`, or to the shared one when it has none. One URL with several
ids covers a swap-on-demand fleet (Radiance). A url per id covers
engines that serve one model per process (vLLM):

```json
{
  "identity": "attached",
  "url": "http://127.0.0.1:8000",
  "parallel": 4,
  "models": [
    {"id": "qwen3-32b"},
    {"id": "gpt-oss-20b"}
  ]
}
```

```json
{
  "identity": "vllm 0.8",
  "models": [
    {"id": "qwen3-32b", "url": "http://127.0.0.1:8000"},
    {"id": "llama-3.3-70b", "url": "http://127.0.0.1:8001"}
  ]
}
```

Each distinct URL is probed on its own, like spawn mode's per-child
ports. Ids sharing a URL share its slot counts. The first URL whose
health answer carries a device labels the advertisement's gpu
object, and the OS probe covers the nodes that report none. A URL
that stops answering drops its own ids from the advertisement, and
the node goes unhealthy with it. Spawn mode has the same N-engine
rule: one dead child takes the whole node with it.

The flags:

- `--engine-url URL` selects attach mode. The engine stays the
  member's: its lifecycle, its weights, its formats. The beadle
  probes health, benchmarks, meters guild jobs, and pauses. It
  never spawns or restarts the process.
- `--model ID` is a model the engine serves. Repeat the flag for
  several ids behind the one URL (#81). Each entry resolves to
  `--engine-url` unless a hand edit gives the model its own `url`.
  A re-run keeps an existing config's models.
- `--engine-identity S` labels the engine, such as `vllm 0.8` or
  `radiance 1.4`. Labels are printable ASCII. The default is an
  existing config's identity, or `attached`. The label's first word
  is the family the advertisement carries (#83). Name the engine
  when you know it: the family of an unnamed engine reads
  `attached`.

The advertisement carries the engine's identity (#83). The family is
the label's first word. The version prefers the engine's own answer:
the beadle probes `GET /version` (vLLM's self-report shape) and
reports what the engine says, falling back to the label's version
half when the engine offers none. A restarted engine at a new version
moves the next heartbeat's advertisement. `hello` keeps the config
string: hello is sent before the first probe.

`engine_build_min` judges guild-built nodes only. The floor is the
pinned llama.cpp bundle's build number, and a member's own engine is
not that bundle. The beadle's load gate skips the floor in attach
mode, and the guildhall skips it for nodes whose advertisement's
`engine.mode` is `attached`. Both ends must run this code for that
to hold: a pre-#83 beadle or guildhall still treats an attached node
as guild-built and floors it.

`parallel` is the engine's concurrency (issue #82). The probe reads
`/slots` when the engine offers one, as llama-server does. Engines
without that endpoint (vLLM) advertise the configured `parallel`
instead. The value is optional. The default is one slot. A
command-mode config must not set it: there each child sizes itself
with its model's own `parallel`. A model-level `parallel` in an
attach config is the pre-#82 shape and is refused: move the value
to the config's top level, beside `url`.

Slots are engine-level concurrency, never per-model. Every model one
engine serves advertises the same count, whatever the source of the
number.

A swap-on-demand engine (Radiance) serves a fleet behind one port.
A model it has not loaded yet is still advertiseable. The first
request pays the model's load time. In practice that request is the
beadle's own benchmark: the node reaches `active` only after a
benchmark passes. The load therefore lands on the beadle, not on a
guild job.

Local-first holds in both modes. The member's own use goes straight
to their engine at localhost and never passes the guildhall. The
manual pause stops and restarts guild serving against any server.
The automatic contention pause is narrower. It reads `/slots` to
pick a measurement slot. An engine without that endpoint has no
automatic pause. The manual pause covers those engines.

The trust gate is the assurance ladder (#79, #84). A model whose
weights the beadle hashed advertises `hash-verified` and carries the
manifest digest, exactly as the verify-before-load rule (#43)
requires. An attached model with no local artifact advertises
`declared`: the catalog names the id, the member stands behind what
their engine loaded, and the ad carries no digest. A declared model
routes only where policy allows it. The guildhall's
`-assurance-floor` and the requester's `x-guild-assurance-min`
header both set the dispatch floor, and the stricter one wins. The
default floor is `declared`, which routes every rung the ads carry.
An operator who wants #43's old posture back — only hashed weights
route — sets `-assurance-floor hash-verified`. That floor's proof is
the signed catalog: the digest gate checks the advertised digest
against the manifest, and with no catalog configured nothing is
attestable, so the floor then judges the rung's word alone. The
`challenge-verified` rung has its beadle half: a beadle answers the
guildhall's signed probe sets through the engine's OpenAI surface
(PROTOCOL.md §9, #91). The rung itself still waits on the
guildhall's verification half (#90): no verdict mints yet, and the
guildhall refuses the value at arrival until it can. The attached
node's MUST-send rule has the usual upgrade caveat: a beadle that
predates the field sends no assurance on an attached frame, and an
upgraded guildhall refuses its advertisement until the beadle
updates. Both ends must run this code for an attached node to
advertise at all.

An attach config can name a model's weights. The `container` field
is the catalog artifact set the engine loads: `safetensors`, `rad`,
or `gguf` (#89). The `path` field is the directory that set lies in;
an HF snapshot directory is the common case. The beadle hashes every
file the signed set names inside that directory, in place. Nothing
is fetched: the engine already holds the weights, and a download
would vouch for bytes the engine never loaded. A missing file
refuses the model. A clean hash advertises `hash-verified` with the
set's manifest digest (the ladder's hash rung, #79) instead of
`declared`. The guild's bytes, the member's engine. The installer
never writes this shape, and it refuses one in a kept block.

Plain installers refuse the crossing in both directions. A bundle
install over an attach config is refused, and an attach install
over a guild-built config is refused: each mode's models belong to
the other's layout.

## What this is not yet

The beadle consumes none of this directly, except through the
installer. The `go:embed` fallback engine is a later subissue. The
beadle's own update check against the manifest is not built; the
manifest is its data. `engine_build_min` per model in the catalog is
the catalog item. This pipeline mints the number that item floors
with.
