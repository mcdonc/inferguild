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
