# nix/engines.nix — the guild's pinned llama.cpp build matrix.
#
# This file is the ONE place that records the llama.cpp revision (DESIGN:
# "Engines are built by us, pinned"; issue #19). The CI engine lane, the
# signed archives it produces, and the version map that anchors
# engine_build_min all read the pin from here. Moving the pin is editing
# this file and nothing else.
#
# The pin is v1.2.0, upstream's named release of 2026-12-16. The same
# commit carries the build tag b13368, so the build number is 13368: the
# number the binaries bake and report, the number the catalog floors
# models at (PROTOCOL.md §4), and the build half of engine_build_min. The
# other half is the derivation hash, recorded in engines/version.json by
# the CI lane.
#
# Each backend is nixpkgs' llama-cpp overridden to the pinned source —
# fetchFromGitHub at the fixed tag — plus the backend's GPU flags: cpu,
# vulkan and cuda12 on x86_64-linux, metal on aarch64-darwin (DESIGN:
# "the Metal engine needs a macOS builder"). rocm is deferred. Official
# upstream releases are a reference for what a working build looks like,
# never a dependency: the guild runs bytes it built itself.
{ pkgs, lib }:

let
  pin = {
    # v1.2.0 and b13368 point at the same commit; the tag is the name
    # upstream curates, the b-number is the build llama-server reports.
    tag = "v1.2.0";
    owner = "ggml-org";
    repo = "llama.cpp";
    commit = "7b923e60af99239b876f33c192b736623ab573cf";
    # The short commit llama.cpp bakes as LLAMA_BUILD_COMMIT.
    buildCommit = "7b923e6";
    # b13368: engine_build_min's build half.
    buildNumber = 13368;
    # fetchFromGitHub (unpacked) hash of the pinned tag.
    srcHash = "sha256-lXTHl74vx6vzPJnHvajH0CCKd9y0rUM7KJZzZm7UmmM=";
    # Hash of ui/apps/chat's package-lock (the web UI step). Regenerate
    # when the pin moves: build once, read the "got:" hash from the
    # fetchNpmDeps failure, record it here.
    npmDepsHash = "sha256-DTRhawes52okfj8z8F5fhrU7KeAOUoxyAcb1xaaRyiw=";
  };

  llamaSrc = pkgs.fetchFromGitHub {
    inherit (pin) owner repo tag;
    hash = pin.srcHash;
  };

  # The pinned source and the honest build stamp, applied to every
  # backend. nixpkgs' expression bakes its own pinned version's number;
  # ours must bake the number of OUR pin, or the binary's self-report
  # (llama-server --version) stops being the fact the protocol floors
  # models against. The version string derives from the pin's tag, so
  # moving the pin moves the version with it — no second literal to
  # forget (review finding: the version lived in two places).
  pinnedOverrides = prevAttrs: {
    version = lib.removePrefix "v" pin.tag;
    src = llamaSrc;
    npmDepsHash = pin.npmDepsHash;

    # CMake cache variables: a later -D updates the entry, so appending
    # after nixpkgs' list wins over the stale LLAMA_BUILD_NUMBER it
    # passes. Verified by the lane's --version smoke assertion.
    cmakeFlags = prevAttrs.cmakeFlags ++ [
      (lib.cmakeFeature "LLAMA_BUILD_NUMBER" (toString pin.buildNumber))
      (lib.cmakeFeature "LLAMA_BUILD_COMMIT" pin.buildCommit)
      # Empty out nixpkgs' GGML_BACKEND_DIR=$out/bin bake. The pinned
      # ggml scans that compiled-in directory first and, on a machine
      # that never built this derivation, finds nothing there — the
      # param-fit step then loads a model with an empty registry and
      # dies with "no backends are loaded" before the executable-dir
      # scan it would otherwise fall back to is ever consulted (the
      # verify-linux runner smoke caught exactly this; a workstation
      # with the build closure substituted from cache masked it, since
      # the scan quietly read the real build's bin/). An empty define
      # keeps the variable defined but empty: its enumeration fails
      # harmlessly and the executable's own directory — the bundle's
      # bin/, where the variants ship — is what gets scanned.
      (lib.cmakeFeature "GGML_BACKEND_DIR" "")
    ];

    # The web UI build takes the build number through the environment
    # (nixpkgs interpolates its own here; this is the pinned override of
    # the same four lines).
    preConfigure = ''
      pushd ${prevAttrs.npmRoot}
      LLAMA_BUILD_NUMBER=${toString pin.buildNumber} npm run build
      popd
    '';

    # The lane verifies the matrix itself: --version, and a real startup
    # where the runner has the hardware. nixpkgs' ctest suite runs
    # against whatever hardware the build machine has, and the CUDA
    # build machines have none — that is a verifier that cannot pass
    # where the build must.
    doCheck = false;
  };

  # One engine per backend. The argument is llama-cpp's override
  # parameters (the GPU switches); the pinned source rides on top via
  # overrideAttrs.
  engine = flags:
    (pkgs.llama-cpp.override flags).overrideAttrs pinnedOverrides;

  engines = {
    # The portable floor. BLAS is off: the bundle then carries exactly
    # llama.cpp's own CPU kernels and their runtime dispatch, not an
    # OpenBLAS the archive would have to carry too.
    cpu = engine { blasSupport = false; };

    # Vendor-neutral GPU backend. SPIR-V is baked at build time —
    # through the shaderc source checkout above, not the build-time
    # download upstream would otherwise attempt; the archive carries
    # the loader, the member machine supplies the driver (the ICD).
    # python3: the nested shaderc build's configure finds it on PATH
    # (shaderc and spirv-tools generate sources with it).
    vulkan = (engine { vulkanSupport = true; }).overrideAttrs (prev: {
      nativeBuildInputs = prev.nativeBuildInputs ++ [ pkgs.python3 ];
      cmakeFlags = prev.cmakeFlags ++ [
        (lib.cmakeFeature "GGML_VULKAN_SHADERC_SOURCE_DIR" "${shadercSource}")
      ];
    });

    # NVIDIA, CUDA 12 line, runtime bundled ("no system CUDA, ever").
    # nixpkgs' default cudaPackages is on a later major; the bundle
    # backend is named cuda12, so the toolkit is pinned to the last of
    # the 12 series. Driver side: any 12.x-capable driver.
    #
    # nvcc compiles a .cu file once per target architecture, and the
    # passes run serially inside one nvcc process. nixpkgs pins the
    # matrix to cudaPackages_12_9's list (nine targets: 75, 80, 86,
    # 89, 90, 100, 103, 120, 121; a plain entry compiles both SASS
    # and PTX). CI's nix leaves build-cores at the default of 1
    # (install-nix-action sets max-jobs only), so the lane's make is
    # -j1 and every pass runs one at a time (issue #30: the two-hour
    # cold build). CMAKE_CUDA_FLAGS=-t0 gives nvcc one thread per CPU
    # and runs the per-architecture passes on them. Measured on the
    # pinned source with this nvcc (12.9.86): ggml-cuda.cu 37.5s
    # serial became 13.1s at -t4 (the runner's four vCPUs), and
    # mmvq.cu 10:58 became 3:06. Memory stays bounded because -j1
    # keeps one nvcc in flight and the heaviest single pass measured
    # 1.9 GB. nvcc 12.9 has no --jobserver (CUDA 13 adds it); when the
    # toolkit pin moves to a 13.x line, add it so nvcc's threads
    # share make's slots if build-cores rises above 1. nixpkgs'
    # llama-cpp sets no CMAKE_CUDA_FLAGS, so this is the option's
    # only definition. The lane's cuobjdump smoke asserts the fatbin
    # still carries every architecture of the matrix.
    cuda12 = (engine {
      cudaSupport = true;
      cudaPackages = pkgs.cudaPackages_12_9;
    }).overrideAttrs (prev: {
      cmakeFlags = prev.cmakeFlags ++ [
        (lib.cmakeFeature "CMAKE_CUDA_FLAGS" "-t0")
      ];
    });

    # Apple. Metal is llama-cpp's darwin default; aarch64-darwin only,
    # which is also what the macOS runner is.
    metal =
      if pkgs.stdenv.hostPlatform.isDarwin then
        engine { }
      else
        throw "nix/engines.nix: the metal engine is aarch64-darwin only";
  };

  # ---- the vulkan build's shaderc ------------------------------------
  #
  # llama.cpp 1.2.0's Vulkan backend compiles its SPIR-V shaders by
  # building shaderc from source INSIDE the build (an ExternalProject
  # linked statically into libggml-vulkan). Left alone it would
  # FetchContent-download shaderc and its deps at build time — no
  # network in the Nix sandbox, and no pin either. Upstream ships a
  # manifest (ggml/src/ggml-vulkan/cmake/shaderc/sources.json) whose
  # comment says the revisions are "shared with the Nix package": the
  # sanctioned alternative is GGML_VULKAN_SHADERC_SOURCE_DIR, a local
  # checkout with third_party/ populated. The derivations below
  # assemble exactly that, from the manifest's URLs and hashes.
  fetchTarRoot = url: hash: pkgs.runCommand "ggml-vulkan-dep-src" { }
    ''
      mkdir -p $out
      tar xzf "${pkgs.fetchurl { inherit url hash; }}" -C $out --strip-components=1
    '';

  shadercSource = pkgs.runCommand "ggml-vulkan-shaderc-src" { }
    ''
      mkdir -p $out/third_party
      cp -R "${fetchTarRoot "https://codeload.github.com/google/shaderc/tar.gz/b64fd42c4a2a9d501c47aca5d3571f7673a5e9cc" "sha256-sPc8L1DfXyTnj65tBPHpUTHGXqPqE/2JmKMXpdYypR8="}"/. $out/
      cp -R "${fetchTarRoot "https://codeload.github.com/KhronosGroup/glslang/tar.gz/e1b562a8bed273a02f30b59b66a5d499793cede5" "sha256-kHF0okcTxiAsFG8WS/gXg/H7x5yMuCGjDxjxWeuYAxI="}"/. $out/third_party/glslang/
      cp -R "${fetchTarRoot "https://codeload.github.com/KhronosGroup/SPIRV-Tools/tar.gz/ef96ed763b43b59b33b31b362f09a02b729fa1c9" "sha256-gsYhRgg/1VhzWjFxz5fPxHkDyn02hILof5S9RIg8DwA="}"/. $out/third_party/spirv-tools/
      cp -R "${fetchTarRoot "https://codeload.github.com/KhronosGroup/SPIRV-Headers/tar.gz/04fd3caa1e8267e4d95c806cad901181728e1006" "sha256-OS9IAUCarZxPG3d0XxeZUv1iZOTIvQ/BvEXfpoB79tA="}"/. $out/third_party/spirv-headers/
    '';

  # ---- archives -------------------------------------------------------
  #
  # One tarball per backend, laid out the way the beadle's engines
  # directory expects (DESIGN: engine distribution; issue #64's
  # hermetic layout):
  #
  #   <backend>-b<build>/bin/llama-server      (the engine binary)
  #   <backend>-b<build>/bin/libggml-*.so      (the dlopen'd ggml backends)
  #   <backend>-b<build>/bin/llama-server-run  (the wrapper the beadle execs)
  #   <backend>-b<build>/lib/                  (runtime libraries)
  #
  # The build number in the directory name is the bundle's identity:
  # engine_build_min is a fact about directories like cpu-b13368, never
  # a floating number (DESIGN: "the build number *is*
  # engine_build_min").
  #
  # The backends sit next to the binary because the pinned ggml
  # searches the executable's own directory for dynamic backends. The
  # lib/ member carries the runtime shared libraries of the Nix build
  # (the ggml base libraries, the Vulkan loader, the CUDA runtime) —
  # and, since issue #64, the loader and the core of glibc too: the
  # wrapper launches the engine through lib/ld-linux with
  # --library-path into the bundle, so the member machine's glibc is
  # irrelevant and the only dynamic dependencies outside the bundle
  # are the driver libraries (libcuda.so.1 and friends — the audit's
  # allowlist). The builder rewrites the binaries' library search
  # paths — ELF runpaths on Linux, Mach-O load commands on macOS —
  # to point inside the bundle, so it runs on a member machine with
  # no Nix store. On macOS the platform's libSystem stays out (it is
  # never a store path); the metal bundle keeps the flat layout and
  # its host loader until the phase-1 mac pass.

  # The bundled loader's name and the PT_INTERP path the Linux
  # binaries carry (issue #64). x86_64 today; aarch64-linux ships
  # through the same builder when the matrix grows that backend.
  # Evaluated lazily: the darwin builder never touches these.
  loaderName =
    if pkgs.stdenv.hostPlatform.isx86_64 then "ld-linux-x86-64.so.2"
    else if pkgs.stdenv.hostPlatform.isAarch64 then "ld-linux-aarch64.so.1"
    else throw "engine archive: unsupported linux arch";
  interpPath =
    if pkgs.stdenv.hostPlatform.isx86_64 then "/lib64/ld-linux-x86-64.so.2"
    else "/lib/ld-linux-aarch64.so.1";

  # The tarball step is shared; only the library rewiring differs by
  # platform.
  archiveFor = backend: drv:
    pkgs.runCommand "llama-engine-${backend}-b${toString pin.buildNumber}.tar.gz"
      {
        nativeBuildInputs =
          if pkgs.stdenv.buildPlatform.isDarwin then
            [ pkgs.darwin.cctools pkgs.darwin.sigtool ]
          else
            [ pkgs.patchelf ];
        # The store closure of the engine as a list of paths — Nix's
        # sanctioned way to see a derivation's runtime references from
        # inside a builder.
        exportReferencesGraph = [ "closure" drv ];
        passthru = { inherit drv backend; };
        meta = {
          description = "inferguild llama.cpp ${backend} engine bundle (pinned ${pin.tag})";
          platforms = [ "x86_64-linux" "aarch64-darwin" ];
        };
      }
      (
        if pkgs.stdenv.buildPlatform.isDarwin then ''
          set -euo pipefail
          stage=$(mktemp -d)
          dir=$stage/${backend}-b${toString pin.buildNumber}
          mkdir -p "$dir/lib"

          # The bundle carries llama-server and its dlopen'd ggml
          # backend libraries — the program the beadle execs and the
          # backends it loads from its own directory. The rest of
          # llama.cpp's tools stay out: makers build them from the
          # flake, the beadle never execs them, and DESIGN's bundle
          # table lists exactly llama-server. Store outputs are
          # read-only; the bundle's copies must be writable for the
          # rewiring pass below.
          #
          # The backend MODULEs are suffixed .so even on macOS (CMake
          # gives MODULE libraries .so and SHARED libraries .dylib on
          # Apple platforms), and ggml's loader searches .so — the
          # first lane run shipped a backend-less metal bundle because
          # this glob matched *.dylib only; the rerun, substituting the
          # archive without the build tree, caught it. Both suffixes
          # are globbed now, .so first because that is what exists.
          cp -L "${drv}/bin/llama-server" "$dir/llama-server"
          chmod u+w "$dir/llama-server"
          found_backends=0
          for f in "${drv}/bin"/libggml-*.so "${drv}/bin"/libggml-*.dylib; do
            [ -e "$f" ] || continue
            cp -L "$f" "$dir/$(basename "$f")"
            chmod u+w "$dir/$(basename "$f")"
            found_backends=1
          done
          [ "$found_backends" = 1 ] || {
            echo "engine archive: no ggml backend libraries found in ${drv}/bin" >&2
            exit 1
          }

          # The store closure of the engine, as a newline-separated
          # list of paths. exportReferencesGraph writes it to the file
          # ./closure in the build directory — a file, never a shell
          # variable.
          refs=$(cat ./closure)

          # Runtime dylibs from the closure, real files first then the
          # version symlinks (the same two-pass shape as the Linux
          # builder): loads resolve by name, and a flattened copy of
          # a symlink chain would triple the bytes.
          copyDylibs() {
            for p in $refs "${drv}"; do
              if [ -d "$p/lib" ]; then
                for so in "$p"/lib/*.dylib; do
                  [ -f "$so" ] && [ ! -L "$so" ] || continue
                  cp -L "$so" "$dir/lib/$(basename "$so")"
                  chmod u+w "$dir/lib/$(basename "$so")"
                done
              fi
            done
          }
          linkDylibs() {
            # Fixpoint iteration, same reason as the Linux builder's
            # linkLibs: a symlink chain must survive regardless of
            # visit order.
            local p name target created
            created=1
            while [ "$created" = 1 ]; do
              created=0
              for p in $refs "${drv}"; do
                if [ -d "$p/lib" ]; then
                  for so in "$p"/lib/*.dylib; do
                    name=$(basename "$so")
                    if [ -L "$so" ] && [ ! -e "$dir/lib/$name" ]; then
                      target=$(basename "$(readlink "$so")")
                      if [ -e "$dir/lib/$target" ]; then
                        ln -s "$target" "$dir/lib/$name"
                        created=1
                      fi
                    fi
                  done
                fi
              done
            done
          }
          copyDylibs
          linkDylibs

          # Prune lib/ to what the bundle actually loads: walk the
          # load commands (otool -L; the first line is the file
          # itself) from every Mach-O in the bundle root, keeping
          # each lib/ dylib something loads — transitively. A load
          # that is not in lib/ is the platform's (libSystem,
          # frameworks): that is the split the bundle wants.
          declare -A seen
          resolve() { # name → real path behind the symlink chain
            local p="$dir/lib/$1"
            while [ -L "$p" ]; do
              p="$dir/lib/$(basename "$(readlink "$p")")"
            done
            echo "$p"
          }
          scan() {
            local f=$1 dep n r
            while IFS= read -r dep; do
              n=$(basename "$dep")
              [ -e "$dir/lib/$n" ] || continue
              r=$(resolve "$n")
              if [ -z "''${seen[$r]:-}" ]; then
                seen[$r]=1
                scan "$r"
              fi
            done < <(otool -L "$f" 2>/dev/null | tail -n +2 | awk '{print $1}')
          }
          for f in "$dir"/*; do
            [ -f "$f" ] && [ ! -L "$f" ] || continue
            otool -L "$f" >/dev/null 2>&1 || continue
            scan "$f"
          done
          for f in "$dir"/lib/*; do
            [ -e "$f" ] || continue
            if [ -L "$f" ]; then
              r=$(resolve "$(basename "$f")")
              [ -n "''${seen[$r]:-}" ] || rm "$f"
            else
              [ -n "''${seen[$f]:-}" ] || rm "$f"
            fi
          done

          # Rewire every /nix/store load that names a bundled dylib to
          # @rpath/<name>: binaries find lib/ through their rpath,
          # dylibs find their peers through theirs.
          for f in "$dir"/* "$dir"/lib/*; do
            [ -f "$f" ] || continue
            otool -L "$f" >/dev/null 2>&1 || continue
            while IFS= read -r dep; do
              name=$(basename "$dep")
              if [ -e "$dir/lib/$name" ]; then
                install_name_tool -change "$dep" "@rpath/$name" "$f"
              fi
            done < <(otool -L "$f" 2>/dev/null | tail -n +2 | awk '$1 ~ /^\/nix\/store\// {print $1}')
          done
          # Dylib ids: @rpath names, so a future link against the
          # bundle records the same load the rewire produces.
          for so in "$dir"/lib/*; do
            name=$(basename "$so")
            install_name_tool -id "@rpath/$name" "$so" 2>/dev/null || true
          done
          # rpaths: the binaries look in lib/, the dylibs in their own
          # directory.
          for f in "$dir"/*; do
            [ -f "$f" ] || continue
            otool -L "$f" >/dev/null 2>&1 || continue
            install_name_tool -add_rpath "@loader_path/lib" "$f" 2>/dev/null || true
          done
          for so in "$dir"/lib/*; do
            install_name_tool -add_rpath "@loader_path" "$so" 2>/dev/null || true
          done
          # install_name_tool invalidates the Nix build's ad-hoc
          # signature; Apple Silicon refuses to run unsigned binaries,
          # so re-sign everything edited.
          for f in "$dir"/* "$dir"/lib/*; do
            [ -f "$f" ] || continue
            otool -L "$f" >/dev/null 2>&1 || continue
            codesign -f -s - "$f"
          done

          # The archive itself — deterministic (sorted names, zeroed
          # mtime/owner, gzip without a timestamp): the same derivation
          # input always produces the same bytes, so the signed
          # SHA256SUMS stays valid across rebuilds.
          tar --sort=name --mtime='@0' --owner=0 --group=0 \
            --numeric-owner -C "$stage" -c "${backend}-b${toString pin.buildNumber}" \
            | gzip -n > "$out"
        '' else ''
                    set -euo pipefail
                    stage=$(mktemp -d)
                    dir=$stage/${backend}-b${toString pin.buildNumber}
                    mkdir -p "$dir/bin" "$dir/lib"

                    # The bundle carries the engine and its dlopen'd ggml
                    # backend libraries in bin/ — the pinned ggml searches the
                    # executable's own directory for the backends — and the
                    # runtime libraries in lib/. The rest of llama.cpp's tools
                    # stay out: makers build them from the flake, the beadle
                    # never execs them, and DESIGN's bundle table lists exactly
                    # llama-server. Store outputs are read-only; the bundle's
                    # copies must be writable for the rewiring pass below.
                    cp -L "${drv}/bin/llama-server" "$dir/bin/llama-server"
                    chmod u+w "$dir/bin/llama-server"
                    found_backends=0
                    for f in "${drv}/bin"/libggml-*.so; do
                      [ -e "$f" ] || continue
                      cp -L "$f" "$dir/bin/$(basename "$f")"
                      chmod u+w "$dir/bin/$(basename "$f")"
                      found_backends=1
                    done
                    [ "$found_backends" = 1 ] || {
                      echo "engine archive: no ggml backend libraries found in ${drv}/bin" >&2
                      exit 1
                    }

                    # Runtime libraries from the closure, glibc's core included:
                    # the bundle launches through its own loader (issue #64), so
                    # the member machine's libc is no longer part of the
                    # contract. Everything ships — libstdc++, libgomp, the ggml
                    # base libraries, the CUDA runtime, the Vulkan loader, and
                    # now ld-linux, libc, libm and the glibc stubs — and the
                    # prune pass below drops everything nothing loads (glibc's
                    # NSS modules, the sanitizer libraries, the rest of the
                    # closure superset). Versioned libraries arrive as a real
                    # file plus a chain of same-directory symlinks (libggml.so.1
                    # → libggml.so.1.3.0 real) — the SONAME the binaries load is
                    # the symlink, so real files copy in the first pass and the
                    # links are recreated in the second, after their targets
                    # exist.
                    copyLibs() {
                      for p in $refs "${drv}"; do
                        for d in lib lib64; do
                          if [ ! -d "$p/$d" ]; then continue; fi
                          for so in "$p"/"$d"/*; do
                            name=$(basename "$so")
                            case "$name" in
                              *.so|*.so.*) ;;
                              *) continue ;;
                            esac
                            if [ -f "$so" ] && [ ! -L "$so" ]; then
                              cp -L "$so" "$dir/lib/$name"
                              chmod u+w "$dir/lib/$name"
                            fi
                          done
                        done
                      done
                    }
                    linkLibs() {
                      # Iterate to a fixpoint: a chain (libfoo.so.1 →
                      # libfoo.so.1.2 → real file) can sort so a link is
                      # visited before the link it points at exists. One pass
                      # would drop it silently; the loader would then treat
                      # the missing SONAME as the system's and fail only on
                      # the member machine (review finding). Repeat until a
                      # pass creates no new links.
                      local p name target created
                      created=1
                      while [ "$created" = 1 ]; do
                        created=0
                        for p in $refs "${drv}"; do
                          for d in lib lib64; do
                            if [ ! -d "$p/$d" ]; then continue; fi
                            for so in "$p"/"$d"/*; do
                              name=$(basename "$so")
                              case "$name" in
                                *.so|*.so.*) ;;
                                *) continue ;;
                              esac
                              if [ -L "$so" ] && [ ! -e "$dir/lib/$name" ]; then
                                target=$(basename "$(readlink "$so")")
                                if [ -e "$dir/lib/$target" ]; then
                                  ln -s "$target" "$dir/lib/$name"
                                  created=1
                                fi
                              fi
                            done
                          done
                        done
                      done
                    }
                    # The store closure of the engine, as a newline-separated
                    # list of paths. exportReferencesGraph writes it to the file
                    # ./closure in the build directory — a file, never a shell
                    # variable (referencing $closure would be an unbound-variable
                    # error under set -u, silently empty in weaker modes).
                    refs=$(cat ./closure)
                    copyLibs
                    linkLibs

                    # ELF fixups: the store paths baked at build time are
                    # meaningless on a member machine. The engine and its
                    # backends in bin/ point at lib/ through $ORIGIN/../lib;
                    # the libraries' peers resolve through $ORIGIN. The
                    # interpreter becomes the platform's canonical loader path
                    # (the Nix glibc's ld-linux is a /nix/store path that does
                    # not exist there) — it is also never used at launch, since
                    # the wrapper execs the bundle's own loader explicitly; the
                    # platform path only keeps direct execs honest on a host
                    # that could otherwise resolve it. Only ELF files are
                    # touched: a stray script in bin/ must not fail the patch,
                    # and --set-interpreter is a no-op (with an error) on
                    # shared libraries, which is fine.
                    isElf() { head -c4 "$1" | od -An -tx1 | grep -q '7f 45 4c 46'; }
                    for f in "$dir"/bin/*; do
                      [ -f "$f" ] && [ ! -L "$f" ] || continue
                      isElf "$f" || continue
                      patchelf --set-rpath '$ORIGIN/../lib' "$f"
                      patchelf --set-interpreter "${interpPath}" "$f" 2>/dev/null || true
                    done
                    for f in "$dir"/lib/*; do
                      [ -f "$f" ] && [ ! -L "$f" ] || continue
                      isElf "$f" || continue
                      # The loader is the one ELF patchelf must never touch:
                      # rewriting its dynamic section corrupts it (the patched
                      # copy segfaults on launch). It needs no runpath — the
                      # wrapper hands it --library-path explicitly.
                      [ "$(basename "$f")" = "${loaderName}" ] && continue
                      patchelf --set-rpath '$ORIGIN' "$f"
                    done

                    # The hermetic launcher (issue #64): the beadle execs this
                    # wrapper, and the wrapper execs the bundle's own loader
                    # with the bundle's lib/ as the library path — the host's
                    # glibc never enters the process, which is what makes the
                    # bundle run on hosts older than the build. exec keeps the
                    # PID, so the supervisor's signal handling reaches the
                    # engine unchanged. A stray host LD_* must not steer the
                    # engine's loads, so the wrapper drops it.
                    cat > "$dir/bin/llama-server-run" <<'WRAPPER'
          #!/bin/sh
          # Launch the engine hermetically: the bundle's own loader and
          # libc, the bundle's lib/ as the only library path (issue #64).
          # The cwd moves into bin/ beside the engine: the pinned ggml
          # enumerates the current directory for the dlopen'd backend
          # variants, and the executable-dir scan it would otherwise
          # fall back on is not reliable inside the hermetic launch —
          # with no cwd anchor and no GGML_BACKEND_DIR, the scan found
          # nothing and the param-fit step died on an empty registry
          # (the verify-linux runner smoke caught this; a machine that
          # had the build closure in its own store masked it, because
          # nixpkgs' baked $out/bin path kept answering there).
          set -eu
          dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
          unset LD_LIBRARY_PATH LD_PRELOAD LD_AUDIT LD_DEBUG LD_DEBUG_OUTPUT \
            LD_TRACE_LOADED_OBJECTS LD_PROFILE LD_BIND_NOW
          cd -- "$dir"
          exec "$dir/../lib/${loaderName}" --library-path "$dir/../lib" "$dir/llama-server" "$@"
          WRAPPER
                    chmod +x "$dir/bin/llama-server-run"

                    # Prune lib/ to what the bundle actually loads: walk
                    # DT_NEEDED from every ELF in bin/ (the engine and the
                    # dlopen'd ggml backends), keeping each lib/ name something
                    # needs — transitively, because a kept library has needs of
                    # its own. With the glibc core shipped, a needed name that
                    # is still not in lib/ is the member machine's driver
                    # (libcuda) or its ICD stack: exactly the split the bundle
                    # wants, and exactly what the lane audit allowlists. This
                    # drops glibc's NSS modules, the gcc runtime suite's
                    # sanitizer libraries, and anything else the closure scan
                    # pulled in but nothing loads — the closure is a superset
                    # of the load set, not the load set.
                    declare -A seen
                    scan() {
                      local f=$1 n p r
                      for n in $(patchelf --print-needed "$f"); do
                        p="$dir/lib/$n"
                        [ -e "$p" ] || continue
                        r=$p
                        while [ -L "$r" ]; do
                          r="$dir/lib/$(basename "$(readlink "$r")")"
                        done
                        if [ -z "''${seen[$r]:-}" ]; then
                          seen[$r]=1
                          if isElf "$r"; then scan "$r"; fi
                        fi
                      done
                    }
                    for f in "$dir"/bin/*; do
                      [ -f "$f" ] && [ ! -L "$f" ] || continue
                      isElf "$f" || continue
                      scan "$f"
                    done
                    for f in "$dir"/lib/*; do
                      [ -e "$f" ] || continue
                      if [ -L "$f" ]; then
                        # Walk the symlink chain to its end: a SONAME
                        # link may point at an intermediate link, and
                        # pruning on the first hop's target would
                        # delete the DT_NEEDED name itself when that
                        # intermediate is what survived.
                        r="$f"
                        while [ -L "$r" ]; do
                          r="$dir/lib/$(basename "$(readlink "$r")")"
                        done
                        [ -n "''${seen[$r]:-}" ] || rm "$f"
                      else
                        [ -n "''${seen[$f]:-}" ] || rm "$f"
                      fi
                    done

                    # The loader is the launch path's load-bearing member, and
                    # nothing DT_NEEDEDs it by name in every backend: if the
                    # prune walked nothing that needs it, it is gone — refuse
                    # the build rather than stage a bundle that cannot boot.
                    [ -e "$dir/lib/${loaderName}" ] || {
                      echo "engine archive: the bundled loader (${loaderName}) was pruned — refusing" >&2
                      exit 1
                    }

                    # The archive itself — deterministic (sorted names, zeroed
                    # mtime/owner, gzip without a timestamp): the same derivation
                    # input always produces the same bytes, so the signed
                    # SHA256SUMS stays valid across rebuilds.
                    tar --sort=name --mtime='@0' --owner=0 --group=0 \
                      --numeric-owner -C "$stage" -c "${backend}-b${toString pin.buildNumber}" \
                      | gzip -n > "$out"
        ''
      );

  archives = {
    cpu = archiveFor "cpu" engines.cpu;
    vulkan = archiveFor "vulkan" engines.vulkan;
    cuda12 = archiveFor "cuda12" engines.cuda12;
    metal = archiveFor "metal" engines.metal;
  };
in
{
  inherit pin engines archives;

  # The 260K-parameter GGUF the lane's startup smoke loads — a tiny
  # known-good model (ggml-org's stories260K), pinned by hash like
  # everything else. A fetchurl derivation: cached like any other,
  # never rebuilt.
  smokeModel = pkgs.fetchurl {
    url = "https://huggingface.co/ggml-org/models/resolve/main/tinyllamas/stories260K.gguf";
    hash = "sha256-Jwy6G9UQn0LQM1D2BAYCRWBGTbFzwOOH2R8EJtO9JW0=";
  };
}
