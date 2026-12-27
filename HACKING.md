# Hacking on inferguild

This is the developer's entry point. It takes you from a bare machine
to a running inner loop. The project's story and its design live in
[README.md](README.md) and [DESIGN.md](DESIGN.md). This document
covers setup and the daily loop only.

## Prerequisites

You need Nix with flakes enabled, and the devenv package manager.
Install both once:

```bash
sh <(curl -L https://nixos.org/nix/install) --daemon   # Nix, if absent
nix profile install nixpkgs#devenv
```

That is the whole list. The official Nix installer leaves flakes off.
devenv needs them. Enable them in `/etc/nix/nix.conf` by setting
`experimental-features = nix-command flakes`. The Go toolchain, sqlc,
golangci-lint, gofmt, and gocyclo come from `devenv.nix`, and
`devenv.lock` pins them. Dev and CI share the identical toolchain.

## Enter the environment

From the repo root:

```bash
devenv shell
```

Every command in this document runs inside that shell. From outside,
prefix each one with `devenv --quiet shell --`. The scripts under
`scripts/` refuse to run outside the shell. Each one checks for the
devenv environment and exits with a pointer.

The Go module cache lives in `~/.cache/inferguild/go-mod`, shared by
every checkout. The `enterShell` block in `devenv.nix` explains why.

## Build

```bash
build        # the compile check: go build ./...
make build   # version-stamped binaries in bin/guild and bin/guildhall
```

`build` is what CI runs. `make build` stamps the version from git
describe. The Makefile header explains the stamping.

## The inner loop

```bash
devenv up
```

Three processes start: the guildhall (the control plane), the guild
daemon, and a mock engine. The daemon connects to the hall,
advertises the mock model, and serves jobs. A chat request through
the hall's relay exercises the whole loop:

```bash
curl -N http://127.0.0.1:8093/v1/chat/completions \
  -H 'content-type: application/json' \
  -d '{"model":"mock-8b-q4","stream":true,"messages":[{"role":"user","content":"hello guild"}]}'
```

The comments in `devenv.nix` carry the loop's details: how the
catalog key is minted on first run, what the dev node-tokens file seeds, and how
to reset the dev ledger when the balance runs out.

## Tests

```bash
go test ./...       # the whole suite
make restore-drill  # the backup restore drill (issue #56)
```

CI runs the same suite in the same lock-pinned shell.

### Fuzz tests

Every parser that faces untrusted input has a fuzz target. The
targets cover the protocol frames and the chat-request unmarshalers,
the catalog document and the guild key (both halves), the relay's
request body, the config loaders, the token and key parsers, plus
the page templates the guildhall renders. The seed corpora
run with the suite. CI runs each target through a short mutation
pass.

To fuzz one target by hand:

```bash
go test ./protocol -run '^$' -fuzz FuzzDecode -fuzztime 30s
```

When the fuzzer finds a crash, it minimizes the input and reports it.
The input stays in the fuzz cache. Add it to the target's testdata
corpus as a regression test before a new target lands.

## Pre-commit hooks

The hooks are declared in `devenv.nix` and installed through
git-hooks.nix. They run on every commit:

- `nixpkgs-fmt` and `gofmt` rewrite Nix and Go sources at commit
  time.
- `go-vet` runs `go vet ./...` over the staged Go files.
- `gocyclo` fails when a runtime function's cyclomatic complexity is
  over 15. Test files are exempt.
- `golangci-lint` runs dupl (duplicate code, threshold 100 tokens),
  lll (80-column lines), revive (file-length cap), and the
  unused-code check (#373). It also runs the correctness linters:
  staticcheck, errcheck, errorlint, unparam, gocritic, ineffassign,
  wastedassign, copyloopvar, and misspell (#425). It verifies its
  config on every commit. `.golangci.yml` carries the scope
  decisions.
- `sqlc` regenerates `internal/ledger/queries/` and fails when the
  committed code drifted. The regenerated files are already in your
  working tree. Stage them and commit.
- `prose-lint` checks the banned-verb tells in the root chapters, docs/, and the READMEs.
  The docs section of AGENTS.md carries the full prose rules.

## Dev lanes

Each lane runs an end-to-end journey against scratch processes. Run
one from inside the devenv shell. Each script's header opens with the
story it pins:

- `attach-lane`: `guild attach` mints the node identity and writes
  the engine config. The daemon serves on its first hello.
- `catalog-lane`: keygen, boot, catalog.update, verify-before-load,
  a chat request billed at the manifest price, and a catalog edit
  republished without a restart.
- `guild-lane`: the consumer journey. Invite, join, member token, API
  key, and a revoked token that stops answering.
- `mock-lane`: the real binaries around a fake engine. Pins the
  connect, chat, and meter cycle and the SSE stream's shape.
- `token-lane`: API-key mint and by-name revoke. The chat endpoint
  answers an API key and refuses everything else with 401.
- `signup-lane`: the browser journey. The signup form mints the
  member token exactly once.
- `absence-lane`: the doorbell. Holds and dead-node mails, against a
  scratch SMTP relay.
- `release-lane`: the release channel. A staged set served from
  `--release-dir`, fetched and verified the way a bare machine does.
- `chaos-lane`: random kills under live traffic. SIGKILL hits the
  guildhall, the daemon, the engine, or the mail sink mid-traffic;
  the stack must recover on its own, and `dev/ledgercheck` must
  hold every ledger invariant at the end. `SEED` and `ROUNDS`
  control the run.

## Where the detail lives

This document is the map. The territory carries the detail:

- `devenv.nix`: the environment, the processes, and the hooks, with a
  comment on every decision.
- `Makefile`: the build and restore-drill targets.
- `scripts/*.sh`: each header opens with the story the script tells.
- [DESIGN.md](DESIGN.md): the design, including "Nix is for makers",
  the build-side rationale.
- [PROTOCOL.md](PROTOCOL.md), [ENGINES.md](ENGINES.md),
  [JOINING.md](JOINING.md), and [CONCEPT.md](CONCEPT.md): the wire
  protocol, the attach contract, the member journey, and the concept.
- [AGENTS.md](AGENTS.md): the command patterns and the docs prose
  rules. Written for coding agents, but accurate for humans too.
- [issue #1](https://github.com/mcdonc/inferguild/issues/1): the
  phase-0 checklist.
- The docs site: the `docs` devenv command previews it locally. The
  published home is https://mcdonc.github.io/inferguild/ (#374).