# The guildhall module's eval-level check (issue #77): a test
# configuration is evaluated against the real module, and the facts a
# NixOS config renders are asserted IN Nix — the flags the options
# produce, the hardening the module carries, the user it creates, the
# rendered unit's preStart prefix and ExecStart continuation. A
# broken module fails the evaluation itself (`nix flake check` never
# gets past eval); the runCommand is the green stamp.
{ lib
, runCommand
, self
, nixpkgs
, system
,
}:

let
  # The deployed shape: every surface of the module set at once.
  eval = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.guildhall
      {
        services.guildhall = {
          enable = true;
          listenAddress = "0.0.0.0:443";
          openFirewall = true;
          tlsCertFile = "/etc/guildhall/fullchain.pem";
          tlsKeyFile = "/etc/guildhall/key.pem";
          catalogFile = "/etc/guildhall/catalog.json";
          catalogKeyFile = "/var/lib/guildhall/catalog-key.pem";
          releaseDir = "/srv/inferguild-release";
          nodeTokensFile = "/var/lib/guildhall/tokens.json";
          memberTokensFile = "/var/lib/guildhall/member-tokens.json";
          apiKeysFile = "/var/lib/guildhall/api-keys.json";
          linkBase = "https://guild.example.com";
          founder = "founder";
          operatorUsers = [ "chrism" ];
          assuranceFloor = "challenge-verified";
          smtpAddress = "127.0.0.1:25";
          smtpFrom = "hall@g.example";
          onRedeemCmd = "/run/current-system/sw/bin/on-redeem-hook";
          notifyEmail = "founder@g.example";
          notifyFrom = "hall@g.example";
          challenges = {
            enable = true;
            file = "/etc/guildhall/challenges.json";
            interval = "30m";
            rotate = "12h";
          };
        };
      }
    ];
  };
  cfg = eval.config;
  svc = cfg.systemd.services.guildhall;
  exec = svc.serviceConfig.ExecStart;

  # The minimal shape: enable only — auth off, no member tokens, no
  # TLS, no catalog, no release dir. The conditional half of the
  # flag line: what must be absent.
  evalMin = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.guildhall
      {
        services.guildhall = {
          enable = true;
          auth = false;
          memberTokensFile = null;
          apiKeysFile = null;
        };
      }
    ];
  };
  execMin = evalMin.config.systemd.services.guildhall.serviceConfig.ExecStart;

  # The pairing assertion fires: challenges without the guild key
  # must fail evaluation. Forcing config.assertions evaluates the
  # failed entries without reaching the toplevel that throws. The
  # check reads the failure instead of crashing the eval.
  evalBad = nixpkgs.lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.guildhall
      {
        services.guildhall = {
          enable = true;
          challenges = {
            enable = true;
            file = "/etc/guildhall/challenges.json";
          };
        };
      }
    ];
  };
  badAssertions = lib.filter (a: !a.assertion && lib.hasPrefix "services.guildhall:" a.message) evalBad.config.assertions;

  # The catalog seed's pairings (#195): a seed without the signing
  # key, and a seed beside a pinned live file, each fire exactly
  # the one module assertion.
  badSeedNoKey = badAssertionsOf { services.guildhall.catalogSeedFile = "/srv/seed.json"; };
  badSeedAndFile = badAssertionsOf {
    services.guildhall.catalogKeyFile = "/var/lib/guildhall/catalog.pem";
    services.guildhall.catalogSeedFile = "/srv/seed.json";
    services.guildhall.catalogFile = "/etc/guildhall/catalog.json";
  };

  # The path guards: a dir name systemd cannot take must fail the
  # eval, not the first boot (#124). systemd parses StateDirectory
  # as a whitespace-separated list (a space becomes two
  # directories), and silently drops names it cannot normalize: '.'
  # ("path is not normalized"), and anything reading as absolute —
  # '/var/lib//x' yields the name "/x" ("path is absolute").
  evalWith =
    extra:
    nixpkgs.lib.nixosSystem {
      inherit system;
      modules = [
        self.nixosModules.guildhall
        {
          services.guildhall = {
            enable = true;
          };
        }
        extra
      ];
    };
  badAssertionsOf =
    extra:
    lib.filter
      (a: !a.assertion && lib.hasPrefix "services.guildhall:" a.message)
      (evalWith extra).config.assertions;
  # A backup dir outside dataDir joins StateDirectory under its own
  # name (it must live under /var/lib; asserted above). Each bad
  # shape below is pinned by two assertions (count + message), so
  # its eval is hoisted and shared.
  backupEval = evalWith { services.guildhall.backup.dir = "/var/lib/guildhall-backups"; };
  backupSvc = backupEval.config.systemd.services.guildhall;
  backupUnitText = backupEval.config.systemd.units."guildhall.service".text;
  backupUnitLines = lib.filter (l: l != "") (lib.splitString "\n" backupUnitText);
  badSpace = badAssertionsOf { services.guildhall.dataDir = "/var/lib/my guildhall"; };
  badOutsideDataDir = badAssertionsOf { services.guildhall.dataDir = "/srv/guildhall"; };
  badBareTree = badAssertionsOf { services.guildhall.dataDir = "/var/lib"; };
  badSrvBackup = badAssertionsOf { services.guildhall.backup.dir = "/srv/inferguild-backups"; };
  # The rendered unit file — the text systemd actually reads, not
  # just the serviceConfig attrs (the preStart prefix and the
  # ExecStart line continuation render here, and only here).
  unitText = cfg.systemd.units."guildhall.service".text;
  unitLines = lib.filter (l: l != "") (lib.splitString "\n" unitText);
  execLines = lib.filter (lib.hasPrefix "ExecStart=") unitLines;
  # The rendered config documents (#193): the files ExecStart points
  # at, read back. The assertions below pin their keys and values.
  configText = configTextOf exec;
  configTextMin = configTextOf execMin;
  # The doorbell (#121): an inbox without a relay renders the
  # notice key alone — the loopback fallback lives in the server,
  # and the module passes only the keys the operator set. A From
  # without an inbox trips exactly the pairing assertion.
  notifyEval = evalWith { services.guildhall.notifyEmail = "founder@g.example"; };
  notifyExec = notifyEval.config.systemd.services.guildhall.serviceConfig.ExecStart;
  badNotify = badAssertionsOf { services.guildhall.notifyFrom = "hall@g.example"; };
  badSmtpFrom = badAssertionsOf { services.guildhall.smtpFrom = "hall@g.example"; };

  # The authed-but-unseeded shape (#232): credentials live in the
  # ledger, so an authed hall with no seed files renders no seed
  # keys and no prestart.
  authNoSeedEval = evalWith { services.guildhall.auth = true; };
  authNoSeedExec = authNoSeedEval.config.systemd.services.guildhall.serviceConfig.ExecStart;

  # The scratch catalog shape (#195): key set, no catalogFile — the
  # hall runs on the state-dir copy, seeded empty by the prestart.
  scratchCatEval = evalWith { services.guildhall.catalogKeyFile = "/var/lib/guildhall/catalog.pem"; };
  scratchCatExec = scratchCatEval.config.systemd.services.guildhall.serviceConfig.ExecStart;
  scratchCatUnit = scratchCatEval.config.systemd.units."guildhall.service".text;

  # The seeded scratch: a flake-input store path is legal bootstrap.
  seededCatEval = evalWith {
    services.guildhall.catalogKeyFile = "/var/lib/guildhall/catalog.pem";
    services.guildhall.catalogSeedFile = "/nix/store/seed/deploy/catalog.json";
  };
  seededCatUnit = seededCatEval.config.systemd.units."guildhall.service".text;
  # The prestart script's body: the unit embeds the script's store
  # path (+prefix); reading the script is what pins the seeding.
  scratchCatSeed = builtins.readFile
    (lib.removePrefix "+" (lib.head scratchCatEval.config.systemd.services.guildhall.serviceConfig.ExecStartPre));
  seededCatSeed = builtins.readFile
    (lib.removePrefix "+" (lib.head seededCatEval.config.systemd.services.guildhall.serviceConfig.ExecStartPre));

  # The config document (#193): ExecStart shrinks to the binary plus
  # --config <path>, and every setting the options produce lives in
  # the YAML document at that path. The document is parsed here —
  # split on newlines — so the assertions below pin the rendered
  # keys and values, not a flag line. The path is ExecStart's last
  # word. A store path carries no space, so the split is safe.
  configPathOf =
    e:
    lib.last (lib.filter (s: s != "") (lib.splitString " " e));
  configTextOf = e: builtins.readFile (configPathOf e);
  # One line per rendered entry: "key: value". Values arrive as the
  # file spells them — bare or single-quoted — so comparisons pin the
  # exact rendering, quotes included. configHas matches the whole
  # line; configAbsent checks that no line carries the key.
  configLines = text: lib.filter (l: l != "") (lib.splitString "\n" text);
  configHas = text: key: value: lib.elem "${key}: ${value}" (configLines text);
  configAbsent = text: key: !lib.any (l: lib.hasPrefix "${key}:" l) (configLines text);
in
# The deployed shape's document: every option set at once, plus the
  # module's defaults for the numeric floors.
assert configHas configText "addr" "'0.0.0.0:443'";
assert configHas configText "ledger" "/var/lib/guildhall/ledger.db";
assert configHas configText "node-tokens" "/var/lib/guildhall/tokens.json";
assert configHas configText "member-tokens" "/var/lib/guildhall/member-tokens.json";
assert configHas configText "api-keys" "/var/lib/guildhall/api-keys.json";
# The same keys without the operator's seed files: absent — the
# ledger is the credential store (#232), the seeds are opt-in.
assert configAbsent (configTextOf authNoSeedExec) "node-tokens";
assert configAbsent (configTextOf authNoSeedExec) "member-tokens";
assert configAbsent (configTextOf authNoSeedExec) "api-keys";
assert configHas (configTextOf authNoSeedExec) "ledger" "/var/lib/guildhall/ledger.db";
# The scratch catalog (#195): the key alone turns the state-dir
# catalog on, at the state copy, no catalogFile needed.
assert configHas (configTextOf scratchCatExec) "catalog" "/var/lib/guildhall/catalog.json";
assert lib.hasInfix "ExecStartPre=+" scratchCatUnit;
# (the deployed shape's no-prestart pin lives in the unit block below)
# The prestart's body rides the unit as a store path; reading the
# script is what pins the seeding (empty document for the scratch
# shape, the operator's seed copied when one is named).
assert lib.hasInfix "\"version\": 1, \"models\": []" scratchCatSeed;
# The central property is seed-once: the guard, the ownership, and
# the mode ride the script, or a rebuild would clobber the
# founder's edits and the check would stay green.
assert lib.hasInfix "[ ! -e" scratchCatSeed;
assert lib.hasInfix "chown" scratchCatSeed;
assert lib.hasInfix "chmod 0644" scratchCatSeed;
assert lib.hasInfix "cp /nix/store/seed/deploy/catalog.json" seededCatSeed;
assert lib.hasInfix "[ ! -e" seededCatSeed;
assert configHas configText "tls-cert" "/etc/guildhall/fullchain.pem";
assert configHas configText "tls-key" "/etc/guildhall/key.pem";
assert configHas configText "catalog" "/etc/guildhall/catalog.json";
assert configHas configText "catalog-key" "/var/lib/guildhall/catalog-key.pem";
assert configHas configText "release-dir" "/srv/inferguild-release";
assert configHas configText "link-base" "'https://guild.example.com'";
assert configHas configText "founder" "founder";
assert configHas configText "backup-dir" "/var/lib/guildhall/backups";
assert configHas configText "backup-interval" "'24h'";
assert configHas configText "backup-keep" "'14'";
assert configHas configText "rate" "'1'";
assert configHas configText "floor" "'-100'";
assert configHas configText "max-tokens" "'2048'";
assert configHas configText "max-tok-s" "'1000000.000000'";
assert configHas configText "assurance-floor" "challenge-verified";
assert configHas configText "smtp-addr" "'127.0.0.1:25'";
assert configHas configText "smtp-from" "hall@g.example";
assert configHas configText "on-redeem-cmd" "/run/current-system/sw/bin/on-redeem-hook";
assert configHas configText "notify-email" "founder@g.example";
assert configHas configText "notify-from" "hall@g.example";
assert configHas configText "challenges" "/etc/guildhall/challenges.json";
assert configHas configText "challenge-interval" "'30m'";
assert configHas configText "challenge-rotate" "'12h'";
# auth on: no auth key at all (the binary defaults to on).
assert configAbsent configText "auth";

# The unit boots with the system, as the hardened service user:
# unprivileged user, no privilege escalation, strict filesystem,
# empty capability set, writable footprint the state dir alone, the
# listen port open.
assert svc.serviceConfig.User == "guildhall";
assert svc.serviceConfig.Group == "guildhall";
assert svc.serviceConfig.NoNewPrivileges or false == true;
assert svc.serviceConfig.ProtectSystem == "strict";
assert svc.serviceConfig.CapabilityBoundingSet == [ "" ];
assert !(svc.serviceConfig ? ReadWritePaths);
assert svc.serviceConfig.StateDirectory == [ "guildhall" ];
assert svc.serviceConfig.Restart == "on-failure";
assert svc.serviceConfig.UMask == "0077";
assert svc.serviceConfig.RestrictAddressFamilies == [
  "AF_INET"
  "AF_INET6"
  "AF_UNIX"
];
assert cfg.systemd.services.guildhall.after == [ "network.target" ];
assert cfg.networking.firewall.allowedTCPPorts == [ 443 ];
assert cfg.users.users.guildhall.isSystemUser or false == true;
assert cfg.users.users.guildhall.uid or 0 == 982;

# The minimal shape: the conditional keys are exactly the ones the
# unset options imply — no member tokens (auth off, store null), no
# TLS, no catalog, no release dir, no link base, no challenge
# scheduler. The dispatch floor renders unconditionally: the
# module's default matches the binary's.
assert configHas configTextMin "auth" "'false'";
# The listen default is the hall's dedicated port (#194). Nix cannot
# read the Go constant, so the module default is a copy of
# internal/halladdr's Port; this pins the two literals together, and
# a one-sided change fails the check.
assert configHas configTextMin "addr" "'127.0.0.1:8093'";
assert configAbsent configTextMin "member-tokens";
assert configAbsent configTextMin "api-keys";
assert configAbsent configTextMin "tls-cert";
assert configAbsent configTextMin "catalog";
assert configAbsent configTextMin "release-dir";
assert configAbsent configTextMin "link-base";
assert configAbsent configTextMin "founder";
assert configAbsent configTextMin "smtp-addr";
assert configAbsent configTextMin "smtp-from";
assert configAbsent configTextMin "on-redeem-cmd";
assert configAbsent configTextMin "notify-email";
assert configAbsent configTextMin "notify-from";
assert configAbsent configTextMin "challenges";
assert configAbsent configTextMin "challenge-interval";
assert configAbsent configTextMin "challenge-rotate";
assert configHas configTextMin "assurance-floor" "declared";
assert configHas configTextMin "backup-dir" "/var/lib/guildhall/backups";

# The negative shape: exactly the challenges/catalog-key pairing
# assertion fails, and no other module assertion does. (A bare
# nixosSystem eval also carries NixOS's own fileSystems/loader
# failures in config.assertions. Those are outside this check.)
assert lib.length badAssertions == 1;
assert lib.hasInfix "challenges.enable requires catalogKeyFile" (lib.head badAssertions).message;

# The catalog seed's shapes fire their pairing alone, same rule.
assert lib.length badSeedNoKey == 1;
assert lib.hasInfix "catalogSeedFile requires catalogKeyFile" (lib.head badSeedNoKey).message;
assert lib.length badSeedAndFile == 1;
assert lib.hasInfix "catalogSeedFile and catalogFile disagree" (lib.head badSeedAndFile).message;

# The dataDir guard fires on every name systemd cannot take, and on
# nothing else — exactly one failing module assertion per bad shape:
# a space (two directories), '.' (unnormalizable, dropped), and an
# empty segment ('/var/lib//x' reads as absolute '/x', dropped).
assert lib.length badSpace == 1;
assert lib.hasInfix "no empty" (lib.head badSpace).message;
assert lib.length (badAssertionsOf { services.guildhall.dataDir = "/var/lib/."; }) == 1;
assert lib.length (badAssertionsOf { services.guildhall.dataDir = "/var/lib//x"; }) == 1;
# The location arm: a dataDir outside /var/lib, and the bare
# /var/lib tree itself (which leaves no name), each fail exactly the
# location assertion — the charset guard stays silent.
assert lib.length badOutsideDataDir == 1;
assert lib.hasInfix "must live under /var/lib" (lib.head badOutsideDataDir).message;
assert lib.length badBareTree == 1;
assert lib.hasInfix "must live under /var/lib" (lib.head badBareTree).message;
# A legal name stays legal — one segment, charset-safe.
assert lib.length (badAssertionsOf { services.guildhall.dataDir = "/var/lib/a/b"; }) == 0;

# The backup dir: an override outside dataDir but under /var/lib
# becomes a second StateDirectory name (NixOS renders the list attr
# as repeated StateDirectory lines, which systemd accumulates); one
# outside /var/lib fails the eval with the location assertion.
assert backupSvc.serviceConfig.StateDirectory == [
  "guildhall"
  "guildhall-backups"
];
# NixOS renders a list attr as repeated lines; systemd accumulates
# repeated StateDirectory entries, so both names reach the unit.
assert lib.elem "StateDirectory=guildhall" backupUnitLines;
assert lib.elem "StateDirectory=guildhall-backups" backupUnitLines;
assert lib.length (badAssertionsOf { services.guildhall.backup.dir = "/var/lib/guildhall-backups"; }) == 0;
assert lib.length badSrvBackup == 1;
assert lib.hasInfix "inside dataDir or under /var/lib" (lib.head badSrvBackup).message;
# The bare /var/lib tree as backup.dir: the location assertion fires
# alone (the charset guard stays silent on the empty name).
assert lib.length (badAssertionsOf { services.guildhall.backup.dir = "/var/lib/"; }) == 1;

# The doorbell's shapes: the document carries the notice key alone,
# and the pairing assertion.
assert configHas (configTextOf notifyExec) "notify-email" "founder@g.example";
assert configAbsent (configTextOf notifyExec) "smtp-addr";
assert configAbsent (configTextOf notifyExec) "notify-from";
assert lib.length badNotify == 1;
assert lib.hasInfix "notifyFrom requires notifyEmail" (lib.head badNotify).message;

# The invite-mail sender: setting --smtp-from without a relay trips
# exactly the pairing assertion.
assert lib.length badSmtpFrom == 1;
assert lib.hasInfix "smtpFrom requires smtpAddress" (lib.head badSmtpFrom).message;
assert lib.length (badAssertionsOf { services.guildhall.smtpAddress = "127.0.0.1:25"; services.guildhall.smtpFrom = "hall@g.example"; }) == 0;

# The operator accounts (#174): they join the service group, the
# state dir renders 2770 for the deployed shape (and 0750 without
# them — the systemd fixup re-applies this mode after every exec
# step, so only this option can carry the operator access).
assert cfg.users.groups.guildhall.members == [ "chrism" ];
assert svc.serviceConfig.StateDirectoryMode == "2770";
assert evalMin.config.systemd.services.guildhall.serviceConfig.StateDirectoryMode == "0750";
assert evalMin.config.users.groups.guildhall.members == [ ];

# The rendered unit file: the deployed shape pins its catalog at a
# live path, so no prestart renders there (the scratch shape's
# prestart is pinned above) — systemd owns the state dir (the
# StateDirectory lines render; no ReadWritePaths, #124), and
# ExecStart is one line: the binary plus --config <path>.
assert !lib.hasInfix "ExecStartPre" unitText;
assert lib.hasInfix "StateDirectory=guildhall" unitText;
assert lib.hasInfix "StateDirectoryMode=2770" unitText; # operatorUsers set (#174)
assert !lib.hasInfix "ReadWritePaths" unitText;
assert lib.length execLines == 1;
assert lib.hasInfix "/bin/guildhall --config " (lib.head execLines);
# Exactly three tokens: the binary, --config, and the path. The
# infix check above would not notice a flag appended after the
# path; the token count does not let one pass.
assert lib.length (lib.splitString " " (lib.head execLines)) == 3;

runCommand "guildhall-module-eval"
{
  # The rendered unit texts, exposed for debugging: `nix eval
  # .#checks.<system>.guildhall-module.passthru.unitText` shows the
  # exact file systemd reads (backupUnitText: the same for the
  # outside-backup-dir shape, whose StateDirectory carries two
  # names, rendered as repeated lines).
  passthru = {
    inherit unitText backupUnitText scratchCatUnit scratchCatSeed seededCatSeed;
  };
  meta.description = "eval-level assertions for the guildhall NixOS module";
}
  # Eval got this far: every assertion above held. The stamp.
  ''
    touch "$out"
    echo "guildhall module: all assertions passed (unit rendered, hardened, flag line covered)" > "$out"
  ''
