# The release set (issue #168): the served artifacts the guildhall's
# release channel hands out — the guild binary per platform, tarred
# under its stable name, plus the version stamp, the pinned public
# key, and one checksum index. Built from the flake's own source, so
# a consumer pins the whole set by the flake lock like any other
# input:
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
  # The platforms the release channel serves (#107): darwin is
  # arm64-only, the same shape the installer refuses Intel Macs on.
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
  ];

  # One cross build per platform. CGO_ENABLED=0 (guild is static,
  # #16) makes the cross builds plain `go build`s — no host
  # toolchain, no SDK. buildGoModule keeps the module layer
  # hermetic; all three share the one vendored deps store path.
  #
  # GOOS/GOARCH ride overrideAttrs, not the first derivation: the
  # builder stamps env.GOOS/env.GOARCH from the host platform after
  # args.env, so an env override there is silently clobbered.
  guildFor =
    { goos, goarch }:
    (buildGoModule {
      # A stable store name (#177): the rev rides the ldflags stamp
      # below, not the derivation name.
      name = "guild-${goos}-${goarch}";

      src = ../.;
      subPackages = [ "guild" ];

      env.CGO_ENABLED = "0";

      ldflags = [
        "-s"
        "-w"
        "-X main.version=${version}"
      ];

      # One Go module covers both binaries (one go.mod at the repo
      # root) — guildhall.nix's hash.
      vendorHash = "sha256-d7lx9uvh3UquMy/YXcmfK0KIHR325ccuBDyBZwEHUL8=";
    }).overrideAttrs
      (old: {
        # A cross build's test binaries do not run on the build
        # host (exec format error) — the checks ran on the native
        # guild package and in CI.
        doCheck = false;
        # buildGoModule installs a cross build to
        # bin/<GOOS>_<GOARCH>/; normalize to bin/guild so every
        # platform's output has the same shape.
        postInstall = (old.postInstall or "") + ''
          if [ -d "$out/bin/${goos}_${goarch}" ]; then
            mv "$out/bin/${goos}_${goarch}/guild" "$out/bin/guild"
            rmdir "$out/bin/${goos}_${goarch}"
          fi
        '';
        env = (old.env or { }) // {
          inherit goos goarch;
          GOOS = goos;
          GOARCH = goarch;
        };
      });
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
    description = "inferguild release set — the guild tarballs, version stamp, pinned key, and checksums the guildhall serves";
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
          ''
            pack=$TMPDIR/pack-${p.goos}-${p.goarch}
            mkdir -p "$pack"
            # install, not cp: a set two machines rebuild from one
            # lock must hash identically, so the tarball carries no
            # wall-clock mtime and no build-user ownership.
            install -m 0755 ${(guildFor p)}/bin/guild "$pack/guild"
            tar czf "$out/guild-${p.goos}-${p.goarch}.tar.gz" \
              --owner=0 --group=0 --numeric-owner --mtime=@0 --sort=name \
              -C "$pack" guild
          ''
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
