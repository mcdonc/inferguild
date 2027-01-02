# Changelog

All notable changes to inferguild are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions are
tagged `vX.Y.Z`.

## \[Unreleased]

### Added
- The common box's depth on a member route and a guild verb
  (#582). `GET /box` answers the box's balance as JSON to any
  member's token. The depth is the guild's shared number, but it
  is not for the street. `guild box` reads it from the running
  hall, the token resolving and traveling the way every member
  verb's does. The sweep log cannot reconstruct the depth: draws
  debit the box and gifts can credit it. `guildhall box` and
  `guildhall sweep --preview` stay, reading the ledger file with
  the hall down.

- The founder governance acts moved to the guild command (#580):
  `guild member elevate`, `guild member opt-out`, `guild member
  opt-in`, `guild member draw-cap`, and `guild gift`. The hall
  answers them on five founding-cohort-gated routes —
  `POST /members/{name}/elevate`, `POST /members/{name}/opt-out`,
  `POST /members/{name}/opt-in`, `POST /members/{name}/draw-cap`,
  and `POST /gift` — each reusing the founder gate and calling the
  same ledger method the one-shot called, so the assembly's reason
  lands in `member_events` verbatim. The five now require the hall
  to be up; the story for a decision made while it is down is to
  bring it up first.

- The joined page links the docs (#575): the welcome page after an
  invite is accepted carries a link to the published docs near the
  top, above the member token. The URL is the same fixed address the
  invite mail and the foyer front page carry. The one-URL guard pins
  the joined page's copy too.

- The on-redeem hook (#573): `--on-redeem-cmd` configures a command
  the hall runs after a successful invite redemption. The hall
  passes the member's name, email, and invite code as separate argv
  entries, runs the command without a shell, and logs the outcome.
  The run is best-effort: it never blocks the redeem's reply, and a
  failing command never fails the redeem. A boot check refuses a
  command that is not executable. The NixOS module exposes it as
  `services.guildhall.onRedeemCmd`.

- The `params` engine-config field and the `--params` intake flag
  (#539): the model's parameter count, a proposal's declared fact.
  Zero is the honest unstated value; a negative count refuses at
  load and at intake.

- The cosign doorbell (#517): a draft that enters the
  pending-cosign queue mails every member eligible to cosign it.
  The mail carries the invitation's id, sponsor, invitee,
  mailbox, and reason, and the `guild invite show` and
  `guild invite cosign` commands. Eligibility is recomputed at
  draft time: cohort members and members past the cosign share,
  the sponsor excluded, and the founder on the same rule. The
  mail goes over the notify transport (#121's flags). Mail off
  or a failed send never fails the draft, and `guild invite
  pending` stays the fallback. A founder's self-executing draft
  sends nothing.
- The docs link in the invite mail and the foyer (#513): the mail
  points invitees at the published docs, and the foyer front page
  links them too. The URL is one fixed address for every hall, not
  per-hall config. A test pins the copies of the URL to one
  another.
- The member roster (#509): `guild members` lists the guild's current
  members — the name and who vouched for each. The hall answers
  `GET /members` to any valid member token: visibility is not
  eligibility, and the row carries no address, email, groats, or
  standing. The common box, the dev member, and disabled members are
  out of the roster. `guildhall member list` stays the founder's
  richer read.
- Windows builds for `guild` and `guildhall` (#418): the release
  set gains `windows/amd64` and `windows/arm64` tarballs (holding
  a `.exe`), the POSIX-only syscalls gained platform seams
  (`internal/lockfile` uses `LockFileEx` on Windows,
  `guild`'s state-dir probe uses a create-and-remove check), and
  the docs' platform lists and download instructions cover
  Windows.
- The release channel's index page (#464): `GET /release/` lists
  every artifact the channel serves. The listing covers the guild
  and guildhall bundles per platform, the checksums, the version
  stamp, and the trust root. Each entry links to its file. The
  bare `/release` redirects to the index.
- The member delist (#473): `guild catalog delist <model>` pulls the
  member's own entry out of the Book of Rates. The hall answers "their
  own model" from the blessing's provenance. An entry the founder added
  by hand has no owner and is refused. The delist also reaches the
  member's connected nodes. Each drops the model from its engine config,
  so a restart does not re-propose it. The reply counts the machines the
  directive reached.
- The invite mail carries a pointer to the agent recipe (#482):
  after the signup link, the mail points at `<origin>/guild-recipe`.
  A hall with no release set serves no recipe, and its mail omits
  the pointer. The joined page, JOINING.md, and the README show
  the recipe URL where joiners look for it.
- A configurable health probe path (#505): `health_path` in the
  engine config is the path the shallow probe GETs instead of the
  contract's `/health`. K8s-shaped engines that answer `/healthz`
  set it. `guild attach` and `setup write` carry `--health-path`,
  which the config records, and a changed value warns. The value is
  a bare path. A run stating a bad one refuses at intake, and the
  boot path refuses a hand-edited one: no leading slash, whitespace,
  a control character, a query, or a fragment.

### Changed

- Member binary downloads come from the GitHub releases (#596):
  the joined page's one-liner and the docs' fences point at
  `releases/latest/download/`, and every hall serves the same
  pointer — the pages no longer gate the fetch line on the hall's
  release channel. The checksum verify step survives: the release
  workflow already attaches the stable asset names and
  SHA256SUMS. The catalog trust root stays on the hall: `guild
  attach` still pins it from the hall's release route, so each
  guild's key still travels with that guild.

- The hall derives the catalog trust root it serves (#596): with
  `--catalog-key`, the hall serves the public half of that key at
  `/release/guild-engine-signing.pub`, with or without a staged
  release dir. The derived half is the half that signs, so a
  staged copy cannot drift from the key. When both are up, the
  derived route wins for that one name. A key file that will not
  load refuses the boot.

- The agent recipe moved to a dedicated docs page (#596):
  `docs/recipe.md`, a new nav entry. The invite mail and the
  joined page point at the docs page, and the recipe keeps the
  `<guildhall>` placeholder for the attach step — the page cannot
  know a member's hall URL. The hall's `/guild-recipe` route
  301-redirects to the docs page instead of serving a stamped
  copy, so no second copy drifts. JOINING.md's intake section
  links to the page instead of carrying a second copy.

- `guild gift` no longer takes `--floor` (#580): the hall's own
  `--floor` gates the giver, the same number the daemon enforces.
  An override on the call could only disagree with the daemon.

- The performance-tier system is gone (#577): the t1-t5 tier
  table no longer prices, admits, or bands models. A blessed
  entry is stamped with the flat rate — 5 groats per 1k input
  tokens, 10 per 1k output — and the founder's `--price`
  override stays. The #62 minimum-decode-speed gate is removed
  with its machinery; a node's measured decode rate no longer
  affects routing. The plausibility ceiling resolves from the
  entry's `tok_s_ceiling` against a flat 1200 tok/s default,
  far above honest hardware — the founder lowers it per model
  by hand. The wire's `tier_min` field is retired but stays on
  the wire, never populated: a pre-#577 daemon's re-marshal of a
  new catalog reproduces the signed bytes, so old daemons keep
  accepting new catalogs across a hall upgrade — no fleet-freeze
  window. A pre-upgrade founder file's values are stripped at
  load with a warning and heal on the next write. `guild
  catalog approve` loses `--tier`.

- The guild daemon's engine-config load strips the hash lane's
  retired `container`, `path`, and `file` fields with a warning
  instead of refusing to boot (#566): a pre-#539 config no longer
  crash-loops the daemon — and blocks the `nixos-rebuild switch`
  that would fix it. The delist directive strips them too, healing
  the file; `guild setup write`'s boot-path validation still refuses
  them, so the write path does not write dead fields.
- The hall's catalog load strips the retired `files` and
  `artifacts` blocks with a warning instead of refusing to start
  (#563): a pre-collapse state file no longer crash-loops the
  hall, and the file heals on the next write — the bless merge
  and the delist both re-marshal the stripped view. The strict
  half of #536 stays: Validate, Sign, and Verify still refuse a
  populated block whole, and a daemon's refusal of a
  manifest-carrying body (#542's window) is untouched.
- The daemon's proposal lane is one lane of declared facts (#539):
  a proposal carries model id, quant, context, parameter count,
  and the serving box's VRAM — the declared gpu's value (#481),
  or the OS probe's measurement for a local member. Nothing is
  measured or hashed; the `hash-verified` rung's daemon machinery
  is gone and every model answers the declared rung with an empty
  digest (#536's collapse, wire half in #541). An engine config
  naming `container`, `path`, or `file` refuses at load. The
  guildhall module's `assuranceFloor` option drops the retired
  `hash-verified` word from its enum (#543): the hall refuses it
  at boot, and the module now refuses it at the eval.
- `guild attach` and `setup write` take the merged intake — id,
  quant, context, params, the gpu declaration, the url, the
  identity — and `setup locate` and `setup check` are gone; their
  purpose was hash-lane intake. The gpu declaration is optional
  for every config: a local member's OS probe labels the node,
  and a member pointing at a remote box without declaring the
  serving box's gpu is warned at intake.
- Every guildhall page shares one visual language (#501). The
  stylesheet in `internal/web` holds the palette in CSS custom
  properties, with a dark scheme under `prefers-color-scheme`.
  Links, buttons, and code blocks share one accent. Inputs get a
  border that clears 3:1 against their fill. Text inputs stack
  under their labels. The three tables' header rows take a rule in
  the text colour. The layout carries `lang="en"` and a viewport
  meta. No page adds inline styles or per-page CSS.
- The founder may delist any catalog entry (#504). `guild catalog
  delist` used to refuse an entry no proposal of the caller's stood
  behind, and told the caller to ask the founder. An entry the hall
  booted with from the seed has no owner, so the founder could not
  remove it through the CLI. The founder (the `--founder` name or
  the founding cohort) now pulls any entry. The delist tells every
  connected node in the hall to drop the model, since a seeded
  entry is on whosever machine serves it. The reply carries
  `founder: true`. The founder's pull of a member's entry leaves an
  event on the member's history. A member who does not own the
  entry still gets the refusal, which now says the command the
  founder runs.

- `guildhall member list` shows the founding cohort (#516). A member
  whose elevation mark is set carries a trailing `founding cohort`
  tag. The rest of the line is unchanged. The cohort was visible
  only in the ledger before this.

- The `--parallel` flag on `guild attach` and `setup write`
  (#531): a member states the engine's concurrency at intake,
  the number the daemon gates jobs on when the engine speaks no
  `/slots` (#82, #381), instead of hand-editing engine.json. A
  stated value replaces the standing one and notes the change.
  An absent flag keeps it. A replaced value also names the
  restart that applies it: the daemon reads engine.json at boot.
  A value below one refuses at intake. A no-model attach run now
  reaches the re-point pipeline when it states any engine-level
  fact, not only a URL. A health path or a credential alone
  lands on the config too.

- An attach-mode engine config that omits `parallel` advertises two
  slots instead of one (#526). The fallback reads the absent field
  as 2, the number #382 settled on for engines that speak no
  `/slots`. An explicit `parallel: 1` still advertises one slot.

### Removed

- The flake's `releaseSet` output and `nix/release-set.nix`
  (#596): the binaries members download are built by CI and
  attached to the GitHub releases, so the in-tree path that kept a
  hall's directory fresh is gone. The hall's release-channel code
  stays: `internal/release`, the `--release-dir` flag, and the
  module's `releaseDir` option still serve the binaries for
  members on older pages. The catalog trust root comes from
  `--catalog-key` instead (see Changed).

- The `guildhall` one-shots for the five governance acts (#580):
  `member elevate`, `member opt-out`, `member opt-in`, `member
  draw-cap`, and `gift`. One way to do each act. `member disable`
  and `token issue` stay local by decision: the disable sweep is
  credential surgery that keeps working with the hall down, and an
  API that needs a token cannot mint the first token.

- The login page's explanatory paragraphs (#503). The page shows
  the header, the member token field, and the log in button. The
  session and cookie rules the paragraphs carried stay in
  `docs/rest-api.md`.
