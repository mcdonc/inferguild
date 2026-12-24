# The guildhall package (issue #77): the repo's Go build of ./guildhall,
# stamped and static like `make build` produces it. The NixOS module
# (nix/module-guildhall.nix) wraps it; the flake's packages output
# exposes it as .#guildhall with the git version baked in.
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
  # derivation name. `guildhall-<rev>` made every closure diff read
  # as a rename, and a dirty tree produced `-dirty` names that
  # recurred across unrelated rebuilds.
  name = "guildhall";

  # The flake source itself: this file is imported from the flake, so
  # ../. is the repo root in its store copy (only tracked files).
  src = ../.;

  subPackages = [ "guildhall" ];

  # The ledger is modernc.org/sqlite — pure Go, no cgo (#32) — so the
  # binary builds fully static.
  env.CGO_ENABLED = "0";

  ldflags = [
    "-s"
    "-w"
    "-X main.version=${version}"
  ];

  vendorHash = "sha256-UJOxOvWCIgcTOAsk8SxqSY8KHrg01J9sZdPvp+VHCac=";

  # The stamping rev, for consumers that want it declaratively
  # (#177). The literal "unstable" for the module default build,
  # which passes no version.
  passthru.rev = version;

  meta = {
    description = "inferguild guildhall — the OpenAI-compatible surface, the mutual-credit ledger, and the release channel";
    mainProgram = "guildhall";
    platforms = lib.platforms.unix;
  };
}
