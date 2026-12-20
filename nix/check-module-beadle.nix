# The beadle module's eval-level check (issue #76): test
# configurations are evaluated against the real module, and the
# facts a NixOS config renders are asserted IN Nix — the flag line
# the options produce, the engine config's exact JSON bytes, the
# unit's hardening, the user it creates. A broken module fails the
# evaluation itself (`nix flake check` never gets past eval); the
# runCommand is the green stamp.
#
# The engine-config assertion is identity-by-hash: the check renders
# the expected JSON with the same pkgs instance the module evaluated
# under, and the ExecStart must carry THAT derivation's store path.
# Different bytes would hash to a different path and fail the
# assertion — content and wiring are pinned together, with no
# import-from-derivation. Attach-only (#110): the rendered config is
# the URL map, never a command.
{ lib
, runCommand
, self
, nixpkgs
, system
,
}:

let
  # The deployed shape: every surface of the module set at once —
  # manual paste identity (nodeId + tokenFile), a shared engine URL,
  # two models (one with its own url, one carrying the full intake:
  # container, directory, and the claimed words, #147), and a
  # parallel override.
  eval = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.beadle
      {
        services.beadle = {
          enable = true;
          guildhallUrl = "https://guild.example.com";
          catalogKeyFile = "/etc/inferguild/guild.pub";
          engineUrl = "http://127.0.0.1:8000";
          engineIdentity = "vllm 0.8.5";
          parallel = 3;
          nodeId = "n_abc123";
          tokenFile = "/run/secrets/inferguild-tokens.json";
          models = [
            {
              id = "qwen3-8b-q4";
              url = "http://127.0.0.1:8001";
              container = "gguf";
              path = /srv/models/qwen3-8b-q4;
              quant = "q4_k_m";
              context = 32768;
            }
            {
              id = "smoke-1b-q4";
              container = "gguf";
              path = /srv/models/smoke-1b-q4;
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

  # The engine config the module should have rendered, byte for byte.
  expectedEngine = evalPkgs.writeText "beadle-engine.json" (builtins.toJSON {
    identity = "vllm 0.8.5";
    parallel = 3;
    models = [
      {
        id = "qwen3-8b-q4";
        container = "gguf";
        path = toString /srv/models/qwen3-8b-q4;
        url = "http://127.0.0.1:8001";
        quant = "q4_k_m";
        context = 32768;
      }
      {
        id = "smoke-1b-q4";
        container = "gguf";
        path = toString /srv/models/smoke-1b-q4;
      }
    ];
    url = "http://127.0.0.1:8000";
  });

  # The minimal shape: enable plus the two required options — the
  # linking device flow (no nodeId/tokenFile), the shared engine URL
  # default identity. The conditional half of the flag line: what
  # must be absent.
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
  expectedEngineMin = evalMin.pkgs.writeText "beadle-engine.json"
    (builtins.toJSON {
      identity = "attached";
      parallel = 1;
      models = [ ];
    });

  # The negative shape: four of the module's guards fire together,
  # and no other module assertion does — the token pairing (manual
  # mode needs both options), the URL-map hole (no shared engine URL
  # and a model with no url of its own), the container lane's
  # declaration rule (a container without its directory has nothing
  # to hash), and the id-only floor (#147: an attached model names
  # its container and its directory). Forcing config.assertions
  # evaluates the failed entries without reaching the toplevel that
  # throws; the check reads the failures instead of crashing the
  # eval.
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
          models = [
            {
              id = "qwen3-8b-q4";
              container = "gguf";
            }
            { id = "bare-id"; url = "http://127.0.0.1:8001"; }
          ];
        };
      }
    ];
  };
  badAssertions = lib.filter
    (a: !a.assertion && lib.hasPrefix "services.beadle:" a.message)
    evalBad.config.assertions;

  # The stateDir guard: a name systemd cannot take must fail the eval,
  # not the first boot. systemd parses StateDirectory as a
  # whitespace-separated list (a space becomes two directories), and
  # silently drops names it cannot normalize: '.' ("path is not
  # normalized"), and anything reading as absolute — '/var/lib//x'
  # yields stateName "/x" ("path is absolute"). All three slipped past
  # earlier assertions in this PR's history.
  stateDirEval =
    stateDir:
    nixpkgs.lib.nixosSystem {
      inherit system;
      modules = [
        self.nixosModules.beadle
        {
          services.beadle = {
            enable = true;
            guildhallUrl = "https://guild.example.com";
            catalogKeyFile = "/etc/inferguild/guild.pub";
            engineUrl = "http://127.0.0.1:8000";
            inherit stateDir;
          };
        }
      ];
    };
  badStateAssertions =
    stateDir:
    lib.filter
      (a: !a.assertion && lib.hasPrefix "services.beadle:" a.message)
      (stateDirEval stateDir).config.assertions;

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
# no PrivateDevices: the metered engine needs the GPU devices.
assert svc.serviceConfig.User == "inferguild-beadle";
assert svc.serviceConfig.Group == "inferguild-beadle";
assert svc.serviceConfig.NoNewPrivileges or false == true;
assert svc.serviceConfig.ProtectSystem == "strict";
assert svc.serviceConfig.ProtectHome or false == true;
assert svc.serviceConfig.CapabilityBoundingSet == [ "" ];
assert !(svc.serviceConfig ? ReadWritePaths);
assert svc.serviceConfig.StateDirectory == "inferguild";
assert svc.serviceConfig.StateDirectoryMode == "0750";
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
# /node suffix, no manual-mode flags, the default identity and
# parallel, an empty model list — the fresh install's shape.
assert lib.hasInfix " -guildhall ws://hall.lan:8080/node" execMin;
assert !lib.hasInfix " -node " execMin;
assert !lib.hasInfix " -tokens " execMin;
assert !lib.hasInfix " -control " execMin;
assert lib.hasInfix " -state /var/lib/inferguild" execMin;
assert argAfter " -engine " execMin == toString expectedEngineMin;
assert lib.hasInfix "\"models\":[]" (expectedEngineMin.text);

# The negative shape: exactly the four guards above fail — the
# token pairing, the URL-map hole, the container declaration rule,
# and the id-only floor — and no other module assertion does. (A
# bare nixosSystem eval also carries NixOS's own fileSystems/loader
# failures in config.assertions. Those are outside this check.)
assert lib.length badAssertions == 4;
assert lib.all
  (sub: lib.any (a: lib.hasInfix sub a.message) badAssertions)
  [
    "nodeId and tokenFile name the pair"
    "the map (#81) needs one or the other"
    "there is nothing to hash otherwise"
    "byte validation is the trust floor"
  ];

# The stateDir guard fires on every name systemd cannot take, and on
# nothing else — exactly one failing module assertion per bad shape:
# a space (two directories), '.' (unnormalizable, dropped), and an
# empty segment ('/var/lib//x' reads as absolute '/x', dropped).
assert lib.length (badStateAssertions "/var/lib/my beadle") == 1;
assert lib.hasInfix "no empty" (lib.head (badStateAssertions "/var/lib/my beadle")).message;
assert lib.length (badStateAssertions "/var/lib/.") == 1;
assert lib.length (badStateAssertions "/var/lib//x") == 1;
# A legal name stays legal — one segment, charset-safe.
assert lib.length (badStateAssertions "/var/lib/a/b") == 0;

# The rendered unit file: systemd owns the state dir (the
# StateDirectory lines render; no ExecStartPre — the seeding is not
# an exec step anymore, #113), and the ExecStart's backslash-newline
# continuation survived rendering as one command: the binary alone on
# the ExecStart line, its first argument on the next line.
assert !lib.hasInfix "ExecStartPre" unitText;
assert lib.hasInfix "StateDirectory=inferguild" unitText;
assert lib.hasInfix "StateDirectoryMode=0750" unitText;
assert !lib.hasInfix "ReadWritePaths" unitText;
assert lib.hasInfix "User=inferguild-beadle" unitText;
assert lib.hasInfix "Group=inferguild-beadle" unitText;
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
