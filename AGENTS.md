# agent instructions

Project-specific guidance for coding agents working in this repo.

## Prefix most commands with `devenv --quiet -O dotenv.enable:bool false shell --`

This project uses [devenv](https://devenv.sh) (Nix-based) for its dev environment. **Every command that touches the project toolchain must be run through the devenv shell**, including git. The toolchain — Go, pre-commit hooks, etc. — only exists inside the shell.

```bash
devenv --quiet -O dotenv.enable:bool false shell -- git commit -m "..."
```

The flags: `--quiet` suppresses noisy devenv output; `-O dotenv.enable:bool false` disables dotenv loading; `shell --` launches an ephemeral shell with the full environment, runs the command, and exits — this is the pattern agents should use for one-off commands. (`devenv shell` with no `--` drops into an interactive shell; not useful for non-interactive agents.) This applies to **all** commands: builds, tests, lint, `git`, `podman`, `flutter`, `gh`.

A long-running interactive `devenv up` (backend + proxy + workspace image build) is a human-facing workflow; agents generally don't run it. If you need the backend up for something, ask.

## Run the coverage gate before pushing

A green `go test ./...` is not a green tree. The suite passes with
uncovered statements, the pre-commit hooks do not check coverage,
and the CI `devenv` job is otherwise the first place a coverage gap
surfaces. The gate runs the test suite itself with coverage
enabled. It is the only test run you need before pushing.

```bash
devenv --quiet -O dotenv.enable:bool false shell -- ./scripts/coverage-gate.sh
```

It enforces the 100% statement invariant (#438) against
`scripts/coverage-exclusions.txt`, and it fails on any uncovered
statement the list does not hold. Cover new statements with tests.
Only structurally unreachable arms belong in the exclusions file,
each with its reason recorded there.

## Retiring a signed wire field: keep the field, empty

The catalog's signature covers canonical JSON that the receiver
re-marshals through its own struct (PROTOCOL §4). Deleting a field
from `protocol.ModelEntry` moves those bytes: an old daemon's
re-marshal emits a field the new hall signed without, the
signature fails, and every catalog.update is refused wholesale.
The catalog freezes fleet-wide behind a hall upgrade, and the hall
sees nothing — the push has no NACK.

Retire the way #536 retired `files`/`artifacts` and #577 retired
`tier_min`:

- Keep the field on the wire struct in its old slot with its old
  tag (`omitempty` moves bytes too). Never populate it; nothing
  reads it.
- `Load` strips a populated value with a warning and the file
  heals on the next write (#563); `Validate`/`Sign` refuse one, so
  the hall never mints dead bytes. Daemon-side `Verify` stays
  lenient: a new daemon must keep verifying an old hall while the
  hall upgrades last. Weights were the exception (#542).
- Pin both directions in tests: the old-struct re-marshal equals
  the new canonical bytes, and the store accepts an old hall's
  populated body. Old-shape test structs keep the retired field —
  a gutted old struct pins nothing.

This rule covers the signed body only; unsigned frames tolerate
drift through the unknown-field rule. Deleting the field outright
is a deliberate break: it needs a rollout-consequence paragraph in
PROTOCOL.md and a compat test pinning the refusal.

## Docs prose: plain sentences

The root chapters and `docs/` read as machine-written when every sentence carries
three facts, two em-dash asides, and a verb no human picks. Operator
docs are instructions: write the simple sentence, and add complexity
only when the simple sentence is wrong. Docstrings keep their own
voice; this rule is for these chapters and `docs/`.

- **One fact per sentence.** A sentence that states the behavior, its
  reason, and its exception wants to be three sentences. Break it.
- **No em-dash interjections.** "A bare `msks` — no arguments at all —
  launches the tree" is two facts jammed into one slot. Use a
  parenthesis, a comma, or a new sentence. Literal values (`msks —
{workspace}`) are exempt: they are content, not prose.
- **Unstack the relative clauses.** "the count of mounts the daemon's
  derived state holds unresolved" makes the reader hold three nouns
  in the air. Write "how many of the workspace's mounts are
  unresolved."
- **Plain verbs.** Files, settings, and commands _are_, _show_,
  _use_, _run_, _fail_, _report_. Nothing "names" a path, no option
  "rides" a command, no value "lands" in a cache, no key "sits" on a
  binding. "Names" is the strongest single tell: the tui.md rewrite
  removed 23 uses of it. "Ride" (every form) and "dial" (verb and
  noun) are banned outright (#872): a value is _sent as_ the header,
  a client _connects to_ the socket, the connection _is made as_
  `root`. Never "rides as", "dials", or "the dial is `root`".
- **Cut the filler.** "simply", "just", "note that", "it is worth
  noting" add nothing. Delete them.
- **No extraneous information.** Cut content the reader does not need:
  history, tangents, justifications, restatements of what the text
  already shows. A sentence that does not help the reader operate the
  software or understand its behavior gets deleted.
- **No `, so` or semicolon hinges on long sentences.** A comma-plus-so
  or a semicolon that joins two complete sentences is a sentence break
  waiting to happen: end the sentence there and start a new one. Save
  `, so` for short sentences whose cause and effect fit in one breath.
- **Parentheses carry one aside, briefly.** A parenthetical that holds
  a clause of its own, or parentheses that make up most of a sentence,
  are a sentence in hiding. Promote the content to its own sentence.
  A short parenthetical (a name, a path, a quick gloss) is fine.

```markdown
Wrong: A workspace whose mounts skip carries a marker in the status
column — `✗1 stopped` — the count of mounts the daemon's derived state
holds unresolved; the marker stands until the config and the row agree
again, and the mounts chapter names every kind of skip and its reason.

Right: A workspace with unresolved mounts shows a marker in the status
column: `✗1 stopped` is how many of the workspace's mounts are
unresolved. The marker clears when the config and the workspace agree
again. The mounts chapter lists every kind of skip and its reason.
```

```markdown
Wrong: Both guests export `SSL_CERT_FILE` (a bundle of the platform's
own roots with the CA appended; the variable replaces the default
lookup, so it must carry both), `NODE_EXTRA_CA_CERTS` for node-based
clients, and `GIT_SSL_CAINFO` pointing at the same bundle for git.
NixOS's `/etc/profile` reads no `profile.d`, so its sanctioned
`/etc/profile.local` hook sources the same exports; that also brings
the LLM proxy's environment alive there.

Right: Both guests export three variables for the interception CA.
`SSL_CERT_FILE` points at a bundle of the platform's own roots with
the CA appended. The variable replaces the default lookup, so the
bundle must carry both. `NODE_EXTRA_CA_CERTS` serves node-based
clients, and `GIT_SSL_CAINFO` points git at the same bundle. NixOS's
`/etc/profile` reads no `profile.d`. Its sanctioned
`/etc/profile.local` hook sources the same exports, which also brings
the LLM proxy's environment alive there.
```

The wrong/right pairs are actual before and after sentences from the
chapters. A docs sentence over roughly 30 words, or carrying more
than one aside, or hinging on `, so` or a semicolon between two full
sentences, or hiding most of its content in parentheses, is a rewrite
signal: re-read it as a reader and split it.

The chapters are the voice anchor. Read one before writing, such as
`docs/JOINING.md`, and match its register: short declarative
sentences, plain verbs, one idea at a time. When a sentence reads
unlike the chapters, split it or simplify it until it does.

## Pull request titles

- Every PR created to address a GitHub issue must include that issue's
  number in the PR title, as a parenthesized suffix — e.g.
  `Add DNS search domains (#2055)`. GitHub appends the PR's own number
  at squash-merge time, so the issue number in the title is what ties
  the PR back to its originating issue in lists, history, and
  notifications.
- This applies to every PR opened from a `gh issue` (via `/workon`,
  `/stackon`, or directly) — check the title before `gh pr create`.

## Closing the issue on merge

- The PR body must contain the exact phrase `Closes #<issue>` (or
  `Fixes`/`Resolves #<issue>`) for the originating issue. GitHub closes the
  issue automatically only on those keyword forms; near-misses such as
  "closing #3447" do nothing, and the issue stays open after the merge
  until someone closes it by hand.
- Put the phrase in its own sentence in the Summary (e.g. "Closes #2055."),
  and check the issue state after merging; if it is still open, close it
  with a comment recording the landing commits.
