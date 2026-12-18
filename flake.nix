{
  # The engine-build flake (issue #19) — and, since #77, the NixOS
  # deployment flake: the guildhall package and its NixOS module.
  # The dev shell stays devenv's (devenv.yaml/devenv.lock); this
  # flake builds the pinned llama.cpp matrix of nix/engines.nix
  # against its own locked nixpkgs, in CI and on any maker's machine:
  #
  #   nix build .#archive-cpu
  #   nix build .#archive-vulkan
  #   nix build .#archive-cuda12      # large; the CUDA closure is heavy
  #   nix build .#archive-metal       # on an aarch64-darwin machine
  #
  # The NixOS half (issue #77): the guildhall package and its module,
  # declarative install and configuration — the pilot host (#74) is a
  # single NixOS configuration.
  #
  #   nix build .#guildhall
  #   nixosModules.guildhall   # services.guildhall.enable = true;
  #
  # The beadle module joins it under the same flake (#76); the two
  # modules are independent.
  #
  # Go code never needs this flake: `go build ./...` is Nix-free.
  description = "inferguild engine builds — the pinned llama.cpp matrix (nix/engines.nix)";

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

      # The module's eval-level check: a test configuration rendered
      # and asserted at evaluation time — the unit, its flags, its
      # hardening. `nix flake check` runs it.
      checks = forAllSystems (system:
        let pkgs = pkgsFor system; in
        {
          guildhall-module = pkgs.callPackage ./nix/check-module.nix {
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
