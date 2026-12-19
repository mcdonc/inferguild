# The beadle package (issue #76): the repo's Go build of ./beadle,
# stamped and static like `make build` produces it. The NixOS module
# (nix/module-beadle.nix) wraps it; the flake's packages output
# exposes it as .#beadle with the git version baked in.
{ lib
, buildGoModule
, # The version the binary reports on -version. The flake's packages
  # output passes the git rev; the module's default build stamps
  # "unstable" (a store copy carries no .git to describe).
  version ? "unstable"
,
}:

buildGoModule {
  pname = "beadle";
  inherit version;

  # The flake source itself: this file is imported from the flake, so
  # ../. is the repo root in its store copy (only tracked files).
  src = ../.;

  subPackages = [ "beadle" ];

  # No cgo (#16): the beadle is a fully static binary — the same
  # build the release lane cross-compiles.
  env.CGO_ENABLED = "0";

  ldflags = [
    "-s"
    "-w"
    "-X main.version=${version}"
  ];

  # One Go module covers both binaries (one go.mod at the repo
  # root), so this is guildhall.nix's hash.
  vendorHash = "sha256-82xql9W0MQFClen9dxBVWlHZ70pqefPFm05FKPqMKiI=";

  meta = {
    description = "inferguild beadle — the guild node agent: dials the guildhall, supervises the engine, serves idle GPU hours";
    mainProgram = "beadle";
    platforms = lib.platforms.unix;
  };
}
