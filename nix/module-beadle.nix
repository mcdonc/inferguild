# The beadle NixOS module (issue #76): declarative install and
# configuration of the beadle — the node agent that dials the
# guildhall, supervises the engine, and serves the member's idle GPU
# hours. The NixOS expression of the same outcome as the install
# script's unit (#72): a dedicated unprivileged system user, the
# hardened unit, serving from boot. No install script, no
# hand-edited unit.
#
# A minimal deployment:
#
#   services.beadle = {
#     enable = true;
#     guildhallUrl = "https://guild.example.com";
#     catalogKeyFile = "/etc/inferguild/guild.pub";
#     backend = "vulkan";
#     models = [
#       {
#         id = "qwen3-8b-q4";
#         path = "/var/lib/inferguild/models/qwen3-8b-q4";
#         port = 8081;
#       }
#     ];
#   };
#
# The module renders the beadle's engine config from the options
# into a store file — nothing under /etc to hand-edit. The engine
# comes from the Nix closure too: nix/engines.nix's pinned llama.cpp
# derivation for the chosen backend, selected by `backend`. On NixOS
# the store supplies the loader and the CUDA runtime, so the
# checksummed release-channel archives (#54) and their hermetic
# wrapper (#64) have no role here — that machinery is for member
# machines without a Nix store.
#
# Identity works both ways (#20). The default is the linking device
# flow: the beadle dials unlinked, prints the approval link into the
# journal, and the member approves it — node.json (0600) lands in
# the state dir and survives there:
#
#   journalctl -u beadle | grep -m1 https
#
# A declarative paste instead: set nodeId and tokenFile together —
# tokenFile is the phase-0 tokens JSON (node_id → token), a
# secret-manager-rendered file (sops-nix, agenix) the unit only
# reads.
#
# The guildhall module (#77) joins this one under the same flake;
# the two are independent — enabling one never requires the other.
{ config
, lib
, pkgs
, ...
}:

let
  cfg = config.services.beadle;

  # The pinned engine matrix (issue #19), built through the
  # consumer's nixpkgs. Forcing `engines.engines.${cfg.backend}`
  # pulls the chosen llama.cpp derivation into the system closure;
  # the pin's build number renders the identity.
  engines = import ./engines.nix { inherit pkgs lib; };

  # The engine derivation for the chosen backend. Overridable per
  # option; cuda12 needs the consumer's allowUnfree (the toolkit is
  # the only unfree software the matrix evaluates).
  engine =
    if cfg.enginePackage != null
    then cfg.enginePackage
    else engines.engines.${cfg.backend};

  # hello.daemon.engine's value — the family the club records and
  # the build number engine_build_min floors guild-built nodes at
  # (#83). The pin is the honest stamp for the derivation the flake
  # ships; an overridden enginePackage sets engineIdentity too.
  engineIdentity =
    if cfg.engineIdentity != null
    then cfg.engineIdentity
    else "llama.cpp b${toString engines.pin.buildNumber}";

  # Quote a systemd ExecStart argument when it holds anything outside
  # the unambiguous set. ExecStart is argv, not a shell line, but
  # specifier expansion applies inside quotes too (%X specifiers and
  # ${VAR}), so % and $ are doubled along with escaping backslash and
  # double quote.
  escapeExecArg =
    s:
    if builtins.match "[[:alnum:]@:_.+/:=-]*" s != null then s
    else
      "\""
      + lib.replaceStrings [ "\\" "\"" "%" "$" ] [ "\\\\" "\\\"" "%%" "$$" ] s
      + "\"";

  # The beadle's -guildhall flag wants the /node websocket URL; the
  # option carries the guildhall's base URL (the same base `beadle
  # status -guildhall` takes). https upgrades to wss, like the
  # install script stamps it. A base with a path — a reverse-proxy
  # prefix such as https://host/guildhall — keeps the path: the hall
  # serves /node under the prefix, so the socket URL is the prefix
  # plus /node, never a bare /node at the host.
  nodeUrl =
    let
      base = lib.removeSuffix "/" cfg.guildhallUrl;
      scheme = if lib.hasPrefix "https://" base || lib.hasPrefix "wss://" base then "wss" else "ws";
      rest = lib.removePrefix "wss://" (lib.removePrefix "ws://"
        (lib.removePrefix "https://" (lib.removePrefix "http://" base)));
      hostPath = lib.splitString "/" rest;
      prefix = lib.concatMapStrings (p: "/" + p) (builtins.tail hostPath);
    in
    "${scheme}://${builtins.head hostPath}${prefix}/node";

  # The models dir lives inside the state dir by default; an
  # override outside it needs its own writable path (systemd
  # ProtectSystem=strict makes everything else read-only, and the
  # verifier fetches weight shards beside the configured path —
  # writes there are the beadle's own).
  modelsDir = toString cfg.modelsDir;
  modelsDirOutside = !lib.hasPrefix (toString cfg.stateDir + "/") modelsDir;

  # The node token (#20): manual mode is both flags or neither —
  # the pairing is the paste path; nulls mean the device flow.
  manualMode = cfg.nodeId != null && cfg.tokenFile != null;

  # The beadle's whole configuration is its flag line and the
  # rendered engine config — the module builds both from the options
  # above. systemd ExecStart is argv, not a shell line;
  # escapeExecArg quotes an argument only when the value needs it.
  # Manual mode never passes -state: the beadle refuses the manual
  # pair and -state together (resolveIdentity's two modes), so the
  # state dir enters as the control socket's home alone — pause and
  # status keep working, and node.json is simply not a thing this
  # mode owns.
  args = lib.concatStringsSep " \\\n    " (
    [
      "-guildhall ${escapeExecArg nodeUrl}"
      "-engine ${escapeExecArg (toString engineConfig)}"
      "-catalog-key ${escapeExecArg (toString cfg.catalogKeyFile)}"
    ]
    ++ lib.optionals manualMode [
      "-node ${escapeExecArg cfg.nodeId}"
      "-tokens ${escapeExecArg (toString cfg.tokenFile)}"
      "-control ${escapeExecArg (toString cfg.stateDir + "/beadle.sock")}"
    ]
    ++ lib.optionals (!manualMode) [
      "-state ${escapeExecArg (toString cfg.stateDir)}"
    ]
  );

  # The beadle refuses duplicate ids, unusable ports, and paths
  # outside the models home at boot; the module asserts them here,
  # so a broken config fails the switch, not the first dial.
  allModelsUnique =
    let ids = map (m: m.id) cfg.models;
    in lib.length ids == lib.length (lib.unique ids);

  allPortsUsable = lib.all
    (m: m.port >= 1 && m.port <= 65535)
    cfg.models
  && allUniqueBy (m: m.port) cfg.models;

  allUniqueBy = f: list:
    let keys = map f list;
    in lib.length keys == lib.length (lib.unique keys);

  allPathsInside = lib.all
    (m:
      lib.hasPrefix (modelsDir + "/") (toString m.path)
      && !lib.hasInfix "/.." (toString m.path))
    cfg.models;

  # The RAM-only discipline (#23): the beadle refuses the engine's
  # known disk-writing switches wherever an operator could add them
  # — the model args are the one place this module writes into the
  # command line. Bare and =value forms both count (builtins.match is
  # a full-string ERE, so .* is what lets the =value spelling
  # through), like the binary's own refusal — the list must move
  # with internal/engine/config.go's diskWriteFlags.
  noDiskWriteArgs = lib.all
    (a:
      builtins.match "--log-file.*" a == null
      && builtins.match "--slot-save-path.*" a == null)
    (lib.concatMap (m: m.args) cfg.models);

  # ProtectHome=true hides /home and /root wholesale, and
  # ReadWritePaths cannot undo it — any of the unit's paths living
  # there passes eval and fails at boot. Paths are dirs and files
  # alike; optional ones are checked when set.
  underProtectedHome = p:
    let s = toString p;
    in lib.hasPrefix "/home/" s || s == "/home"
      || lib.hasPrefix "/root/" s || s == "/root";

  noPathUnderProtectedHome =
    !underProtectedHome cfg.stateDir
    && !underProtectedHome cfg.modelsDir
    && !(cfg.tokenFile != null && underProtectedHome cfg.tokenFile)
    && !(cfg.catalogKeyFile != null && underProtectedHome cfg.catalogKeyFile);

  # The engine config, rendered from the options into the store —
  # the file the install script would have written to
  # $STATE_DIR/engine.json, only now a store path the unit reads and
  # the next switch replaces. Spawn mode is the shape: the pinned
  # llama-server's absolute store path is the command, and each
  # model's weights dir anchors the verifier's shard cache.
  engineConfig = pkgs.writeText "beadle-engine.json" (builtins.toJSON {
    identity = engineIdentity;
    command = [ "${engine}/bin/llama-server" ];
    models = map
      (m: {
        inherit (m) id port parallel args;
        path = toString m.path;
      })
      cfg.models;
  });
in
{
  options.services.beadle = {
    enable = lib.mkEnableOption "the beadle — inferguild's node agent: it dials the guildhall, supervises the pinned engine, and serves idle GPU hours to the guild";

    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ./beadle.nix { };
      defaultText = lib.literalExpression "pkgs.callPackage ./beadle.nix { }";
      description = ''
        The beadle package to run. Override with the flake's own
        output to get the git-stamped build:
        `inputs.inferguild.packages.''${pkgs.system}.beadle`.
      '';
    };

    guildhallUrl = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The guildhall's base URL (`http://` or `https://` — the same
        base `beadle status -guildhall` takes). The module derives
        the `/node` websocket URL from it: http upgrades to ws,
        https to wss. Required when the service is enabled.
      '';
    };

    stateDir = lib.mkOption {
      type = lib.types.path;
      default = "/var/lib/inferguild";
      description = ''
        The beadle's state directory: node.json holds the granted
        identity (0600, written by the device flow), beadle.sock is
        the control socket (`beadle pause`, `beadle status`), and
        models/ — the default modelsDir — sits inside it. Created
        and owned by the service user.
      '';
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "inferguild-beadle";
      description = "The unprivileged system user the beadle runs as (the install script's #72 user).";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "inferguild-beadle";
      description = "The group of the service user.";
    };

    nodeId = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        Manual mode's node id (`n_...`, PROTOCOL §2's phase-0
        paste). Set it together with tokenFile; leave both unset
        for the default linking device flow — the beadle prints the
        approval link into the journal on first boot, and node.json
        carries the granted identity from then on. Manual mode is
        not linking mode: the unit passes the state dir as the
        control socket's home (`-control`), never as `-state` — the
        beadle refuses the manual pair and `-state` together.
      '';
    };

    tokenFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        Manual mode's tokens file — the phase-0 JSON map
        (node_id → token), read-only to the unit. A
        secret-manager-rendered file works (sops-nix, agenix): the
        beadle only reads it. Must be set together with nodeId.
      '';
    };

    catalogKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The guild catalog key's public half (PKCS#8/PKIX PEM) — the
        key the beadle pins to verify every catalog and challenge
        before a model may load, advertise, or serve (#43, §4). The
        install script fetches it from the guildhall and pins it;
        declaratively the founder distributes it out-of-band (a
        store path, a provisioned file). Required when the service
        is enabled: without it the beadle refuses to boot.
      '';
    };

    backend = lib.mkOption {
      type = lib.types.enum [ "cpu" "vulkan" "cuda12" ];
      default = "cpu";
      description = ''
        The pinned engine build (nix/engines.nix's llama.cpp
        matrix) the beadle execs. cpu is the portable floor. vulkan
        is for vendor-neutral GPUs; the member machine supplies the
        driver's ICD. cuda12 is for NVIDIA, with the CUDA runtime
        inside the closure. Evaluating cuda12 requires
        `nixpkgs.config.allowUnfree` (the CUDA toolkit); it is the
        only backend that does.
      '';
    };

    enginePackage = lib.mkOption {
      type = lib.types.nullOr lib.types.package;
      default = null;
      description = ''
        The engine derivation the beadle execs, overriding the
        `backend` selection. Set engineIdentity alongside it: the
        default identity stamps nix/engines.nix's pinned build
        number, and a different engine must not wear the pin's
        number.
      '';
    };

    engineIdentity = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The engine identity string (`hello.daemon.engine`,
        `llama.cpp b13368` by default — family plus build number).
        Override when enginePackage is not the flake's pinned
        build: the build number in the identity is what
        engine_build_min floors guild-built models at.
      '';
    };

    modelsDir = lib.mkOption {
      type = lib.types.path;
      default = cfg.stateDir + "/models";
      defaultText = lib.literalExpression "''${config.services.beadle.stateDir}/models";
      description = ''
        The weights home: every configured model's path lives under
        it (asserted), the unit creates it, and — together with the
        state dir — it is the only place on disk the beadle may
        write. The verifier fetches each model's shards beside its
        path, hash-checked against the signed catalog, so the
        directory must stay writable.
      '';
    };

    models = lib.mkOption {
      type = lib.types.listOf (lib.types.submodule {
        options = {
          id = lib.mkOption {
            type = lib.types.nonEmptyStr;
            description = "The model id as the catalog names it (capacity models[].id).";
          };
          path = lib.mkOption {
            type = lib.types.path;
            description = ''
              The weights directory under modelsDir. The verified
              shard the catalog's artifact set names is what the
              engine loads — the verifier fetches and hashes it
              beside this path, never loading it blind.
            '';
          };
          port = lib.mkOption {
            type = lib.types.port;
            description = ''
              The child's 127.0.0.1 listen port. One per model —
              one process serves one model, and ports are identity
              in spawn mode.
            '';
          };
          parallel = lib.mkOption {
            type = lib.types.int;
            default = 1;
            description = "The child's --parallel (its /slots size and the slots_free fallback).";
          };
          args = lib.mkOption {
            type = lib.types.listOf lib.types.str;
            default = [ ];
            description = ''
              Extra engine flags for this model's command line
              (context size and the like). The engine's known
              disk-writing switches (`--log-file`,
              `--slot-save-path`) are refused here and by the
              beadle's own config load — the RAM-only discipline
              (#23) has no on-disk exception to hand out.
            '';
          };
        };
      });
      default = [ ];
      description = ''
        The models this node serves — spawn mode, one llama-server
        child per entry. The empty list is the fresh install's
        shape: the node links and advertises nothing until models
        are configured.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = cfg.guildhallUrl != null;
        message = "services.beadle: guildhallUrl is required — the beadle has nowhere to dial without it.";
      }
      {
        assertion = cfg.guildhallUrl == null || lib.hasPrefix "http://" cfg.guildhallUrl || lib.hasPrefix "https://" cfg.guildhallUrl;
        message = ''services.beadle: guildhallUrl must be http(s) ("https://guild.example.com") — the module derives the /node websocket URL from it.'';
      }
      {
        assertion = cfg.catalogKeyFile != null;
        message = ''services.beadle: catalogKeyFile is required — without the pinned guild key nothing verifies, and the beadle refuses to boot (#43).'';
      }
      {
        assertion = (cfg.nodeId != null) == (cfg.tokenFile != null);
        message = ''services.beadle: nodeId and tokenFile name the pair — set both (manual paste, #20) or neither (the linking device flow).'';
      }
      {
        assertion = allModelsUnique;
        message = "services.beadle: model ids must be unique — one entry per id (the beadle refuses duplicates at boot).";
      }
      {
        assertion = allPortsUsable;
        message = "services.beadle: each model needs its own port in 1–65535 — ports are identity in spawn mode, and two models on one port crash-loop the second child.";
      }
      {
        assertion = allPathsInside;
        message = ''services.beadle: every model's path must live under modelsDir (${modelsDir}) — it is the writable weights home; ProtectSystem=strict leaves everything else read-only.'';
      }
      {
        assertion = noPathUnderProtectedHome;
        message = "services.beadle: stateDir, modelsDir, tokenFile, and catalogKeyFile must not live under /home or /root — ProtectHome=true hides both from the unit, and ReadWritePaths cannot undo that; pick locations outside them.";
      }
      {
        assertion = noDiskWriteArgs;
        message = "services.beadle: model args refuse the engine's disk-writing switches (--log-file, --slot-save-path) — the RAM-only discipline (#23).";
      }
      {
        assertion = cfg.enginePackage != null -> cfg.engineIdentity != null;
        message = "services.beadle: enginePackage requires engineIdentity — the default identity stamps nix/engines.nix's pinned build number, and a foreign engine must not wear it: engine_build_min floors models on that number (#83).";
      }
    ];

    users.users.${cfg.user} = {
      isSystemUser = true;
      group = cfg.group;
      # Pinned so a host's user churn never strands stateDir
      # ownership on a shifted uid. 983 sits below the human range
      # beside the guildhall's 982; change both together.
      uid = 983;
      # The install script's --home-dir STATE_DIR (#72): the
      # engine's shader caches and any $HOME lookups land in the
      # one writable place, not in an unwritable NixOS default.
      home = cfg.stateDir;
      description = "inferguild beadle service user";
    };
    users.groups.${cfg.group} = {
      gid = 983;
    };

    systemd.services.beadle = {
      description = "inferguild beadle — the guild node agent";
      wantedBy = [ "multi-user.target" ];
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];

      # State the beadle expects but never creates: the state dir
      # (node.json, beadle.sock), the models home, and each
      # configured model's weights directory — the verifier fetches
      # shards INTO the model's path, and a missing directory fails
      # the first fetch ENOENT (nothing on the verify path does
      # MkdirAll). All of it must exist writable for the service
      # user before the first dial. The seeding runs as root
      # (install -o/-g), and NixOS's preStart attr renders WITHOUT
      # the root prefix — the "+" on ExecStartPre below is what
      # defers the privilege drop until after the seeding.

      serviceConfig = {
        ExecStartPre = [
          "+${
            pkgs.writeShellScript "beadle-prestart" ''
              set -eu
              install -d -o ${lib.escapeShellArg cfg.user} -g ${lib.escapeShellArg cfg.group} -m 0750 ${lib.escapeShellArg (toString cfg.stateDir)}
              install -d -o ${lib.escapeShellArg cfg.user} -g ${lib.escapeShellArg cfg.group} -m 0750 ${lib.escapeShellArg modelsDir}
              ${lib.concatStringsSep "\n" (map
                (m: "install -d -o ${lib.escapeShellArg cfg.user} -g ${lib.escapeShellArg cfg.group} -m 0750 ${lib.escapeShellArg (toString m.path)}")
                cfg.models)}
            ''
          }"
        ];
        Type = "simple";
        ExecStart = "${cfg.package}/bin/beadle \\\n    ${args}";
        User = cfg.user;
        Group = cfg.group;
        # The install script's #72 unit: a dial-out agent comes
        # back from anything short of a config refusal.
        Restart = "always";
        RestartSec = 5;
        UMask = "0077";

        # The #72 unit's hardening, carried over. PrivateDevices is
        # deliberately absent: the engine children need the GPU
        # devices (/dev/nvidia*, /dev/dri, /dev/kfd), and hiding
        # them would hide the machine's whole reason to join. The
        # writable footprint is the state dir (models included by
        # default); everything else is read-only, so the engine
        # holds weights it fetched under the catalog's hash rule
        # and nothing else.
        NoNewPrivileges = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        PrivateTmp = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectKernelLogs = true;
        ProtectControlGroups = true;
        ProtectClock = true;
        ProtectHostname = true;
        LockPersonality = true;
        RestrictSUIDSGID = true;
        RestrictRealtime = true;
        CapabilityBoundingSet = [ "" ];
        SystemCallArchitectures = "native";
        RestrictAddressFamilies = [
          "AF_INET"
          "AF_INET6"
          "AF_UNIX"
        ];
        ReadWritePaths =
          [ (toString cfg.stateDir) ]
          ++ lib.optional modelsDirOutside modelsDir;
      };
    };

    # The operator's CLI on PATH — `beadle pause -state <stateDir>`,
    # `beadle resume`, and `beadle status`. The daemon chmods the
    # control socket to 0600 and the state dir is 0750 owned by the
    # service user: only root (through sudo) and the service user
    # connect — group membership buys directory traversal and
    # nothing else. In manual mode (`nodeId` + `tokenFile`) status
    # resolves the identity from -node/-tokens, not the state dir —
    # the device flow's node.json is not there.
    environment.systemPackages = [ cfg.package ];
  };
}
