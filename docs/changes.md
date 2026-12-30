# Changelog

All notable changes to inferguild are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions are
tagged `vX.Y.Z`.

## \[Unreleased]

### Added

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

- Every guildhall page shares one visual language (#501). The
  stylesheet in `internal/web` holds the palette in CSS custom
  properties, with a dark scheme under `prefers-color-scheme`.
  Links, buttons, and code blocks share one accent. Inputs get a
  border that clears 3:1 against their fill. Text inputs stack
  under their labels. The three tables' header rows take a rule in
  the text colour. The layout carries `lang="en"` and a viewport
  meta. No page adds inline styles or per-page CSS.

### Removed

- The login page's explanatory paragraphs (#503). The page shows
  the header, the member token field, and the log in button. The
  session and cookie rules the paragraphs carried stay in
  `docs/rest-api.md`.
