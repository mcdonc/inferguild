# The guild module's eval-level check (issues #76, #157): test
# configurations are evaluated against the real module, and the
# facts a NixOS config renders are asserted IN Nix — the flag line
# the options produce, the engine config's exact JSON bytes, the
# unit's hardening, the user it runs as (#248: the module creates
# no account). A broken module fails the evaluation itself
# (`nix flake check` never gets past eval); the runCommand is the
# green stamp.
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
  # an existing human account (alice; the module creates none,
  # #248), the identity file under her home (the state dir is its
  # directory, so the unit must not hide /home there), manual paste
  # identity (nodeId + tokenFile), a shared engine URL, two models
  # (one with its own url, one carrying the full intake: container,
  # directory, and the claimed words, #147), and a parallel
  # override.
  eval = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.guild
      {
        services.guild = {
          enable = true;
          user = "alice";
          identityFile = "/home/alice/.local/state/inferguild/node.json";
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
  svc = cfg.systemd.services.guild;
  exec = svc.serviceConfig.ExecStart;

  # The pkgs instance the module itself evaluated under: the engine
  # rendering below must hash-match the module's, so it renders with
  # the very same pkgs, not a second import.
  evalPkgs = eval.pkgs;

  # The engine config the module should have rendered, byte for byte.
  expectedEngine = evalPkgs.writeText "guild-engine.json" (builtins.toJSON {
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

  # The minimal shape: enable, the required inputs (#248's two —
  # user and identityFile — beside the always-required guildhallUrl
  # and catalogKeyFile), the shared engine URL default identity.
  # Attach mode: no manual flags, no --control, and the state dir
  # outside /home, so ProtectHome stays on.
  evalMin = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.guild
      {
        services.guild = {
          enable = true;
          user = "alice";
          identityFile = "/srv/inferguild/node.json";
          guildhallUrl = "http://hall.lan:8080";
          catalogKeyFile = "/etc/inferguild/guild.pub";
        };
      }
    ];
  };
  execMin = evalMin.config.systemd.services.guild.serviceConfig.ExecStart;
  svcMin = evalMin.config.systemd.services.guild.serviceConfig;
  expectedEngineMin = evalMin.pkgs.writeText "guild-engine.json"
    (builtins.toJSON {
      identity = "attached";
      parallel = 1;
      models = [ ];
    });

  # The negative shape: six of the module's guards fire together,
  # and no other module assertion does — the required user (#248:
  # the module creates no account), the required identityFile, the
  # token pairing (manual mode needs both options), the URL-map hole
  # (no shared engine URL and a model with no url of its own), the
  # container lane's declaration rule (a container without its
  # directory has nothing to hash), and the id-only floor (#147: an
  # attached model names its container and its directory). Forcing
  # config.assertions evaluates the failed entries without reaching
  # the toplevel that throws; the check reads the failures instead
  # of crashing the eval.
  evalBad = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.guild
      {
        services.guild = {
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
    (a: !a.assertion && lib.hasPrefix "services.guild:" a.message)
    evalBad.config.assertions;

  # The state-dir sanity guards (#248): identityFile's directory is
  # the unit's writable hole, so a degenerate one must fail the
  # eval, not the first boot — and never the namespace.
  identityFileEval =
    f:
    nixpkgs.lib.nixosSystem {
      inherit system;
      modules = [
        self.nixosModules.guild
        {
          services.guild = {
            enable = true;
            user = "alice";
            guildhallUrl = "https://guild.example.com";
            catalogKeyFile = "/etc/inferguild/guild.pub";
            engineUrl = "http://127.0.0.1:8000";
            identityFile = f;
          };
        }
      ];
    };
  badFileAssertions =
    f:
    lib.filter
      (a: !a.assertion && lib.hasPrefix "services.guild:" a.message)
      (identityFileEval f).config.assertions;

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
  unitText = cfg.systemd.units."guild.service".text;
  unitLines = lib.filter (l: l != "") (lib.splitString "\n" unitText);
  execLines = lib.filter (lib.hasPrefix "ExecStart=") unitLines;
  execLine = lib.head execLines;
  execIdx = lib.lists.findFirstIndex
    (lib.hasPrefix "ExecStart=")
    (throw "no ExecStart line in the rendered unit")
    unitLines;
  firstArg = builtins.elemAt unitLines (execIdx + 1);
in
assert lib.hasInfix "/bin/guild" exec;
assert lib.hasInfix " --guildhall wss://guild.example.com/node" exec;
assert !lib.hasInfix " --state " exec;
assert lib.hasInfix " --control /home/alice/.local/state/inferguild/guild.sock" exec;
assert argAfter " --engine " exec == toString expectedEngine;
assert lib.hasInfix " --catalog-key /etc/inferguild/guild.pub" exec;
assert lib.hasInfix " --node n_abc123" exec;
assert lib.hasInfix " --tokens /run/secrets/inferguild-tokens.json" exec;

# The unit boots with the system, as an existing user of the
# operator's choosing (#248): no privilege escalation, strict
# filesystem, empty capability set, writable footprint the state dir
# alone — and no PrivateDevices: the metered engine needs the GPU
# devices. Home-hiding follows the state dir: under /home it gives
# way, so the daemon can reach its own identity.
assert svc.serviceConfig.User == "alice";
assert svc.serviceConfig.Group == "users";
assert svc.serviceConfig.NoNewPrivileges or false == true;
assert svc.serviceConfig.ProtectSystem == "strict";
assert svc.serviceConfig.ProtectHome or true == false;
assert svc.serviceConfig.CapabilityBoundingSet == [ "" ];
assert svc.serviceConfig.ReadWritePaths
  == [ "-/home/alice/.local/state/inferguild" ];
assert !(svc.serviceConfig ? StateDirectory);
assert !(svc.serviceConfig ? StateDirectoryMode);
assert !(svc.serviceConfig.PrivateDevices or false);
assert svc.serviceConfig.Restart == "always";
assert svc.serviceConfig.RestartSec == 5;
assert svc.serviceConfig.UMask == "0077";
assert svc.serviceConfig.RestrictAddressFamilies == [
  "AF_INET"
  "AF_INET6"
  "AF_UNIX"
];
assert cfg.systemd.services.guild.after == [ "network-online.target" ];
assert cfg.systemd.services.guild.wantedBy == [ "multi-user.target" ];

# No account is minted (#248): the operator's user exists already,
# and the module adds nothing beside it.
assert !(cfg.users.users ? alice);

# The minimal shape: ws (not wss) from an http base, the derived
# /node suffix, no manual-mode flags, no --control, the default
# identity and parallel, an empty model list — the fresh install's
# shape. Its state dir sits outside /home, so ProtectHome stays on
# while the writable hole still opens, and the group default is the
# conventional human-accounts group.
assert lib.hasInfix " --guildhall ws://hall.lan:8080/node" execMin;
assert !lib.hasInfix " --node " execMin;
assert !lib.hasInfix " --tokens " execMin;
assert !lib.hasInfix " --control " execMin;
assert lib.hasInfix " --state /srv/inferguild" execMin;
assert argAfter " --engine " execMin == toString expectedEngineMin;
assert lib.hasInfix "\"models\":[]" (expectedEngineMin.text);
assert svcMin.ProtectHome or false == true;
assert svcMin.ReadWritePaths == [ "-/srv/inferguild" ];
assert svcMin.Group == "users";

# The negative shape: exactly the six guards above fail — the
# required user, the required identityFile, the token pairing, the
# URL-map hole, the container declaration rule, and the id-only
# floor — and no other module assertion does. (A bare nixosSystem
# eval also carries NixOS's own fileSystems/loader failures in
# config.assertions. Those are outside this check.)
assert lib.length badAssertions == 6;
assert lib.all
  (sub: lib.any (a: lib.hasInfix sub a.message) badAssertions)
  [
    "user is required"
    "identityFile is required"
    "nodeId and tokenFile name the pair"
    "the map (#81) needs one or the other"
    "there is nothing to hash otherwise"
    "byte validation is the trust floor"
  ];

# The root case is one failure: dirOf "/node.json" is "/", which
# trims to "" — the root/empty guard fires; the normalized-segment
# guard sees no segments and stays silent.
assert lib.length (badFileAssertions "/node.json") == 1;
assert lib.any (a: lib.hasInfix "filesystem root" a.message)
  (badFileAssertions "/node.json");
assert lib.length (badFileAssertions "/srv/./node.json") == 1;
assert lib.hasInfix "normalized"
  (lib.head (badFileAssertions "/srv/./node.json")).message;
assert lib.length (badFileAssertions "/home/node.json") == 1;
assert lib.hasInfix "nest inside"
  (lib.head (badFileAssertions "/home/node.json")).message;
# A sane nested path fires nothing.
assert lib.length
  (badFileAssertions "/home/alice/.local/state/inferguild/node.json") == 0;

# The rendered unit file: systemd owns nothing in the state dir (no
# StateDirectory lines; no ExecStartPre — the daemon's own loud
# refusal is what a missing dir earns, #248), the writable hole
# renders with its '-' prefix, and the ExecStart's backslash-newline
# continuation survived rendering as one command: the binary alone
# on the ExecStart line, its first argument on the next line.
assert !lib.hasInfix "ExecStartPre" unitText;
assert !lib.hasInfix "StateDirectory" unitText;
assert lib.hasInfix "ReadWritePaths=-/home/alice/.local/state/inferguild" unitText;
assert lib.hasInfix "User=alice" unitText;
assert lib.hasInfix "Group=users" unitText;
assert lib.length execLines == 1;
assert lib.hasSuffix "/bin/guild serve \\" execLine;
assert lib.hasInfix " --guildhall wss://guild.example.com/node \\" firstArg;

runCommand "guild-module-eval"
{
  # The rendered engine config, exposed for debugging: `nix eval
  # .#checks.<system>.guild-module.passthru.engineJson` shows the
  # exact file the unit hands the daemon.
  passthru.engineJson = expectedEngine.text;
  passthru.unitText = unitText;
  meta.description = "eval-level assertions for the daemon NixOS module";
}
  # Eval got this far: every assertion above held. The stamp.
  ''
    touch "$out"
    echo "daemon module: all assertions passed (unit rendered, hardened, engine config covered)" > "$out"
  ''
