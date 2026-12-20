# The beadle NixOS module (issue #76, attach-only since #110):
# declarative install and configuration of the beadle — the node
# agent that dials the guildhall, meters the member's engine, and
# serves the member's idle GPU hours. The NixOS expression of the
# same outcome as the install script's unit (#72): a dedicated
# unprivileged system user, the hardened unit, serving from boot. No
# install script, no hand-edited unit.
#
# A minimal deployment:
#
#   services.beadle = {
#     enable = true;
#     guildhallUrl = "https://guild.example.com";
#     catalogKeyFile = "/etc/inferguild/guild.pub";
#     engineUrl = "http://127.0.0.1:8000";
#     models = [
#       { id = "qwen3-8b-q4"; container = "gguf"; path = /srv/models/qwen3-8b-q4;
#         quant = "q4_k_m"; context = 32768; }
#       { id = "llama-3.3-70b"; url = "http://127.0.0.1:8001";
#         container = "safetensors"; path = /srv/models/llama-3.3-70b; }
#     ];
#   };
#
# The module renders the beadle's engine config from the options
# into a store file — nothing under /etc to hand-edit. Attach-only
# (#110): the beadle meters an engine the member runs; the module
# never spawns one, so there is no engine derivation in this module
# and no backend to choose. Every model names the container (#89)
# and the directory it lies in — hashed in place for the hash rung;
# keep such directories outside /home (the unit hides it). An id
# alone is refused at the eval (#147): the declared rung is not
# produced at launch.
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

  # Quote a systemd ExecStart argument when it holds anything outside
  # the unambiguous set. ExecStart is argv, not a shell line;
  # escapeExecArg quotes an argument only when the value needs it.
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

  # The node token (#20): manual mode is both flags or neither —
  # the pairing is the paste path; nulls mean the device flow.
  manualMode = cfg.nodeId != null && cfg.tokenFile != null;

  # systemd's StateDirectory names paths relative to /var/lib; the
  # assertion below pins stateDir to that tree, so the name is the
  # remainder of the path. Nested names ("a/b") are legal.
  stateName = lib.removeSuffix "/"
    (lib.removePrefix "/var/lib/" (toString cfg.stateDir));

  # The beadle's whole configuration is its flag line and the
  # rendered engine config — the module builds both from the options
  # above.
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

  # The beadle refuses duplicate ids at boot; the module asserts
  # them here, so a broken config fails the switch, not the first
  # dial.
  allModelsUnique =
    let ids = map (m: m.id) cfg.models;
    in lib.length ids == lib.length (lib.unique ids);

  # The engine config, rendered from the options into the store —
  # the file the installer would have written to
  # $STATE_DIR/engine.json, only now a store path the unit reads.
  # Attach mode is the shape (#110): the engine's URL, the identity
  # label, and the model map — every model with its container
  # declaration (#89, mandatory since #147) and the serving facts
  # it claims (#147, optional: an absent word claims nothing, and
  # the entry's word governs).
  engineConfig = pkgs.writeText "beadle-engine.json" (builtins.toJSON ({
    identity = cfg.engineIdentity;
    parallel = cfg.parallel;
    models = map
      (m:
        { inherit (m) id container; path = toString m.path; }
          // (if m.url != null then { inherit (m) url; } else { })
          // (if m.quant != null then { inherit (m) quant; } else { })
          // (if m.context != null then { inherit (m) context; } else { }))
      cfg.models;
  } // (if cfg.engineUrl != null then { url = cfg.engineUrl; } else { })));
in
{
  options.services.beadle = {
    enable = lib.mkEnableOption "the beadle — inferguild's node agent: it dials the guildhall, meters the member's engine, and serves idle GPU hours to the guild";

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
        https to wss. A reverse-proxy path prefix survives. Required
        when the service is enabled.
      '';
    };

    stateDir = lib.mkOption {
      type = lib.types.path;
      default = "/var/lib/inferguild";
      description = ''
        The beadle's state directory: node.json holds the granted
        identity (0600, written by the device flow) and beadle.sock
        is the control socket (`beadle pause`, `beadle status`).
        systemd creates it before the unit starts (StateDirectory)
        and owns it to the service user at mode 0750. Must live
        under /var/lib.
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
        before a model may advertise or serve (#43, §4). The install
        script fetches it from the guildhall and pins it;
        declaratively the founder distributes it out-of-band (a
        store path, a provisioned file). Required when the service
        is enabled: without it the beadle refuses to boot.
      '';
    };

    engineUrl = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The member engine's base URL (http:// or https://) — the
        OpenAI-compatible server the beadle meters (llama-server,
        vLLM, Radiance, Ollama, oMLX, llama-swap). The model map's
        default (#81): a model that names no url of its own resolves
        to it. Required unless every model names its own url.
      '';
    };

    engineIdentity = lib.mkOption {
      type = lib.types.str;
      default = "attached";
      description = ''
        The engine identity string hello.daemon.engine carries —
        family plus optional version ("llama.cpp b4321", "vllm
        0.8.5"). The family is the label's first field; the version
        is only a fallback, the advertisement prefers the engine's
        own answer to /version. A one-word label keeps the wire's
        version empty.
      '';
    };

    parallel = lib.mkOption {
      type = lib.types.int;
      default = 1;
      description = ''
        The engine-level concurrency (#82): the slots_free every
        model advertises when the engine speaks no /slots. One, the
        honest default, never zero.
      '';
    };

    models = lib.mkOption {
      type = lib.types.listOf (lib.types.submodule {
        options = {
          id = lib.mkOption {
            type = lib.types.nonEmptyStr;
            description = "The model id as the catalog names it (capacity models[].id).";
          };
          url = lib.mkOption {
            type = lib.types.nullOr lib.types.str;
            default = null;
            description = ''
              This model's own engine base URL — one process per
              model (the vLLM shape). Empty resolves to the shared
              engineUrl (#81's map).
            '';
          };
          container = lib.mkOption {
            type = lib.types.nullOr lib.types.nonEmptyStr;
            default = null;
            description = ''
              The catalog container format the engine loads — gguf,
              rad, safetensors, exl2, exl3, or nvfp4 (#89). The
              beadle hashes the signed set in place, and the ad
              claims hash-verified with the set's manifest digest.
              Mandatory since #147: byte validation is the trust
              floor, and an id attached by name alone is a config
              the daemon refuses at boot. The module's assertion
              refuses the half declaration at the eval.
            '';
          };
          path = lib.mkOption {
            type = lib.types.nullOr lib.types.path;
            default = null;
            description = ''
              The directory the declared container lies in (an HF
              snapshot directory, say) — required, beside the
              container. Keep it outside /home: the unit hides that
              tree. Readable is enough — nothing here is ever
              written.
            '';
          };
          quant = lib.mkOption {
            type = lib.types.nullOr lib.types.nonEmptyStr;
            default = null;
            description = ''
              The quantization the member claims this id serves
              (#147). The word check compares it against the signed
              entry's and refuses a contradiction; an absent word
              claims nothing, and the entry's governs alone.
            '';
          };
          context = lib.mkOption {
            type = lib.types.nullOr lib.types.ints.positive;
            default = null;
            description = ''
              The context window the member claims this id serves
              (#147). Exact match against the signed entry, at every
              rung: the entry's number is the routing contract, so a
              smaller window is a refusal, not a stricter fact.
              Zero claims nothing — omit the field (null) rather
              than naming 0.
            '';
          };
        };
      });
      default = [ ];
      description = ''
        The models this node serves — the URL map's ids (#81). The
        empty list is the fresh install's shape: the node links and
        advertises nothing until models are configured.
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
        assertion = cfg.engineUrl != null || lib.all (m: m.url != null) cfg.models;
        message = ''services.beadle: engineUrl is required unless every model names its own url — the map (#81) needs one or the other.'';
      }
      {
        assertion = lib.all (m: m.container != null -> m.path != null) cfg.models;
        message = ''services.beadle: a model naming a container needs the directory it lies in — there is nothing to hash otherwise (#89).'';
      }
      {
        assertion = lib.all (m: m.container != null && m.path != null) cfg.models;
        message = ''services.beadle: every model names the container it loads and the directory it lies in — byte validation is the trust floor (#147), and an id alone is a config the daemon refuses at boot.'';
      }
      {
        assertion = allModelsUnique;
        message = "services.beadle: model ids must be unique — one entry per id (the beadle refuses duplicates at boot).";
      }
      {
        assertion = lib.hasPrefix "/var/lib/" (toString cfg.stateDir) && stateName != "";
        message = ''services.beadle: stateDir must live under /var/lib — the unit creates it with systemd's StateDirectory, and that option only reaches inside /var/lib.'';
      }
      {
        assertion = lib.all
          (s: s != "" && s != "." && s != ".." && builtins.match "[a-zA-Z0-9._-]+" s != null)
          (lib.splitString "/" stateName);
        message = ''services.beadle: the stateDir's path under /var/lib may use only letters, digits, '.', '-' and '_' in each '/'-separated segment, with no empty, '.', or '..' segments — systemd parses StateDirectory as a whitespace-separated list (a space silently becomes two directories) and silently drops names it cannot normalize.'';
      }
    ];

    users.users.${cfg.user} = {
      isSystemUser = true;
      group = cfg.group;
      # Pinned so a host's user churn never strands stateDir
      # ownership on a shifted uid. 983 sits below the human range
      # beside the guildhall's 982; change both together.
      uid = 983;
      # The install script's --home-dir STATE_DIR (#72): any $HOME
      # lookup lands in the one writable place, not in an unwritable
      # NixOS default.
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
      # (node.json, beadle.sock). systemd owns it: StateDirectory
      # creates the dir owned by User=/Group= at mode 0750 before the
      # mount namespace builds, so a fresh host boots green (#113).
      # The old shape — ReadWritePaths naming the dir, plus a
      # root-prefixed ExecStartPre to seed it — crash-looped fresh
      # hosts at "step NAMESPACE": namespace setup precedes every
      # exec step, so the seeding never ran against a dir that did
      # not exist yet.
      serviceConfig = {
        StateDirectory = stateName;
        StateDirectoryMode = "0750";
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
        # deliberately absent: the engine the beadle meters needs
        # the GPU devices (/dev/nvidia*, /dev/dri, /dev/kfd), and
        # hiding them would hide the machine's whole reason to join.
        # The writable footprint is the state dir; everything else
        # is read-only — the beadle hashes a member-declared
        # container in place (#89) and writes nothing outside the
        # state dir.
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
