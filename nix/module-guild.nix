# The daemon NixOS module (issue #76, attach-only since #110):
# declarative install and configuration of the daemon — the node
# agent that dials the guildhall, meters the member's engine, and
# serves the member's idle GPU hours. The NixOS expression of the
# same outcome as the install script's unit (#72): an existing user
# of the operator's choosing (the module creates no account, #248),
# the hardened unit, serving from boot. No install script, no
# hand-edited unit.
#
# A minimal deployment:
#
#   services.guild = {
#     enable = true;
#     user = "alice";
#     identityFile = "/home/alice/.local/state/guild/node.json";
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
# The module renders the daemon's engine config from the options
# into a store file and seeds it into the state dir as engine.json
# at activation — nothing under /etc to hand-edit, and the unit's
# flag line is --hall, --config /dev/null, and --state only (#252:
# the state dir is the daemon's whole configuration; #395: the
# explicit hall keeps the unit off the member config file).
# Attach-only
# (#110): the daemon meters an engine the member runs; the module
# never spawns one, so there is no engine derivation in this module
# and no backend to choose. Every model names the container (#89)
# and the directory it lies in — hashed in place for the hash rung;
# keep such directories outside /home when you can (the unit hides
# that tree unless the state dir itself lives under it, #248). An id
# alone is refused at the eval (#147): the declared rung is not
# produced at launch.
#
# Identity works both ways (#20, #242). The default is the
# member-minted identity: `guild attach` (run by the member on this
# machine) mints the node identity through the member API and
# writes node.json (0600) — identityFile names that file's path,
# and the daemon hellos with it from its first dial. Attach also
# pins the trust root (#252): catalog.pub, fetched from the hall's
# public release route, pin-once. The module's catalogKeyFile seeds
# the same file at activation, seed-once, so a deployment that
# declares the key keeps its out-of-band pin without passing
# --catalog-key. The state dir is the file's directory: the module
# derives --state and the control socket's home from it, and
# enforces nothing about its mode (#248) — reading the file and the
# dir is the operator's arrangement.
#
# The paste path the module once carried (nodeId + tokenFile, the
# phase-0 tokens JSON) is retired (#250): one credential shape, the
# state dir's node.json, and `guild attach` is the one minting act.
# An older paste deployment converts its data once — the tokens
# JSON's entry becomes node.json in the state dir, 0600, owned by
# the service user.
#
# The guildhall module (#77) joins this one under the same flake;
# the two are independent — enabling one never requires the other.
{ config
, lib
, pkgs
, ...
}:

let
  cfg = config.services.guild;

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

  # The daemon's --hall flag takes the hall's base URL (#395) — the
  # same base every guild verb's --hall takes. The daemon derives
  # the /node websocket URL from it: http upgrades to ws, https to
  # wss, and a base with a path — a reverse-proxy prefix such as
  # https://host/guildhall — keeps the path, so the hall serves
  # /node under the prefix.

  # The state dir is identityFile's directory (#248): the operator
  # names the file, the module derives --state from its dirname
  # (the control socket is <dir>/guild.sock). optionalString keeps
  # the derivation lazy, so a config missing identityFile lands on
  # the module's own friendly assertion instead of a coercion
  # error.
  stateDir = lib.optionalString (cfg.identityFile != null)
    (lib.removeSuffix "/" (toString (builtins.dirOf cfg.identityFile)));

  # The daemon's whole configuration is the state dir (#252): the
  # flag line names the hall, the state dir, and a --config that
  # reads as empty (#395). The hall is explicit, so the member
  # config's hall road adds nothing — and /dev/null keeps a
  # malformed member file from failing the unit's boot. The
  # activation script below seeds the
  # dir's engine.json and catalog.pub. The module builds all of it
  # from the options above.
  args = lib.concatStringsSep " \\\n    " (
    [
      "--hall ${escapeExecArg cfg.guildhallUrl}"
      "--config /dev/null"
    ]
    ++ lib.optionals (cfg.identityFile != null) [
      "--state ${escapeExecArg stateDir}"
    ]
  );

  # The daemon refuses duplicate ids at boot; the module asserts
  # them here, so a broken config fails the switch, not the first
  # dial.
  allModelsUnique =
    let ids = map (m: m.id) cfg.models;
    in lib.length ids == lib.length (lib.unique ids);

  # The engine config, rendered from the options into the store —
  # the file the activation script seeds into the state dir as
  # engine.json, the place the daemon's default --engine resolves
  # (#252). Attach mode is the shape (#110): the engine's URL, the
  # identity label, and the model map — every model with its
  # container declaration (#89, mandatory since #147) and the
  # serving facts it claims (#147, optional: an absent word claims
  # nothing, and the entry's word governs).
  engineConfig = pkgs.writeText "guild-engine.json" (builtins.toJSON ({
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
  options.services.guild = {
    enable = lib.mkEnableOption "the daemon — inferguild's node agent: it dials the guildhall, meters the member's engine, and serves idle GPU hours to the guild";

    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ./guild.nix { };
      defaultText = lib.literalExpression "pkgs.callPackage ./guild.nix { }";
      description = ''
        The daemon package to run. Override with the flake's own
        output to get the git-stamped build:
        `inputs.inferguild.packages.''${pkgs.system}.guild`.
      '';
    };

    guildhallUrl = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The guildhall's base URL (`http://` or `https://` — the same
        base every guild verb's --hall takes). The daemon derives
        the `/node` websocket URL from it: http upgrades to ws,
        https to wss. A reverse-proxy path prefix survives. Required
        when the service is enabled.
      '';
    };

    identityFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The path to the node identity file (node.json, 0600) that
        `guild attach` wrote — the module's state anchor. The
        daemon's --state derives from the file's directory, whose
        guild.sock is the control socket. Required. The operator owns the arrangement (#248): ensure
        the service user can read the file (0600 means it must own
        it) and write the directory (catalog.json, guild.sock, and
        the seeded engine.json and catalog.pub land there). The
        file may live anywhere and may be moved
        after attach. Not a store path: node.json is mutable 0600
        state, never store content.
      '';
    };

    user = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The existing user the daemon runs as — your own account, or
        an account you created for it. Required; the module creates
        no account (#248). The unit does not change any file's
        owner: `guild attach` as this user (or a chown) is what
        makes node.json readable.
      '';
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "users";
      description = "The group the daemon runs as (the service user's primary group; the default is the conventional human-accounts group).";
    };

    catalogKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The guild catalog key's public half (PKCS#8/PKIX PEM) — the
        key the daemon pins to verify every catalog and challenge
        before a model may advertise or serve (#43, §4). The module
        seeds it into the state dir at activation as catalog.pub,
        0644 (public data), seed-once (#195's pattern): a pin that
        already stands — an earlier seed, or the trust root
        `guild attach` pinned from the hall's release route (#252)
        — is never overwritten; remove the file to re-seed. The
        unit passes no `--catalog-key`: the daemon's default
        resolves to the state dir's own copy. The founder
        distributes the key out-of-band (agenix, a store path, a
        provisioned file). Required when the service is enabled —
        the eval's assertion forces it, and the daemon refuses to
        boot on a state dir without a pin.
      '';
    };

    engineUrl = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The member engine's base URL (http:// or https://) — the
        OpenAI-compatible server the daemon meters (llama-server,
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
        0.8.5"). The label is printable ASCII. The daemon refuses
        a config whose identity is not. The family is the label's
        first field; the version is only a fallback, the
        advertisement prefers the engine's own answer to
        /version. A one-word label keeps the wire's version empty.
      '';
    };

    parallel = lib.mkOption {
      type = lib.types.int;
      default = 1;
      description = ''
        The engine-level concurrency (#82): the slots_free every
        model advertises when the engine speaks no /slots. The
        module writes the field into the engine config. The daemon
        reads zero as its own default of two (#526) and refuses a
        negative. One, never zero: the cautious floor when the
        engine's concurrency is unknown. Size it to the engine's
        running concurrency, not its request-queue acceptance
        (#382): Radiance and vLLM call the running number
        max-num-seqs, llama-server --parallel. The daemon gates
        jobs on the same number (#381): work beyond it is turned
        away, and the hall routes it elsewhere when it can.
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
              daemon hashes the signed set in place, and the ad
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
              container. Keep it outside /home when you can: the
              unit hides that tree unless the state dir itself
              lives under it (#248). Readable is enough — nothing
              here is ever written.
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
        empty list is the fresh install's shape: the node
        advertises nothing until models are configured.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = cfg.guildhallUrl != null;
        message = "services.guild: guildhallUrl is required — the daemon has nowhere to dial without it.";
      }
      {
        assertion = cfg.guildhallUrl == null || lib.hasPrefix "http://" cfg.guildhallUrl || lib.hasPrefix "https://" cfg.guildhallUrl;
        message = ''services.guild: guildhallUrl must be http(s) ("https://guild.example.com") — the daemon derives the /node websocket URL from it.'';
      }
      {
        assertion = cfg.catalogKeyFile != null;
        message = ''services.guild: catalogKeyFile is required — without the pinned guild key nothing verifies, and the daemon refuses to boot (#43).'';
      }
      {
        assertion = cfg.engineUrl != null || lib.all (m: m.url != null) cfg.models;
        message = ''services.guild: engineUrl is required unless every model names its own url — the map (#81) needs one or the other.'';
      }
      {
        assertion = lib.all (m: m.container != null -> m.path != null) cfg.models;
        message = ''services.guild: a model naming a container needs the directory it lies in — there is nothing to hash otherwise (#89).'';
      }
      {
        assertion = lib.all (m: m.container != null && m.path != null) cfg.models;
        message = ''services.guild: every model names the container it loads and the directory it lies in — byte validation is the trust floor (#147), and an id alone is a config the daemon refuses at boot.'';
      }
      {
        assertion = allModelsUnique;
        message = "services.guild: model ids must be unique — one entry per id (the daemon refuses duplicates at boot).";
      }
      {
        assertion = cfg.identityFile != null;
        message = ''services.guild: identityFile is required — the path to the node.json `guild attach` wrote; --state and the control socket derive from its directory (#248).'';
      }
      {
        assertion = cfg.identityFile == null || !lib.hasPrefix "/nix/store/" (toString cfg.identityFile);
        message = ''services.guild: identityFile must be a real path on the machine, not a store path — node.json is mutable 0600 state.'';
      }
      {
        assertion = cfg.user != null;
        message = ''services.guild: user is required — the existing account the daemon runs as; the module creates no account (#248).'';
      }
      {
        assertion = cfg.identityFile == null || (stateDir != "/" && stateDir != "");
        message = ''services.guild: identityFile's directory cannot be the filesystem root — the unit's writable hole would be the whole disk (#248). Nest the file one level deeper.'';
      }
      {
        assertion = cfg.identityFile == null || lib.all
          (s: s != "" && s != "." && s != "..")
          (lib.tail (lib.splitString "/" stateDir));
        message = ''services.guild: identityFile's directory must be a normalized path — no empty, '.', or '..' segments. ReadWritePaths demands a real directory: a dotted path fails the unit at NAMESPACE, not here at the eval.'';
      }
      {
        assertion = cfg.identityFile == null || (stateDir != "/home" && stateDir != "/root");
        message = ''services.guild: identityFile must nest inside /home or /root, not sit directly in it — the unit hides those trees (ProtectHome), so a state dir at the top of one is unreachable to the daemon.'';
      }
    ];

    # No account is minted (#248): the daemon runs as an existing
    # user of the operator's choosing, and reading node.json (0600)
    # is that user's own arrangement — attach as them, or chown.

    # A missing state dir is created at activation, owned by the
    # service user, mode 0755: the hardened unit cannot create it
    # itself (the namespace is read-only), and a crash loop is not a
    # first-run experience. The existence guard is the whole
    # creation-only contract — install -d alone would re-mode an
    # existing dir. An existing dir is left exactly as the operator
    # kept it; no mode, no owner is ever enforced (#248).
    #
    # The state dir is the daemon's whole configuration (#252), so
    # the activation script seeds it: engine.json is the module's
    # rendered config, refreshed on every activation — the options
    # are the source of truth — and catalog.pub is seeded from
    # catalogKeyFile once, pin-once: a standing pin (an earlier
    # seed, or `guild attach`'s own trust-on-first-fetch pin) is
    # never overwritten. Both land 0644 (public data), owned by the
    # service user; node.json stays the service user's own 0600
    # attach product.
    system.activationScripts.guildStateDir =
      lib.optionalString (cfg.identityFile != null)
        (lib.stringAfter [ "users" ] ''
          if [ ! -d "${stateDir}" ]; then
            ${pkgs.coreutils}/bin/install -d -o ${cfg.user} -g ${cfg.group} -m 0755 "${stateDir}"
          fi
          ${pkgs.coreutils}/bin/install -m 0644 -o ${cfg.user} -g ${cfg.group} ${engineConfig} "${stateDir}/engine.json"
          if [ ! -e "${stateDir}/catalog.pub" ]; then
            ${pkgs.coreutils}/bin/install -m 0644 -o ${cfg.user} -g ${cfg.group} ${lib.escapeShellArg (toString cfg.catalogKeyFile)} "${stateDir}/catalog.pub"
          fi
        '');

    systemd.services.guild = {
      description = "inferguild daemon — the guild node agent";
      wantedBy = [ "multi-user.target" ];
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];

      # The state dir is the operator's (#248): no StateDirectory,
      # no mode enforcement — the unit only opens the namespace's
      # writable hole for it. The activation script below creates a
      # missing dir (the hardened namespace cannot: ProtectSystem
      # leaves the tree read-only inside it, so the daemon's own
      # mkdir would EROFS), and the '-' prefix keeps a dir that
      # vanishes between switch and boot from failing at NAMESPACE.
      serviceConfig = {
        ReadWritePaths = lib.optionals (cfg.identityFile != null)
          [ "-${stateDir}" ];
        Type = "simple";
        ExecStart = "${cfg.package}/bin/guild serve \\\n    ${args}";
        User = cfg.user;
        Group = cfg.group;
        # The install script's #72 unit: a dial-out agent comes
        # back from anything short of a config refusal.
        Restart = "always";
        RestartSec = 5;
        UMask = "0077";

        # The #72 unit's hardening, carried over. PrivateDevices is
        # deliberately absent: the engine the daemon meters needs
        # the GPU devices (/dev/nvidia*, /dev/dri, /dev/kfd), and
        # hiding them would hide the machine's whole reason to join.
        # The writable footprint is the state dir; everything else
        # is read-only — the daemon hashes a member-declared
        # container in place (#89) and writes nothing outside the
        # state dir.
        NoNewPrivileges = true;
        ProtectSystem = "strict";
        # Home-hiding follows the state dir (#248): a dir under
        # /home (or /root) needs its tree visible, so the hardening
        # gives way there; anywhere else the tree stays hidden.
        # Model directories under a hidden tree fail at hash time —
        # keep them as visible as the state dir is.
        ProtectHome = !(lib.hasPrefix "/home/" stateDir
          || lib.hasPrefix "/root/" stateDir);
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

    # The operator's CLI on PATH — `guild pause --state <stateDir>`,
    # `guild resume`, and `guild status`. The state dir's mode is the
    # operator's (#248): keep it traversable and `guild catalog`
    # reads the 0644 catalog as any local user (#184, advisory);
    # keep it private and the node is theirs alone. Either way the
    # secrets hold: node.json is 0600 at the file level, and the
    # daemon chmods the control socket to 0600, so pause and status
    # connect as the service user (or root) only.
    environment.systemPackages = [ cfg.package ];
  };
}
