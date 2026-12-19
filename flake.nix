{
  # The inferguild deployment flake: the guildhall and beadle
  # packages, and the NixOS modules that install them (issues #77,
  # #76, #110). The dev shell stays devenv's (devenv.yaml/devenv.lock);
  # this flake builds the Go packages against its own locked nixpkgs,
  # in CI and on any maker's machine:
  #
  #   nix build .#guildhall
  #   nix build .#beadle
  #   nixosModules.guildhall   # services.guildhall.enable = true;
  #   nixosModules.beadle      # services.beadle.enable = true;
  #
  # Attach-only (#110): there is no engine matrix here anymore —
  # every beadle meters an engine the member runs, so the flake
  # ships agents and modules, never llama.cpp.
  #
  # Go code never needs this flake: `go build ./...` is Nix-free.
  description = "inferguild — the guildhall and beadle packages and NixOS modules";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-darwin" ];
      forAllSystems = f: builtins.listToAttrs
        (map (system: { name = system; value = f system; }) systems);
      pkgsFor = system: import nixpkgs { inherit system; };
    in
    {
      # The NixOS modules (#77, #76). System-independent: module
      # attrsets, evaluated wherever the consumer's NixOS
      # configuration is evaluated. The modules' default packages
      # build through the consumer's nixpkgs; a consumer wanting
      # the git-stamped builds sets services.guildhall.package or
      # services.beadle.package to the packages output below.
      nixosModules.guildhall = import ./nix/module-guildhall.nix;
      nixosModules.beadle = import ./nix/module-beadle.nix;

      # The modules' eval-level checks: test configurations are
      # evaluated and asserted in Nix — flag lines, rendered engine
      # config, unit hardening. `nix flake check` runs them.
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

      packages = forAllSystems (system: {
        # The guildhall package (#77), stamped with the git rev.
        # The NixOS module's default build stamps "unstable"
        # instead — override services.guildhall.package with this
        # output for the stamped one.
        guildhall = (pkgsFor system).callPackage ./nix/guildhall.nix {
          version = self.shortRev or self.dirtyShortRev or "unknown";
        };
        # The beadle package (#76), stamped the same way.
        beadle = (pkgsFor system).callPackage ./nix/beadle.nix {
          version = self.shortRev or self.dirtyShortRev or "unknown";
        };
        # The pinned Go toolchain (this flake's own nixpkgs), for
        # the release job's beadle staging (#54): cross-compiles
        # the CGO-free beadle for every served platform.
        go = (pkgsFor system).go;
      });
    };
}
