# The beadle module's eval-level check (issue #76): a test
# configuration is evaluated against the real module, and the facts a
# NixOS config renders are asserted IN Nix — the flag line the options
# produce, the engine config's exact JSON bytes, the unit's hardening,
# the user it creates. A broken module fails the evaluation itself
# (`nix flake check` never gets past eval); the runCommand is the
# green stamp.
#
# The engine-config assertion is identity-by-hash: the check renders
# the expected JSON with the same pkgs instance the module evaluated
# under, and the ExecStart must carry THAT derivation's store path.
# Different bytes would hash to a different path and fail the
# assertion — content and wiring are pinned together, with no
# import-from-derivation.
{ lib
, runCommand
, self
, nixpkgs
, system
,
}:

let
  # The deployed shape: every surface of the module set at once —
  # vulkan backend, manual paste identity (nodeId + tokenFile), two
  # models, one with its own parallel and engine args.
  eval = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.beadle
      {
        services.beadle = {
          enable = true;
          guildhallUrl = "https://guild.example.com";
          catalogKeyFile = "/etc/inferguild/guild.pub";
          backend = "vulkan";
          nodeId = "n_abc123";
          tokenFile = "/run/secrets/inferguild-tokens.json";
          models = [
            {
              id = "qwen3-8b-q4";
              path = "/var/lib/inferguild/models/qwen3-8b-q4";
              port = 8081;
              parallel = 2;
              args = [ "-c" "32768" ];
            }
            {
              id = "smoke-1b-q4";
              path = "/var/lib/inferguild/models/smoke-1b-q4";
              port = 8082;
            }
          ];
        };
      }
    ];
  };
  cfg = eval.config;
  svc = cfg.systemd.services.beadle;
  exec = svc.serviceConfig.ExecStart;

  # The pkgs instance the module itself evaluated under: the engine
  # rendering below must hash-match the module's, so it renders with
  # the very same pkgs, not a second import.
  evalPkgs = eval.pkgs;
  engines = import ./engines.nix { pkgs = evalPkgs; lib = nixpkgs.lib; };

  # The engine config the module should have rendered, byte for byte.
  expectedEngine = evalPkgs.writeText "beadle-engine.json" (builtins.toJSON {
    identity = "llama.cpp b${toString engines.pin.buildNumber}";
    command = [ "${engines.engines.vulkan}/bin/llama-server" ];
    models = [
      {
        id = "qwen3-8b-q4";
        path = "/var/lib/inferguild/models/qwen3-8b-q4";
        port = 8081;
        parallel = 2;
        args = [ "-c" "32768" ];
      }
      {
        id = "smoke-1b-q4";
        path = "/var/lib/inferguild/models/smoke-1b-q4";
        port = 8082;
        parallel = 1;
        args = [ ];
      }
    ];
  });

  # The minimal shape: enable plus the two required options — the
  # linking device flow (no nodeId/tokenFile), the cpu backend, no
  # models. The conditional half of the flag line: what must be
  # absent.
  evalMin = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.beadle
      {
        services.beadle = {
          enable = true;
          guildhallUrl = "http://hall.lan:8080";
          catalogKeyFile = "/etc/inferguild/guild.pub";
        };
      }
    ];
  };
  execMin = evalMin.config.systemd.services.beadle.serviceConfig.ExecStart;
  minEngines = import ./engines.nix {
    pkgs = evalMin.pkgs;
    lib = nixpkgs.lib;
  };
  expectedEngineMin = evalMin.pkgs.writeText "beadle-engine.json"
    (builtins.toJSON {
      identity = "llama.cpp b${toString minEngines.pin.buildNumber}";
      command = [ "${minEngines.engines.cpu}/bin/llama-server" ];
      models = [ ];
    });

  # The negative shape: three of the module's guards fire together,
  # and no other module assertion does — the token pairing (manual
  # mode needs both options), the RAM-only args guard (a disk-writing
  # engine switch), and the identity guard (a foreign enginePackage
  # without its own engineIdentity would wear the pin's build
  # number). Forcing config.assertions evaluates the failed entries
  # without reaching the toplevel that throws; the check reads the
  # failures instead of crashing the eval.
  evalBad = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.beadle
      {
        services.beadle = {
          enable = true;
          guildhallUrl = "https://guild.example.com";
          catalogKeyFile = "/etc/inferguild/guild.pub";
          nodeId = "n_abc123";
          enginePackage = nixpkgs.legacyPackages.${system}.hello;
          models = [
            {
              id = "qwen3-8b-q4";
              path = "/var/lib/inferguild/models/qwen3-8b-q4";
              port = 8081;
              # All four flag×form combos pinned: bare and =value
              # spellings of both refused switches, so a pattern
              # regressing to =only or bare-only fails the eval.
              args = [
                "--log-file"
                "--log-file=/tmp/llama.log"
                "--slot-save-path"
                "--slot-save-path=/var/tmp/slots"
              ];
            }
          ];
        };
      }
    ];
  };
  badAssertions = lib.filter
    (a: !a.assertion && lib.hasPrefix "services.beadle:" a.message)
    evalBad.config.assertions;

  # The rendered unit file — the text systemd actually reads, not
  # just the serviceConfig attrs (the preStart prefix and the
  # ExecStart line continuation render here, and only here).
  # argAfter pulls one flag's value out of the ExecStart line: the
  # first space-delimited token after the flag — a string compare
  # against a store path, since builtins.match refuses patterns that
  # mention one, and the ExecStart line carries backslash-newline
  # continuations a regex cannot span.
  argAfter =
    needle: line:
    let
      parts = lib.splitString needle line;
    in
    if lib.length parts < 2 then null
    else builtins.head (lib.splitString " " (builtins.elemAt parts 1));
  unitText = cfg.systemd.units."beadle.service".text;
  unitLines = lib.filter (l: l != "") (lib.splitString "\n" unitText);
  execLines = lib.filter (lib.hasPrefix "ExecStart=") unitLines;
  execLine = lib.head execLines;
  execIdx = lib.lists.findFirstIndex
    (lib.hasPrefix "ExecStart=")
    (throw "no ExecStart line in the rendered unit")
    unitLines;
  firstArg = builtins.elemAt unitLines (execIdx + 1);
in
assert lib.hasInfix "/bin/beadle" exec;
assert lib.hasInfix " -guildhall wss://guild.example.com/node" exec;
assert !lib.hasInfix " -state " exec;
assert lib.hasInfix " -control /var/lib/inferguild/beadle.sock" exec;
assert argAfter " -engine " exec == toString expectedEngine;
assert lib.hasInfix " -catalog-key /etc/inferguild/guild.pub" exec;
assert lib.hasInfix " -node n_abc123" exec;
assert lib.hasInfix " -tokens /run/secrets/inferguild-tokens.json" exec;

# The unit boots with the system, as the hardened service user:
# unprivileged user, no privilege escalation, strict filesystem,
# empty capability set, writable footprint the state dir alone — and
# no PrivateDevices: the engine children need the GPU devices.
assert svc.serviceConfig.User == "inferguild-beadle";
assert svc.serviceConfig.Group == "inferguild-beadle";
assert svc.serviceConfig.NoNewPrivileges or false == true;
assert svc.serviceConfig.ProtectSystem == "strict";
assert svc.serviceConfig.ProtectHome or false == true;
assert svc.serviceConfig.CapabilityBoundingSet == [ "" ];
assert svc.serviceConfig.ReadWritePaths == [ "/var/lib/inferguild" ];
assert !(svc.serviceConfig.PrivateDevices or false);
assert svc.serviceConfig.Restart == "always";
assert svc.serviceConfig.RestartSec == 5;
assert svc.serviceConfig.UMask == "0077";
assert svc.serviceConfig.RestrictAddressFamilies == [
  "AF_INET"
  "AF_INET6"
  "AF_UNIX"
];
assert cfg.systemd.services.beadle.after == [ "network-online.target" ];
assert cfg.systemd.services.beadle.wantedBy == [ "multi-user.target" ];
assert cfg.users.users.inferguild-beadle.isSystemUser or false == true;
assert cfg.users.users.inferguild-beadle.uid or 0 == 983;

# The minimal shape: ws (not wss) from an http base, the derived
# /node suffix, no manual-mode flags, the cpu engine from the empty
# backend default, an empty model list — the fresh install's shape.
assert lib.hasInfix " -guildhall ws://hall.lan:8080/node" execMin;
assert !lib.hasInfix " -node " execMin;
assert !lib.hasInfix " -tokens " execMin;
assert !lib.hasInfix " -control " execMin;
assert lib.hasInfix " -state /var/lib/inferguild" execMin;
assert argAfter " -engine " execMin == toString expectedEngineMin;
assert lib.hasInfix "\"models\":[]" (expectedEngineMin.text);

# The negative shape: exactly the three guards above fail — the
# token pairing, the disk-writing args, the foreign engine identity —
# and no other module assertion does. (A bare nixosSystem eval also
# carries NixOS's own fileSystems/loader failures in
# config.assertions. Those are outside this check.)
assert lib.length badAssertions == 3;
assert lib.all
  (sub: lib.any (a: lib.hasInfix sub a.message) badAssertions)
  [
    "nodeId and tokenFile name the pair"
    "disk-writing switches"
    "enginePackage requires engineIdentity"
  ];

# The rendered unit file: the dir seeding runs as root (exactly one
# "+" prefix — NixOS's preStart attr renders WITHOUT one, so the
# module goes through serviceConfig.ExecStartPre), and the ExecStart's
# backslash-newline continuation survived rendering as one command:
# the binary alone on the ExecStart line, its first argument on the
# next line.
assert lib.hasInfix "ExecStartPre=+" unitText;
assert !lib.hasInfix "ExecStartPre=++" unitText;
assert lib.hasInfix "beadle-prestart" unitText;
assert lib.length execLines == 1;
assert lib.hasSuffix "/bin/beadle \\" execLine;
assert lib.hasInfix " -guildhall wss://guild.example.com/node \\" firstArg;

runCommand "beadle-module-eval"
{
  # The rendered engine config, exposed for debugging: `nix eval
  # .#checks.<system>.beadle-module.passthru.engineJson` shows the
  # exact file the unit hands the beadle.
  passthru.engineJson = expectedEngine.text;
  passthru.unitText = unitText;
  meta.description = "eval-level assertions for the beadle NixOS module";
}
  # Eval got this far: every assertion above held. The stamp.
  ''
    touch "$out"
    echo "beadle module: all assertions passed (unit rendered, hardened, engine config covered)" > "$out"
  ''
