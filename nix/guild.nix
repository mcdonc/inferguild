# The guild package (issues #76, #157): the repo's Go build of
# ./guild, stamped and static like `make build` produces it — one
# binary carrying the member verbs and the serving daemon. The
# NixOS module (nix/module-guild.nix) wraps it; the flake's
# packages output exposes it as .#guild with the git version baked
# in.
{ lib
, buildGoModule
, # The version the binary reports on --version. The flake's packages
  # output passes the git rev; the module's default build stamps
  # "unstable" (a store copy carries no .git to describe).
  version ? "unstable"
,
}:

buildGoModule {
  # A stable store name (#177): the rev belongs in the binary's
  # --version stamp (ldflags below) and passthru.rev, not the
  # derivation name. `guild-<rev>` made every closure diff read as
  # a rename, and a dirty tree produced `-dirty` names that
  # recurred across unrelated rebuilds.
  name = "guild";

  # The flake source itself: this file is imported from the flake, so
  # ../. is the repo root in its store copy (only tracked files).
  src = ../.;

  subPackages = [ "guild" ];

  # No cgo (#16): the guild is a fully static binary — the same
  # build the release lane cross-compiles.
  env.CGO_ENABLED = "0";

  ldflags = [
    "-s"
    "-w"
    "-X main.version=${version}"
  ];

  # One Go module covers both binaries (one go.mod at the repo
  # root), so this is guildhall.nix's hash.
  vendorHash = "sha256-UJOxOvWCIgcTOAsk8SxqSY8KHrg01J9sZdPvp+VHCac=";

  # The stamping rev, for consumers that want it declaratively
  # (#177). The literal "unstable" for the module default build,
  # which passes no version.
  passthru.rev = version;

  meta = {
    description = "inferguild guild — the member command: the member verbs and the serving daemon in one binary";
    mainProgram = "guild";
    platforms = lib.platforms.unix;
  };
}
