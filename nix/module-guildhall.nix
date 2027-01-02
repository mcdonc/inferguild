# The guildhall NixOS module (issue #77): declarative install and
# configuration of the guildhall — the OpenAI-compatible surface, the
# mutual-credit ledger, the release channel (#53, #54, #56), and the
# assurance ladder's guildhall half (#84, #90).
#
# A minimal deployment (the catalog starts scratch, state-dir
# copy, filled through the proposal loop — #195):
#
#   services.guildhall = {
#     enable = true;
#     listenAddress = "0.0.0.0:443";
#     openFirewall = true;
#     tlsCertFile = "/etc/guildhall/fullchain.pem";
#     tlsKeyFile = "/etc/guildhall/key.pem";
#     catalogKeyFile = "/var/lib/guildhall/catalog.pem";
#     releaseDir = "/srv/inferguild-release";
#   };
#
# An operator who wants the immutable-input discipline pins the
# live catalog instead: catalogFile = "/etc/guildhall/catalog.json"
# (no seeding; an approve merge into a read-only path fails
# loudly).
#
# Every credential lives in the ledger (#232): member tokens, API
# keys, and node tokens are ledger tables, minted and revoked at
# runtime — nothing to provision. The founder mints member tokens
# (the trust root's unilateral mint), members mint their own API
# keys through the hall's member API (`guild issue`), the founder
# revokes by name:
#
#   guildhall token issue --member alice --ledger /var/lib/guildhall/ledger.db
#   guild revoke alice laptop-openai \
#     --hall https://guildhall.example.org
#   (the founder key reaches the verb through $GUILD_TOKEN, piped
#   stdin, or the terminal prompt — never argv, the same rule the
#   member verbs hold)
#
# The nodeTokensFile, memberTokensFile, and apiKeysFile options name
# pre-#232 JSON stores, kept as optional boot-time seeds: the
# server reads the file once — on a fresh ledger alone — inserts
# every hash into the ledger, and marks the seed spent in the same
# transaction, so a revoked credential can never resurrect on the
# next boot with the file still configured. Set them only to carry
# an old store across; a fresh hall needs none of them. The
# catalog key and the challenge probe file stay
# operator-provisioned secret files the server only reads.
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

  # The hall's configuration is its config file (#193): the module
  # renders the options into one YAML document, and ExecStart shrinks
  # to the binary plus --config <path>. The keys are the flag names,
  # so the file's vocabulary is the command line's. The document
  # carries paths, never secret material (#53, #133). The three
  # seed keys appear only when the operator names a pre-#232 store
  # to import (#232).
  memberTokensPath = toString cfg.memberTokensFile;
  apiKeysPath = toString cfg.apiKeysFile;

  configAttrs =
    {
      addr = cfg.listenAddress;
      ledger = toString cfg.dataDir + "/ledger.db";
      "assurance-floor" = cfg.assuranceFloor;
      rate = cfg.rate;
      floor = cfg.floor;
      "max-tokens" = cfg.maxTokens;
      "max-tok-s" = cfg.maxTokS;
    }
    // lib.optionalAttrs (cfg.memberTokensFile != null) {
      "member-tokens" = memberTokensPath;
    }
    // lib.optionalAttrs (cfg.apiKeysFile != null) {
      "api-keys" = apiKeysPath;
    }
    // lib.optionalAttrs (cfg.nodeTokensFile != null) {
      "node-tokens" = toString cfg.nodeTokensFile;
    }
    // lib.optionalAttrs (!cfg.auth) { auth = false; }
    // lib.optionalAttrs (cfg.tlsCertFile != null) {
      "tls-cert" = toString cfg.tlsCertFile;
      "tls-key" = toString cfg.tlsKeyFile;
    }
    // lib.optionalAttrs (cfg.catalogFile != null || cfg.catalogKeyFile != null) {
      catalog =
        if cfg.catalogFile != null
        then toString cfg.catalogFile
        else toString (cfg.dataDir + "/catalog.json");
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
    // lib.optionalAttrs (cfg.onRedeemCmd != null) { "on-redeem-cmd" = cfg.onRedeemCmd; }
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
        The guildhall's state directory: the ledger store — every
        credential table included (#232) — and the default backup
        dir. systemd creates it before the unit starts
        (StateDirectory) and owns it to the service user at mode
        0750, or 2770 under operatorUsers. Must live under /var/lib.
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
        API-key auth on the OpenAI surface (#133). The dev
        loop's `--auth=false` — a guildhall that answers
        unauthenticated requests — has no place in a NixOS service;
        set this false only for throwaway test instances.
      '';
    };

    nodeTokensFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        A pre-#232 node-token JSON store, kept as an optional
        boot-time seed (#232): on a fresh ledger the server reads
        the file once, inserts every binding into the ledger's
        node-token table, and marks the seed spent in the same
        transaction — later boots ignore the file, so a revoke
        never resurrects (delete the credstore_seeds row to
        re-seed). Node tokens minted at runtime (the member API's
        POST /nodes, #242) land
        in the ledger alone. Set it only to carry an old store
        across; a fresh hall needs no seed.
      '';
    };

    memberTokensFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        A pre-#232 member-token JSON store, kept as an optional
        boot-time seed (#232): on a fresh ledger the server reads
        the file once, inserts every hash into the ledger's
        member-token table, and marks the seed spent in the same
        transaction — later boots ignore the file, so a revoke
        never resurrects (delete the credstore_seeds row to
        re-seed). The member token is the account root: it drives
        the member API (nodes, address, tokens, the tab — #157, #242,
        #158) and never authenticates `/v1` (#133). Mint tokens
        with `guildhall token issue --member <name> --ledger
        <path>`. Set it only to carry an old store across; a fresh
        hall needs no seed.
      '';
    };

    apiKeysFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        A pre-#232 api-key JSON store, kept as an optional boot-time
        seed (#232): on a fresh ledger the server reads the file
        once, inserts every hash into the ledger's api-key table,
        and marks the seed spent in the same transaction — later
        boots ignore the file, so a revoke never resurrects (delete
        the credstore_seeds row to re-seed). One labeled key per
        app; the OpenAI surface authenticates it and refuses the
        member token (#133). Members mint with `guild issue` and
        the founder revokes by name with
        `guild revoke <member> <label>` (#191). Set it only to
        carry an old store across; a fresh hall needs no seed.
      '';
    };

    operatorUsers = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = ''
        Accounts allowed to run the guildhall CLI against the state
        dir without sudo (#174): they join the service group, and
        the state dir becomes 2770 for it. The ledger file itself
        stays 0600 — the CLI verbs that read it (member list,
        member disable, box, leaderboard, sweep, flagged, reverse)
        still need root or membership in the service user. A backup.dir override outside the state dir
        joins StateDirectory and inherits the same shared mode.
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
        The live catalog file (JSON, PROTOCOL §4) — the Book of
        Rates the guildhall signs and publishes as catalog.update.
        Requires catalogKeyFile. The default (null) is the state
        dir's own catalog.json: the module seeds it once (empty, or
        from catalogSeedFile) and the founder's approved merges
        write it there — no rebuild for a bless (#195). Set a path
        only to pin the file yourself, the immutable-input
        discipline: the module seeds nothing, and an approve merge
        into a read-only path (a /nix/store path, for one) fails
        loudly at the merge.
      '';
    };

    catalogSeedFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The catalog's bootstrap content (#195), copied once into
        the state-dir catalog when the hall first boots with the
        state-dir shape (catalogKeyFile set, catalogFile null). A
        flake-input store path works — it is read exactly once,
        and the founder's edits land in the state copy from then
        on. Leave null to start from scratch: an empty document,
        version 1, no models, filled through the proposal loop.
      '';
    };

    catalogKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The guild's ed25519 signing key (PKCS#8 PEM, 0600) — signs
        the catalog (#42). Mint one with `guildhall catalog keygen`.
        The hall derives the trust root it serves at
        /release/guild-engine-signing.pub from this key (#596).
        The release set carries checksums only (#168, #170); the key
        signs nothing there. Valid without a catalogFile; with
        neither set, the flag is inert.
      '';
    };

    releaseDir = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        The staged release dir (#54, #418): guild and
        guildhall bundles per platform, the version stamp, the
        checksum index, the pinned public key. Serves
        /release/&#60;file&#62;. The index page at /release/ lists the
        set.
        A Nix store path works because the channel is read-only.
        Member binary downloads come from the GitHub releases
        (#596), not this channel. It still serves the binaries
        that members on older pages fetch from the hall. The
        catalog trust root no longer depends on this dir: the hall
        derives it from `catalogKeyFile` (#596).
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
        with no founder. Mint the founder's member token with the
        packaged CLI (`guildhall token issue --member <name>`) — the
        module never holds keys.
      '';
    };

    linkBase = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        The base URL the hall's pages and generated links carry. Default:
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

    onRedeemCmd = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = ''
        A command the hall runs after a successful invite
        redemption (#573). The hall passes the member's name, the
        invitee's email, and the invite code as separate argv
        entries, and runs the command without a shell. The run is
        best-effort: it never blocks or fails the redeem. Default
        null: the flag is not passed and no hook runs. The command
        must be executable; a bad path fails the boot.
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
      description = "The throughput-plausibility ceiling for models without a catalog entry (#36). A model with a catalog entry is banded by its tier instead.";
    };

    assuranceFloor = lib.mkOption {
      type = lib.types.enum [
        "declared"
        "challenge-verified"
      ];
      default = "declared";
      description = ''
        The moot's dispatch floor (#84): the assurance rung (declared
        or challenge-verified) an advertised model must meet before
        the relay sends it a job. `declared` routes every rung the ads
        carry. A requester may tighten the floor per request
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
        assertion = cfg.catalogSeedFile != null -> cfg.catalogKeyFile != null;
        message = "services.guildhall: catalogSeedFile requires catalogKeyFile — the seeded catalog is served signed, and nothing republishes without the key.";
      }
      {
        assertion = !(cfg.catalogSeedFile != null && cfg.catalogFile != null);
        message = "services.guildhall: catalogSeedFile and catalogFile disagree — the seed bootstraps the state-dir catalog, catalogFile pins a live file. Set one.";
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

      # The state dir is systemd's: StateDirectory creates it owned
      # by User=/Group= at mode 0750 before the mount namespace
      # builds, so a fresh host boots green (#124); with
      # operatorUsers the mode renders 2770 instead of 0750. The
      # credentials need no seeding (#232): every credential table
      # lives in the ledger the server creates itself. The catalog
      # does (#195): in the state-dir shape (key set, no catalogFile
      # override) one root-prefixed prestart copies the operator's
      # seed — or writes an empty document, version 1, no models —
      # into dataDir/catalog.json when absent, and hands the file to
      # the service user. The founder's approved merges write it
      # from then on; a rebuild never re-seeds over their edits.

      serviceConfig = {
        StateDirectory = lib.unique stateDirs;
        # 2770 under operatorUsers (#174): systemd re-applies the
        # StateDirectory mode after every exec step, so the operator
        # access has to come from this option.
        StateDirectoryMode = if cfg.operatorUsers != [ ] then "2770" else "0750";
        ExecStartPre = lib.optionals (cfg.catalogKeyFile != null && cfg.catalogFile == null) [
          "+${
            pkgs.writeShellScript "guildhall-catalog-seed" ''
              set -eu
              live=${lib.escapeShellArg (toString (cfg.dataDir + "/catalog.json"))}
              if [ ! -e "$live" ]; then
                ${
                  if cfg.catalogSeedFile != null
                  then
                    "cp ${lib.escapeShellArg (toString cfg.catalogSeedFile)} \"$live\""
                  else
                    "printf '%s' '{\"version\": 1, \"models\": []}' > \"$live\""
                }
                chown ${lib.escapeShellArg cfg.user}:${lib.escapeShellArg cfg.group} "$live"
                chmod 0644 "$live"
              fi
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

    # The operator's CLI on PATH — token minting (`guildhall token
    # issue`), the catalog key (`guildhall catalog keygen`), the
    # token CLI, and the invitations API. Link approval is the
    # member token's act, driven by the `guild` CLI (#158).
    environment.systemPackages = [ cfg.package ];
  };
}
