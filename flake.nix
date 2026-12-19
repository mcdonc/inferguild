{
  # The engine-build flake (issue #19) — and, since #77 and #76, the
  # NixOS deployment flake: the guildhall and beadle packages and
  # their modules. The dev shell stays devenv's
  # (devenv.yaml/devenv.lock); this flake builds the pinned
  # llama.cpp matrix of nix/engines.nix against its own locked
  # nixpkgs, in CI and on any maker's machine:
  #
  #   nix build .#archive-cpu
  #   nix build .#archive-vulkan
  #   nix build .#archive-cuda12      # large; the CUDA closure is heavy
  #   nix build .#archive-metal       # on an aarch64-darwin machine
  #
  # The NixOS half (issues #77, #76): the guildhall and beadle
  # packages and their modules, declarative install and
  # configuration — the pilot host (#74) is a single NixOS
  # configuration.
  #
  #   nix build .#guildhall
  #   nix build .#beadle
  #   nixosModules.guildhall   # services.guildhall.enable = true;
  #   nixosModules.beadle      # services.beadle.enable = true;
  #
  # The two modules are independent; the beadle's engine comes from
  # the same pinned matrix below (nix/engines.nix), selected by
  # services.beadle.backend — engine bundles from the Nix closure,
  # not the release channel (#54).
  #
  # Go code never needs this flake: `go build ./...` is Nix-free.
  description = "inferguild engine builds and NixOS deployment — the pinned llama.cpp matrix, the beadle and guildhall packages and modules";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-darwin" ];
      forAllSystems = f: builtins.listToAttrs
        (map (system: { name = system; value = f system; }) systems);
      # nixpkgs imported for the engine matrix. allowUnfree is
      # required for the CUDA toolkit (the cuda12 engine) — the only
      # unfree software this flake evaluates; nothing else in the
      # matrix needs it.
      pkgsFor = system: import nixpkgs {
        inherit system;
        config.allowUnfree = true;
      };
      enginesFor = system:
        import ./nix/engines.nix {
          pkgs = pkgsFor system;
          lib = nixpkgs.lib;
        };
      # The pin is platform-independent data; eval it through any
      # system's pkgs (nothing is forced) so CI can `nix eval .#pin`
      # instead of grepping engines.nix.
      pin = (enginesFor "x86_64-linux").pin;
    in
    {
      inherit pin;

      # The guildhall NixOS module (issue #77). System-independent:
      # a module attrset, evaluated wherever the consumer's NixOS
      # configuration is evaluated. The module's default package
      # builds through the consumer's nixpkgs; a consumer wanting
      # the git-stamped build sets
      # services.guildhall.package to the packages output below.
      nixosModules.guildhall = import ./nix/module-guildhall.nix;

      # The beadle NixOS module (issue #76). System-independent like
      # the guildhall's; the two are independent — enabling one never
      # requires the other.
      nixosModules.beadle = import ./nix/module-beadle.nix;

      # The module's eval-level checks: a test configuration each,
      # rendered and asserted at evaluation time — the units, their
      # flags, their hardening. `nix flake check` runs both.
      checks = forAllSystems (system:
        let pkgs = pkgsFor system; in
        {
          guildhall-module = pkgs.callPackage ./nix/check-module.nix {
            inherit self nixpkgs system;
          };
          beadle-module = pkgs.callPackage ./nix/check-module-beadle.nix {
            inherit self nixpkgs system;
          };
        });

      packages = forAllSystems (system:
        let engines = enginesFor system; in
        {
          # The guildhall package (issue #77), stamped with the git
          # rev. The NixOS module's default build stamps "unstable"
          # instead — override services.guildhall.package with this
          # output for the stamped one.
          guildhall = (pkgsFor system).callPackage ./nix/guildhall.nix {
            version = self.shortRev or self.dirtyShortRev or "unknown";
          };
          # The beadle package (issue #76), stamped like the guildhall's.
          # The beadle module's default build stamps "unstable" instead.
          beadle = (pkgsFor system).callPackage ./nix/beadle.nix {
            version = self.shortRev or self.dirtyShortRev or "unknown";
          };
          # The pinned tiny GGUF the lane's startup smokes load.
          smoke-model = engines.smokeModel;
          # The pinned Go toolchain (this flake's own nixpkgs), for
          # the release job's beadle staging (#54): cross-compiles
          # the CGO-free beadle for every served platform.
          go = (pkgsFor system).go;
        } // (if system == "aarch64-darwin" then {
          engines-metal = engines.engines.metal;
          archive-metal = engines.archives.metal;
        } else {
          engines-cpu = engines.engines.cpu;
          archive-cpu = engines.archives.cpu;
          engines-vulkan = engines.engines.vulkan;
          archive-vulkan = engines.archives.vulkan;
          engines-cuda12 = engines.engines.cuda12;
          archive-cuda12 = engines.archives.cuda12;
          # The pinned toolkit's cuobjdump, for the lane's cuda12
          # smoke: it asserts the archive's fatbin carries every
          # architecture of the pinned matrix (issue #30).
          cuobjdump = (pkgsFor system).cudaPackages_12_9.cuda_cuobjdump;
        }));
    };
}
