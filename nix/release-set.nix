# The release set (issues #168, #418): the served artifacts the
# guildhall's release channel hands out — the guild and guildhall
# binaries per platform, tarred under their stable names, plus the
# version stamp, the pinned public key, and one checksum index.
# Built from the flake's own source, so a consumer pins the whole
# set by the flake lock like any other input:
#
#   services.guildhall.releaseDir =
#     "${inputs.inferguild.packages.x86_64-linux.releaseSet}";
#
# A lock bump moves the daemon and the set it serves together; no
# human stages a directory. The set carries checksums, not
# signatures — provenance is the lock itself.
{ lib
, buildGoModule
, runCommand
, gnutar
, gzip
, # The version the built guild reports and guild.version stamps.
  # The flake's packages output passes the git rev. The rev stamps
  # the binaries and guild.version (and passthru.rev); it no longer
  # names the derivations (#177).
  version ? "unstable"
,
}:

let
  # The platforms the release channel serves (#107, #418): darwin
  # is arm64-only, the same shape the installer refuses Intel Macs
  # on; windows is amd64 and arm64 (#418).
  platforms = [
    {
      goos = "linux";
      goarch = "amd64";
    }
    {
      goos = "linux";
      goarch = "arm64";
    }
    {
      goos = "darwin";
      goarch = "arm64";
    }
    {
      goos = "windows";
      goarch = "amd64";
    }
    {
      goos = "windows";
      goarch = "arm64";
    }
  ];

  # The binaries the set ships (#418): the member command and the
  # hall, one tarball per platform each.
  commands = [ "guild" "guildhall" ];

  # One cross build per platform and command. CGO_ENABLED=0 (both
  # binaries are static, #16) makes the cross builds plain `go
  # build`s — no host toolchain, no SDK, windows included.
  # buildGoModule keeps the module layer hermetic; every build
  # shares the one vendored deps store path.
  #
  # GOOS/GOARCH ride overrideAttrs, not the first derivation: the
  # builder stamps env.GOOS/env.GOARCH from the host platform after
  # args.env, so an env override there is silently clobbered.
  binaryFor =
    { goos, goarch, cmd }:
    (buildGoModule {
      # A stable store name (#177): the rev rides the ldflags stamp
      # below, not the derivation name.
      name = "${cmd}-${goos}-${goarch}";

      src = ../.;
      subPackages = [ cmd ];

      env.CGO_ENABLED = "0";

      ldflags = [
        "-s"
        "-w"
        "-X main.version=${version}"
      ];

      # One Go module covers both binaries (one go.mod at the repo
      # root) — guildhall.nix's hash.
      vendorHash = "sha256-C7h7hOxpHXcbnJpKRn0vh35vS/iG3kuV33QToAoVCSM=";
    }).overrideAttrs
      (old: {
        # A cross build's test binaries do not run on the build
        # host (exec format error) — the checks ran on the native
        # packages and in CI.
        doCheck = false;
        # buildGoModule installs a cross build to
        # bin/<GOOS>_<GOARCH>/ (go install appends .exe on
        # windows); normalize to bin/<cmd> so every platform's
        # output has the same shape.
        postInstall = (old.postInstall or "") + ''
          if [ -d "$out/bin/${goos}_${goarch}" ]; then
            bin="${cmd}"
            if [ "${goos}" = "windows" ]; then bin="${cmd}.exe"; fi
            mv "$out/bin/${goos}_${goarch}/$bin" "$out/bin/${cmd}"
            rmdir "$out/bin/${goos}_${goarch}"
          fi
        '';
        env = (old.env or { }) // {
          inherit goos goarch;
          GOOS = goos;
          GOARCH = goarch;
        };
      });

  # Windows tarballs hold a .exe — cmd and PowerShell run PATHEXT
  # names, and the docs tell a Windows member to run `guild.exe`.
  # Every other platform stays bare, the same shape the release
  # workflow's build step packs.
  extOf = goos: if goos == "windows" then ".exe" else "";
in
runCommand "inferguild-release-set"
{
  nativeBuildInputs = [
    gnutar
    gzip
  ];
  passthru = {
    platforms = platforms;
    # The stamping rev (#177): guild.version carries it; the set's
    # store name stays stable.
    rev = version;
  };
  meta = {
    description = "inferguild release set — the guild and guildhall tarballs, version stamp, pinned key, and checksums the guildhall serves";
    platforms = lib.platforms.unix;
  };
}
  (
    ''
      mkdir -p $out
    ''
    + lib.concatStrings (
      map
        (
          p:
          lib.concatStrings (
            map
              (
                cmd:
                let ext = extOf p.goos; in
                ''
                  pack=$TMPDIR/pack-${cmd}-${p.goos}-${p.goarch}
                  mkdir -p "$pack"
                  # install, not cp: a set two machines rebuild from one
                  # lock must hash identically, so the tarball carries no
                  # wall-clock mtime and no build-user ownership.
                  install -m 0755 ${binaryFor (p // { inherit cmd; })}/bin/${cmd} "$pack/${cmd}${ext}"
                  tar czf "$out/${cmd}-${p.goos}-${p.goarch}.tar.gz" \
                    --owner=0 --group=0 --numeric-owner --mtime=@0 --sort=name \
                    -C "$pack" "${cmd}${ext}"
                ''
              )
              commands
          )
        )
        platforms
    )
      + ''
      printf '%s\n' '${version}' > $out/guild.version
      cp ${../keys/guild-engine-signing.pub} $out/guild-engine-signing.pub
      # The checksum index the guildhall verifies at boot and the
      # installer re-verifies against: one line per pinned file —
      # the archives and the version stamp — in sha256sum's text
      # format. Checksums, not signatures: the set's provenance is
      # the flake lock that pinned this tree.
      (cd $out && sha256sum *.tar.gz guild.version > SHA256SUMS)
    ''
  )
