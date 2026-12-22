# The guildhall NixOS module (issue #77): declarative install and
# configuration of the guildhall — the OpenAI-compatible surface, the
# mutual-credit ledger, the release channel (#53, #54, #56), and the
# assurance ladder's guildhall half (#84, #90).
#
# A minimal deployment:
#
#   services.guildhall = {
#     enable = true;
#     listenAddress = "0.0.0.0:443";
#     openFirewall = true;
#     tlsCertFile = "/etc/guildhall/fullchain.pem";
#     tlsKeyFile = "/etc/guildhall/key.pem";
#     catalogFile = "/etc/guildhall/catalog.json";
#     catalogKeyFile = "/etc/guildhall/catalog-key.pem";
#     releaseDir = "/srv/inferguild-release";
#   };
#
# Secret files (member keys, serving tokens, the catalog key) are
# paths the operator provisions — owned by the service user, mode
# 0600. Files from a secret manager (sops-nix, agenix) work for
# those: the server only reads them. The challenge probe file
# (challenges.file, #90) is a third one. The server reads it once at
# boot and holds it in memory, never writing back. A secret manager
# can render it the same way. The tokens store is different:
# link.granted mints into it at runtime, so it is state, not a
# provisioned secret — it stays inside the state dir. The founder
# mints member keys (the trust root's unilateral mint,
# `guildhall key issue`); members mint their own serving tokens
# through the hall's member API (`guild token issue`); the founder
# revokes by name:
#
#   guildhall key issue --member alice --keys /var/lib/guildhall/member-keys.json
#   guild token revoke alice laptop-openai \
#     --hall https://guildhall.example.org
#   (the founder key reaches the verb through $GUILD_KEY, piped
#   stdin, or the terminal prompt — never argv, the same rule the
#   member verbs hold)
#
# The daemon module (#76) joins this one under the same flake; the
# two are independent — enabling one never requires the other.
{ config
, lib
, pkgs
, ...
}:

let
  cfg = config.services.guildhall;


  # The listen port, for the openFirewall option. The last
  # colon-separated segment of the address: "0.0.0.0:443", ":443",
  # and "[::1]:443" all resolve to 443.
  port = lib.toInt (lib.last (lib.splitString ":" cfg.listenAddress));

  # systemd's StateDirectory names paths relative to /var/lib; the
  # assertions below pin dataDir to that tree, so the name is the
  # remainder of the path. Nested names ("a/b") are legal.
  stateName = lib.removeSuffix "/"
    (lib.removePrefix "/var/lib/" (toString cfg.dataDir));

  # The backup dir lives inside the state dir by default; an
  # override outside it joins StateDirectory as its own name —
  # ProtectSystem=strict leaves everything else read-only, and the
  # only writable paths the unit can name are dirs systemd creates
  # itself, which reach inside /var/lib alone (#124).
  backupDir = toString cfg.backup.dir;
  backupInsideState = lib.hasPrefix (toString cfg.dataDir + "/") backupDir && !lib.hasInfix "/.." backupDir;
  backupName = lib.removeSuffix "/"
    (lib.removePrefix "/var/lib/" backupDir);

  # StateDirectory's names: the state dir, plus an override backup
  # dir outside it. The default backup dir (and any override inside
  # the state dir) needs no name of its own — the state dir is
  # writable, and the server creates the dir itself.
  stateDirs =
    [ stateName ]
    ++ lib.optional (!backupInsideState && cfg.backup.enable) backupName;

  # The member-keys and serving-token stores the module seeds when
  # they are the default ones inside the state dir (the guildhall
  # refuses to boot without either when auth is on). An operator-set
  # path is the operator's file — the module never writes there.
  memberKeysDefault = toString (cfg.dataDir + "/member-keys.json");
  memberKeysSeeded = cfg.memberKeysFile == null || toString cfg.memberKeysFile == memberKeysDefault;
  apiTokensDefault = toString (cfg.dataDir + "/api-tokens.json");
  apiTokensSeeded = cfg.apiTokensFile == null || toString cfg.apiTokensFile == apiTokensDefault;
  tokensDefault = toString (cfg.dataDir + "/tokens.json");
  tokensSeeded = toString cfg.tokensFile == tokensDefault;

  # The hall's configuration is its config file (#193): the module
  # renders the options into one YAML document, and ExecStart shrinks
  # to the binary plus --config <path>. The keys are the flag names,
  # so the file's vocabulary is the command line's. The document
  # carries paths, never secret material (#53, #133): the token
  # stores, member keys, and serving tokens keep their own 0600 files
  # and the seeding below owns them.
  memberKeysPath =
    if cfg.memberKeysFile != null then toString cfg.memberKeysFile else toString (cfg.dataDir + "/member-keys.json");
  apiTokensPath =
    if cfg.apiTokensFile != null then toString cfg.apiTokensFile else toString (cfg.dataDir + "/api-tokens.json");

  configAttrs =
    {
      addr = cfg.listenAddress;
      ledger = toString cfg.dataDir + "/ledger.db";
      tokens = toString cfg.tokensFile;
      "assurance-floor" = cfg.assuranceFloor;
      rate = cfg.rate;
      floor = cfg.floor;
      "max-tokens" = cfg.maxTokens;
      "max-tok-s" = cfg.maxTokS;
    }
    // lib.optionalAttrs (cfg.memberKeysFile != null || cfg.auth) {
      "member-keys" = memberKeysPath;
    }
    // lib.optionalAttrs (cfg.apiTokensFile != null || cfg.auth) {
      "api-tokens" = apiTokensPath;
    }
    // lib.optionalAttrs (!cfg.auth) { auth = false; }
    // lib.optionalAttrs (cfg.tlsCertFile != null) {
      "tls-cert" = toString cfg.tlsCertFile;
      "tls-key" = toString cfg.tlsKeyFile;
    }
    // lib.optionalAttrs (cfg.catalogFile != null) {
      catalog = toString cfg.catalogFile;
    }
    // lib.optionalAttrs (cfg.catalogKeyFile != null) {
      "catalog-key" = toString cfg.catalogKeyFile;
    }
    // lib.optionalAttrs (cfg.releaseDir != null) {
      "release-dir" = toString cfg.releaseDir;
    }
    // lib.optionalAttrs (cfg.linkBase != null) { "link-base" = cfg.linkBase; }
    // lib.optionalAttrs (cfg.founder != null) { founder = cfg.founder; }
    // lib.optionalAttrs (cfg.smtpAddress != null) { "smtp-addr" = cfg.smtpAddress; }
    // lib.optionalAttrs (cfg.smtpFrom != null) { "smtp-from" = cfg.smtpFrom; }
    // lib.optionalAttrs (cfg.notifyEmail != null) { "notify-email" = cfg.notifyEmail; }
    // lib.optionalAttrs (cfg.notifyFrom != null) { "notify-from" = cfg.notifyFrom; }
    // lib.optionalAttrs cfg.backup.enable {
      "backup-dir" = backupDir;
      "backup-interval" = cfg.backup.interval;
      "backup-keep" = cfg.backup.keep;
    }
    // lib.optionalAttrs cfg.challenges.enable {
      challenges = toString cfg.challenges.file;
      "challenge-interval" = cfg.challenges.interval;
      "challenge-rotate" = cfg.challenges.rotate;
    };

  # YAML scalar rendering for the document below. Every value in
  # configAttrs is a scalar (a path, an address, an integer, a
  # duration, a bool). A bool is rendered from its type, not from a
  # bare toString, so `auth: false` is the literal false whatever
  # toString would do with it. A scalar goes out bare when it starts
  # with a letter or a slash, carries no characters YAML treats
  # specially, and cannot be mistaken for another type; everything
  # else goes out single-quoted, where the only escape is a doubled
  # quote.
  yamlScalar =
    v:
    let
      s =
        if builtins.isBool v
        then (if v then "true" else "false")
        else if builtins.isString v then v
        else toString v;
      plain = builtins.match "[a-zA-Z/][a-zA-Z0-9 ._/@+=.-]*" s != null;
      typed = builtins.match "true|false|null|yes|no|on|off|~" s != null;
      padded = lib.hasPrefix " " s || lib.hasSuffix " " s;
    in
    if s == "" then "''"
    else if plain && ! typed && ! padded then s
    else "'" + lib.replaceStrings [ "'" ] [ "''" ] s + "'";

  # The config document the daemon reads with --config (#193): one
  # flat mapping, keys sorted, laid out the way an operator writes the
  # file by hand. It is rendered directly rather than through
  # pkgs.formats.yaml because every value is already a scalar — the
  # JSON-then-remarshal round trip buys nothing for a flat document.
  # The store serves it world-readable (0444): it carries paths, no
  # secrets, so the mode the issue allows (0644) is more than enough.
  configFile = pkgs.writeText "guildhall.yaml"
    (lib.concatStringsSep "\n"
      (map (name: "${name}: ${yamlScalar configAttrs.${name}}")
        (lib.sort (a: b: a < b) (lib.attrNames configAttrs)))
    + "\n");
in
{
  options.services.guildhall = {
    enable = lib.mkEnableOption "the guildhall — inferguild's OpenAI-compatible surface, ledger, and release channel";

    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ./guildhall.nix { };
      defaultText = lib.literalExpression "pkgs.callPackage ./guildhall.nix { }";
      description = ''
        The guildhall package to run. Override with the flake's own
        output to get the git-stamped build:
        `inputs.inferguild.packages.''${pkgs.system}.guildhall`.
      '';
    };

    dataDir = lib.mkOption {
      type = lib.types.path;
      default = "/var/lib/guildhall";
      description = ''
        The guildhall's state directory: the ledger store, the default
        member-keys and tokens stores, and the default backup dir.
        systemd creates it before the unit starts (StateDirectory)
        and owns it to the service user at mode 0750, or 2770 under
        operatorUsers. Must live under /var/lib.
      '';
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "guildhall";
      description = "The unprivileged system user the guildhall runs as.";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "guildhall";
      description = "The group of the service user.";
    };

    listenAddress = lib.mkOption {
      type = lib.types.str;
      default = "127.0.0.1:8093";
      description = ''
        The listen address (`host:port`). The default is the hall's
        dedicated default port (#194): 8093, which no framework
        claims and the CLI's zero-flag connect defaults use. This is
        a copy of internal/halladdr's Port constant, which Nix cannot
        read; nix/check-module.nix pins the two literals together.
        Behind a fronting TLS proxy, loopback on a plain port is the
        shape; a direct TLS listener needs the cert and key pair
        below.
      '';
    };

    openFirewall = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Open the listen port in the firewall. Only useful with a publicly bound listenAddress.";
    };

    auth = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Serving-token auth on the OpenAI surface (#133). The dev
        loop's `--auth=false` — a guildhall that answers
        unauthenticated requests — has no place in a NixOS service;
        set this false only for throwaway test instances.
      '';
    };

    tokensFile = lib.mkOption {
      type = lib.types.path;
      default = cfg.dataDir + "/tokens.json";
      defaultText = lib.literalExpression "''${config.services.guildhall.dataDir}/tokens.json";
      description = ''
        The node-token store the device flow mints into (PROTOCOL
        §2). This is state, not a provisioned secret: the server
        mints into it at runtime (link.granted), so it must stay
        inside dataDir (asserted) — a secret-manager-rendered file
        can never work here. The default store is seeded empty by
        the module.
      '';
    };

    memberKeysFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = cfg.dataDir + "/member-keys.json";
      defaultText = lib.literalExpression "''${config.services.guildhall.dataDir}/member-keys.json";
      description = ''
        The member-keys store — key hashes only, never the keys.
        The member key is the account root: it drives the member
        API (links, address, tokens, the tab — #157, #158). It never
        authenticates `/v1` (#133). The default store inside
        dataDir is seeded empty by the module; mint keys into it
        with `guildhall key issue`. An operator-set path must exist
        before boot. Set to `null` together with `auth = false` for
        a guildhall with no member keys at all.
      '';
    };

    apiTokensFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = cfg.dataDir + "/api-tokens.json";
      defaultText = lib.literalExpression "''${config.services.guildhall.dataDir}/api-tokens.json";
      description = ''
        The serving-tokens store (#133) — token hashes only, never
        the tokens. One labeled token per app; the OpenAI surface
        authenticates it and refuses the member key. The default
        store inside dataDir is seeded empty by the module; members
        mint tokens into it with `guild token issue` (the member
        key through the hall's member API), and the founder revokes
        by name with `guild token revoke <member> <label>` — the
        founder's member key through the same API (#191). An
        operator-set path must exist before boot. Set to `null`
        together with `auth = false` for a guildhall with no
        serving tokens.
      '';
    };

    operatorUsers = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = ''
        Accounts allowed to run the guildhall CLI against the state
        dir without sudo (#174): they join the service group, the
        state dir becomes 2770 for it, and the default stores inside
        become 0660 with their lock siblings 0666. The CLI preserves
        a store's mode across its atomic rewrites, so the daemon and
        the operators share the stores. Empty: today's behavior.
        Two boundaries to know: membership carries raw write on the
        whole state dir (a member can delete the ledger), and the
        ledger-backed verbs (member list, member elevate) still
        need root — the ledger is never group-normalized. A
        backup.dir override outside the state dir joins
        StateDirectory and inherits the same shared mode.
        Founder-adjacent power: members mint and revoke credentials
        for any member. Grant to admins only.
      '';
    };

    tlsCertFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "The TLS certificate chain (PEM). Set both this and tlsKeyFile for a direct https/wss listener; an ACME fronting proxy is the other road (#53).";
    };

    tlsKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "The TLS private key (PEM). Must be set together with tlsCertFile.";
    };

    catalogFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The founder-curated catalog (JSON, PROTOCOL §4) — the Book of
        Rates the guildhall signs and publishes as catalog.update.
        Requires catalogKeyFile. The deployed catalog lives in
        deploy/catalog.json.
      '';
    };

    catalogKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The guild's ed25519 signing key (PKCS#8 PEM, 0600) — signs
        the catalog (#42). Mint one with `guildhall catalog keygen`.
        The release set carries checksums only (#168, #170); the key
        signs nothing there. Valid without a catalogFile; with
        neither set, the flag is inert.
      '';
    };

    releaseDir = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The staged release dir (#54, #168): guild bundles per
        platform, the version stamp, the checksum index, the pinned
        public key. Serves /guild.sh and /release/&#60;file&#62;.
        A Nix store path works because the channel is read-only.
        The flake's `releaseSet` output is the no-staging shape:
        the set builds from the same pin as the daemon, and a lock
        bump moves both together.
      '';
    };

    founder = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The member name acting with the founder's prerogative (#117):
        their invitation drafts self-execute, their invitations need
        no cosign, and the invite list reads the whole attestation
        chain. Default null: the flag is not passed and the hall runs
        with no founder. Mint the founder's member key with the
        packaged CLI (`guildhall key issue --member <name>`) — the
        module never holds keys.
      '';
    };

    linkBase = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The base URL link approvals carry (`link.pending`). Default:
        the guildhall's own (`http://&#60;addr&#62;`). Set it to the
        public https URL members can reach.
      '';
    };

    smtpAddress = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        host:port of the SMTP relay the hall's mail sends through
        (#117, #121). Default null: the flag is not passed. Invite
        mail stays off (the mint waits for hand-delivery). Founder
        notices fall back to the loopback relay 127.0.0.1:25, the
        hall's own MTA in the deployed shape.
      '';
    };

    smtpFrom = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The address the invite mail is sent From (#117). Default
        null: the flag is not passed, and invite mail stays off even
        with a relay — every mint logs hand-delivery. Requires
        smtpAddress.
      '';
    };

    notifyEmail = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The founder's inbox (#121): every queued catalog proposal
        emails it one notice. Default null: the doorbell is off.
        Nothing sends and nothing logs at boot.
      '';
    };

    notifyFrom = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The From: address the founder mail carries. Default null:
        mail sends From the founder's inbox itself.
      '';
    };

    rate = lib.mkOption {
      type = lib.types.int;
      default = 1;
      description = "Groats per 1,000 tokens — the default rate for models without a catalog entry (0: the guild is free).";
    };

    floor = lib.mkOption {
      type = lib.types.int;
      default = -100;
      description = "The spend-into-debt floor for members without a floors row (#34). Zero or negative.";
    };

    maxTokens = lib.mkOption {
      type = lib.types.int;
      default = 2048;
      description = "The worst-case token count a request without max_tokens is priced at in the floor check.";
    };

    maxTokS = lib.mkOption {
      type = lib.types.float;
      default = 1.0e6;
      description = "The throughput-plausibility ceiling for models without a catalog entry (#36); a model with a manifest entry is banded by its tier instead.";
    };

    assuranceFloor = lib.mkOption {
      type = lib.types.enum [
        "declared"
        "challenge-verified"
        "hash-verified"
      ];
      default = "declared";
      description = ''
        The moot's dispatch floor (#84): the assurance rung an
        advertised model must meet before the relay sends it a job.
        `declared` routes every rung the ads carry. Raise it to
        `hash-verified` for the old verify-before-load posture. A
        requester may tighten the floor per request
        (X-Guild-Assurance-Min), never loosen it.
      '';
    };

    backup = {
      enable = lib.mkEnableOption "nightly ledger snapshots (the guildhall's own VACUUM INTO — a consistent copy under live writes, #56)" // {
        default = true;
      };

      dir = lib.mkOption {
        type = lib.types.path;
        default = cfg.dataDir + "/backups";
        defaultText = lib.literalExpression "''${config.services.guildhall.dataDir}/backups";
        description = ''
          The snapshot directory. The guildhall snapshots itself — no
          separate timer, one less moving part. The default lives in
          dataDir, where the server creates it (mode 0700); an
          override outside dataDir is created by the unit
          (StateDirectory, mode 0750, or 2770 under operatorUsers) and must live under /var/lib.
        '';
      };

      interval = lib.mkOption {
        type = lib.types.str;
        default = "24h";
        description = "Time between snapshots (a Go duration). The floor is one minute.";
      };

      keep = lib.mkOption {
        type = lib.types.int;
        default = 14;
        description = "Snapshots kept; older ones are pruned after each snapshot. The newest always survives.";
      };
    };

    challenges = {
      enable = lib.mkEnableOption "the challenge scheduler (#90, PROTOCOL §9): signed rotating probe sets dispatched to nodes, verdicts minting the challenge-verified rung";

      file = lib.mkOption {
        type = lib.types.nullOr lib.types.path;
        default = null;
        description = ''
          The founder-curated probe pool (JSON, PROTOCOL §9): per
          model, the variants the signed sets cycle through.
          Operator-provisioned and read-only. The store holds the
          file in memory and writes nothing back. Requires
          catalogKeyFile.
        '';
      };

      interval = lib.mkOption {
        type = lib.types.str;
        default = "1h";
        description = "Spot-check cadence (a Go duration): how long one challenge answer keeps a node+model fresh, and the scheduler's tick.";
      };

      rotate = lib.mkOption {
        type = lib.types.str;
        default = "24h";
        description = "How often the live challenge set id rotates (a Go duration). A fresh id lapses every verdict earned under the old one.";
      };
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = (cfg.tlsCertFile != null) == (cfg.tlsKeyFile != null);
        message = "services.guildhall: tlsCertFile and tlsKeyFile name the pair — set both or neither.";
      }
      {
        assertion = cfg.catalogFile != null -> cfg.catalogKeyFile != null;
        message = "services.guildhall: catalogFile requires catalogKeyFile — the founder curates the file, the key signs it.";
      }
      {
        assertion = cfg.challenges.enable -> cfg.catalogKeyFile != null;
        message = "services.guildhall: challenges.enable requires catalogKeyFile — the same guild key that signs the catalog signs every challenge set.";
      }
      {
        assertion = cfg.challenges.enable -> cfg.challenges.file != null;
        message = "services.guildhall: challenges.enable requires challenges.file — the founder-curated probe pool the signed sets are built from.";
      }
      {
        assertion = cfg.notifyFrom != null -> cfg.notifyEmail != null;
        message = "services.guildhall: notifyFrom requires notifyEmail — founder mail names no recipient without an inbox; set notifyEmail or drop notifyFrom.";
      }
      {
        assertion = cfg.smtpFrom != null -> cfg.smtpAddress != null;
        message = "services.guildhall: smtpFrom requires smtpAddress — invite mail names a sender but no relay; set smtpAddress or drop smtpFrom.";
      }
      {
        assertion = lib.hasPrefix (toString cfg.dataDir + "/") (toString cfg.tokensFile) && !lib.hasInfix "/.." (toString cfg.tokensFile);
        message = ''
          services.guildhall: tokensFile must live inside dataDir (${toString cfg.dataDir}) — it is state, not a provisioned secret: link.granted mints into it at runtime, and ProtectSystem=strict leaves everything outside the state dir read-only.
        '';
      }
      {
        assertion = lib.hasPrefix "/var/lib/" (toString cfg.dataDir) && stateName != "";
        message = ''services.guildhall: dataDir must live under /var/lib and name a directory inside it — the unit creates it with systemd's StateDirectory, and that option only reaches inside /var/lib (#124).'';
      }
      {
        assertion = lib.hasPrefix "/var/lib/" (toString cfg.dataDir) && stateName != "" -> lib.all
          (s: s != "" && s != "." && s != ".." && builtins.match "[a-zA-Z0-9._-]+" s != null)
          (lib.splitString "/" stateName);
        message = ''services.guildhall: the dataDir's path under /var/lib may use only letters, digits, '.', '-' and '_' in each '/'-separated segment, with no empty, '.', or '..' segments — systemd parses StateDirectory as a whitespace-separated list (a space silently becomes two directories) and silently drops names it cannot normalize.'';
      }
      {
        assertion = cfg.backup.enable -> (backupInsideState || (lib.hasPrefix "/var/lib/" backupDir && backupName != ""));
        message = ''services.guildhall: backup.dir must live inside dataDir or under /var/lib — ProtectSystem=strict leaves everything else read-only, and the only dirs the unit can make writable are the ones systemd's StateDirectory creates before the mount namespace builds (#124).'';
      }
      {
        assertion = cfg.backup.enable -> backupInsideState || !lib.hasPrefix "/var/lib/" backupDir || backupName == "" || lib.all
          (s: s != "" && s != "." && s != ".." && builtins.match "[a-zA-Z0-9._-]+" s != null)
          (lib.splitString "/" backupName);
        message = ''services.guildhall: a backup.dir under /var/lib but outside dataDir may use only letters, digits, '.', '-' and '_' in each '/'-separated segment, with no empty, '.', or '..' segments — systemd parses StateDirectory as a whitespace-separated list (a space silently becomes two directories) and silently drops names it cannot normalize.'';
      }
      {
        assertion = cfg.rate >= 0;
        message = "services.guildhall: rate must not be negative — the guildhall refuses to boot.";
      }
      {
        assertion = cfg.floor <= 0;
        message = "services.guildhall: floor must be zero or negative (spend-into-debt) — the guildhall refuses to boot.";
      }
      {
        assertion = cfg.maxTokens > 0;
        message = "services.guildhall: maxTokens must be positive — the guildhall refuses to boot.";
      }
      {
        assertion = cfg.maxTokS >= 0;
        message = "services.guildhall: maxTokS must not be negative (0: unjudged) — the guildhall refuses to boot.";
      }
      {
        assertion = cfg.backup.enable -> cfg.backup.keep >= 1;
        message = "services.guildhall: backup.keep must be at least one — retention never deletes the only copy.";
      }
      {
        assertion = cfg.backup.enable -> builtins.match "([[:digit:]]+(\\.[[:digit:]]+)?(ns|us|ms|s|m|h))+" cfg.backup.interval != null;
        message = ''services.guildhall: backup.interval must be a Go duration with units ("24h", "1.5h", "30m") — a unit-less or unparseable string exits 2 at boot, and so does any value under the server's one-minute floor.'';
      }
      {
        assertion =
          cfg.challenges.enable
          -> builtins.match "([[:digit:]]+(\\.[[:digit:]]+)?(ns|us|ms|s|m|h))+" cfg.challenges.interval != null
          && builtins.match "(0+(\\.0*)?(ns|us|ms|s|m|h))+" cfg.challenges.interval == null;
        message = ''services.guildhall: challenges.interval must be a positive Go duration with units ("1h", "30m") — a unit-less or unparseable string exits 2 at boot, and so does zero.'';
      }
      {
        assertion =
          cfg.challenges.enable
          -> builtins.match "([[:digit:]]+(\\.[[:digit:]]+)?(ns|us|ms|s|m|h))+" cfg.challenges.rotate != null
          && builtins.match "(0+(\\.0*)?(ns|us|ms|s|m|h))+" cfg.challenges.rotate == null;
        message = ''services.guildhall: challenges.rotate must be a positive Go duration with units ("24h", "12h") — a unit-less or unparseable string exits 2 at boot, and so does zero.'';
      }
    ];

    users.users.${cfg.user} = {
      isSystemUser = true;
      group = cfg.group;
      # Pinned so a host's user churn never strands dataDir ownership
      # on a shifted uid. 982 sits below the human range; change both
      # together.
      uid = 982;
      description = "inferguild guildhall service user";
    };
    users.groups = {
      ${cfg.group} = {
        gid = 982;
        # The operator accounts (#174) join the service group, whose
        # state-dir access the 2770 mode grants. members adds the
        # accounts without owning their user definitions.
        members = cfg.operatorUsers;
      };
    };

    networking.firewall.allowedTCPPorts = lib.mkIf cfg.openFirewall [ port ];

    systemd.services.guildhall = {
      description = "inferguild guildhall — the OpenAI surface, the ledger, the release channel";
      wantedBy = [ "multi-user.target" ];
      after = [ "network.target" ];

      # The three stores the guildhall expects but never creates:
      # the empty member-keys store (auth is on by default and boot
      # refuses without it — mint the first key into it with
      # `guildhall key issue`), the empty serving-tokens store (boot
      # refuses without it too — members mint into it with
      # `guild token issue`, #133, and the founder revokes by name),
      # and the empty tokens store
      # (boot refuses without it too, and link.granted mints into
      # it, so the service user owns all three). Only the default
      # stores inside the state dir are seeded; operator-set
      # member-key and api-tokens paths are the operator's files. The state dir itself is systemd's:
      # StateDirectory creates it owned by User=/Group= at mode 0750
      # before the mount namespace builds, so a fresh host boots
      # green (#124); with operatorUsers the mode renders 2770 instead
      # of 0750. The old shape — ReadWritePaths naming the dir,
      # plus a root-prefixed ExecStartPre to seed it — crash-looped
      # fresh hosts at "step NAMESPACE": namespace setup precedes
      # every exec step, so the seeding never ran against a dir that
      # did not exist yet. The store seeding keeps its root prefix:
      # it repairs a store a stray root run or a restored backup
      # left root-owned, which the service user could not.

      serviceConfig = {
        StateDirectory = lib.unique stateDirs;
        # 2770 under operatorUsers (#174): systemd re-applies the
        # StateDirectory mode after every exec step, so the operator
        # access has to come from this option — a prestart chmod
        # would be overwritten before the daemon runs.
        StateDirectoryMode = if cfg.operatorUsers != [ ] then "2770" else "0750";
        ExecStartPre = [
          "+${
            pkgs.writeShellScript "guildhall-prestart" ''
              set -eu
              # Create when missing, then own and lock regardless: a
              # stray root run or a restored backup must not leave a
              # store unwritable for the service user (tokens are
              # minted into at runtime). A read-only bind mount parked
              # at a default store path fails here loudly — put
              # provisioned files on memberKeysFile instead.
              seed() {
                [ -e "$1" ] || printf '{}' > "$1"
                chown ${lib.escapeShellArg cfg.user}:${lib.escapeShellArg cfg.group} "$1"
                chmod 0600 "$1"
              }
              ${lib.optionalString tokensSeeded "seed ${lib.escapeShellArg tokensDefault}"}
              ${lib.optionalString ((cfg.memberKeysFile != null || cfg.auth) && memberKeysSeeded) "seed ${lib.escapeShellArg memberKeysDefault}"}
              ${lib.optionalString ((cfg.apiTokensFile != null || cfg.auth) && apiTokensSeeded) "seed ${lib.escapeShellArg apiTokensDefault}"}
              ${lib.optionalString (cfg.operatorUsers != [ ]) ''
                # The operator accounts (#174): the stores are group
                # writable and the lock siblings openable by both
                # sides — the daemon's and the operators'. The CLI
                # preserves a store's mode across its atomic
                # rewrites, so this normalization holds between
                # boots.
                ops() {
                  chmod 0660 "$1"
                }
                ${lib.optionalString tokensSeeded "ops ${lib.escapeShellArg tokensDefault}"}
                ${lib.optionalString ((cfg.memberKeysFile != null || cfg.auth) && memberKeysSeeded) "ops ${lib.escapeShellArg memberKeysDefault}"}
                ${lib.optionalString ((cfg.apiTokensFile != null || cfg.auth) && apiTokensSeeded) "ops ${lib.escapeShellArg apiTokensDefault}"}
                for l in ${lib.escapeShellArg (toString cfg.dataDir)}/*.lock; do
                  [ -e "$l" ] || continue
                  chmod 0666 "$l"
                done''
              }
            ''
          }"
        ];
        Type = "simple";
        ExecStart = "${cfg.package}/bin/guildhall --config ${configFile}";
        User = cfg.user;
        Group = cfg.group;
        Restart = "on-failure";
        RestartSec = 5;
        UMask = "0077";

        # The #72 unit's hardening, carried over: the guildhall is a
        # network server holding the guild's ledger — its writable
        # footprint is the state dir alone, everything else
        # read-only or hidden.
        NoNewPrivileges = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        PrivateTmp = true;
        PrivateDevices = true;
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

    # The operator's CLI on PATH — key minting (`guildhall key
    # issue`), the catalog key (`guildhall catalog keygen`), the
    # token CLI, and the invitations API. Link approval is the
    # member key's act, driven by the `guild` CLI (#158).
    environment.systemPackages = [ cfg.package ];
  };
}
