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

  # The check phase tees the suite's full output into
  # go-test-output.log in the build directory, as well as into the
  # build log: nix shows only the last 25 log lines of a failed
  # build, and the suite's fault-injection noise buries the failing
  # test's name (issue #478). On failure a digest prints last, so
  # it survives the truncation, and CI's flake job builds with
  # --keep-failed and dumps the full file from the kept build
  # directory.
  checkPhase = ''
    runHook preCheck
    # We do not set trimpath for tests, in case they reference test assets
    export GOFLAGS=''${GOFLAGS//-trimpath/}

    # The loop stays out of a pipeline: a pipe runs its left side
    # in a subshell, and the status captured there never reaches
    # the shell below.
    status=0
    for pkg in $(getGoDirs test); do
      buildGoDir test "$pkg" || status=$?
    done > go-test-output.log 2>&1
    cat go-test-output.log

    if [ "$status" != "0" ]; then
      echo "===== failing-test digest (full output: go-test-output.log) ====="
      grep -E '^(--- FAIL|panic:|FAIL)' go-test-output.log | tail -8
      grep -E '^    [^ ].*_test\.go:[0-9]+:' go-test-output.log | tail -12
      echo "===== end of digest ====="
      exit "$status"
    fi

    runHook postCheck
  '';

  # One Go module covers both binaries (one go.mod at the repo
  # root), so this is guildhall.nix's hash.
  vendorHash = "sha256-C7h7hOxpHXcbnJpKRn0vh35vS/iG3kuV33QToAoVCSM=";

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
