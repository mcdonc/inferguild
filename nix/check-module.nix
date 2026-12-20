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
          linkBase = "https://guild.example.com";
          founder = "founder";
          operatorGroup = "guildhall-ops";
          operatorUsers = [ "chrism" ];
          assuranceFloor = "hash-verified";
          smtpAddress = "127.0.0.1:25";
          smtpFrom = "hall@g.example";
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

  # The minimal shape: enable only — auth off, no member keys, no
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
          memberKeysFile = null;
          apiTokensFile = null;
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
  execLine = lib.head execLines;
  # The line right after the ExecStart line: the continuation's
  # first argument.
  execIdx = lib.lists.findFirstIndex (lib.hasPrefix "ExecStart=") (throw "no ExecStart line in the rendered unit") unitLines;
  firstArg = builtins.elemAt unitLines (execIdx + 1);
  # The doorbell (#121): an inbox without a relay renders the
  # notice flag alone — the loopback fallback lives in the server,
  # and the module passes only the flags the operator set. A From
  # without an inbox trips exactly the pairing assertion.
  notifyEval = evalWith { services.guildhall.notifyEmail = "founder@g.example"; };
  notifyExec = notifyEval.config.systemd.services.guildhall.serviceConfig.ExecStart;
  badNotify = badAssertionsOf { services.guildhall.notifyFrom = "hall@g.example"; };
  badSmtpFrom = badAssertionsOf { services.guildhall.smtpFrom = "hall@g.example"; };

  # The operator group (#174): the deployed shape declares it; these
  # evals pin the pairing and the name rule.
  badOpsUsers = badAssertionsOf { services.guildhall.operatorUsers = [ "chrism" ]; };
  badOpsName = badAssertionsOf { services.guildhall.operatorGroup = "-ops"; };

  # The prestart script's body: the unit embeds the script's store
  # path (+prefix); reading the script forces it (a two-line drv).
  prestartPath = lib.removePrefix "+" (lib.head svc.serviceConfig.ExecStartPre);
  prestart = builtins.readFile prestartPath;

  # The unset shape: no operator bits anywhere in the prestart.
  opsOffPrestart =
    builtins.readFile
      (lib.removePrefix "+" (lib.head evalMin.config.systemd.services.guildhall.serviceConfig.ExecStartPre));
in
assert lib.hasInfix "/bin/guildhall" exec;
assert lib.hasInfix " --addr 0.0.0.0:443" exec;
assert lib.hasInfix " --ledger /var/lib/guildhall/ledger.db" exec;
assert lib.hasInfix " --tokens /var/lib/guildhall/tokens.json" exec;
assert lib.hasInfix " --member-keys /var/lib/guildhall/member-keys.json" exec;
assert lib.hasInfix " --api-tokens /var/lib/guildhall/api-tokens.json" exec;
assert lib.hasInfix " --tls-cert /etc/guildhall/fullchain.pem" exec;
assert lib.hasInfix " --tls-key /etc/guildhall/key.pem" exec;
assert lib.hasInfix " --catalog /etc/guildhall/catalog.json" exec;
assert lib.hasInfix " --catalog-key /var/lib/guildhall/catalog-key.pem" exec;
assert lib.hasInfix " --release-dir /srv/inferguild-release" exec;
assert lib.hasInfix " --link-base https://guild.example.com" exec;
assert lib.hasInfix " --founder founder" exec;
assert lib.hasInfix " --backup-dir /var/lib/guildhall/backups" exec;
assert lib.hasInfix " --backup-interval 24h" exec;
assert lib.hasInfix " --backup-keep 14" exec;
assert lib.hasInfix " --rate 1" exec;
assert lib.hasInfix " --floor -100" exec;
assert lib.hasInfix " --max-tokens 2048" exec;
assert lib.hasSuffix " --max-tok-s 1000000.000000" exec;
assert lib.hasInfix " --assurance-floor hash-verified" exec;
assert lib.hasInfix " --smtp-addr 127.0.0.1:25" exec;
assert lib.hasInfix " --smtp-from hall@g.example" exec;
assert lib.hasInfix " --notify-email founder@g.example" exec;
assert lib.hasInfix " --notify-from hall@g.example" exec;
assert lib.hasInfix " --challenges /etc/guildhall/challenges.json" exec;
assert lib.hasInfix " --challenge-interval 30m" exec;
assert lib.hasInfix " --challenge-rotate 12h" exec;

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
assert svc.serviceConfig.StateDirectoryMode == "0750";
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

# The minimal shape: the conditional flags are exactly the ones the
# unset options imply — no member keys (auth off, store null), no
# TLS, no catalog, no release dir, no link base, no challenge
# scheduler. The dispatch floor renders unconditionally: the
# module's default matches the binary's.
assert lib.hasInfix " --auth=false" execMin;
assert !lib.hasInfix " --member-keys" execMin;
assert !lib.hasInfix " --api-tokens" execMin;
assert !lib.hasInfix " --tls-cert" execMin;
assert !lib.hasInfix " --catalog" execMin;
assert !lib.hasInfix " --release-dir" execMin;
assert !lib.hasInfix " --link-base" execMin;
assert !lib.hasInfix " --founder" execMin;
assert !lib.hasInfix " --smtp-addr" execMin;
assert !lib.hasInfix " --smtp-from" execMin;
assert !lib.hasInfix " --notify-email" execMin;
assert !lib.hasInfix " --notify-from" execMin;
assert !lib.hasInfix " --challenges" execMin;
assert !lib.hasInfix " --challenge-interval" execMin;
assert !lib.hasInfix " --challenge-rotate" execMin;
assert lib.hasInfix " --assurance-floor declared" execMin;
assert lib.hasInfix " --backup-dir /var/lib/guildhall/backups" execMin;

# The negative shape: exactly the challenges/catalog-key pairing
# assertion fails, and no other module assertion does. (A bare
# nixosSystem eval also carries NixOS's own fileSystems/loader
# failures in config.assertions. Those are outside this check.)
assert lib.length badAssertions == 1;
assert lib.hasInfix "challenges.enable requires catalogKeyFile" (lib.head badAssertions).message;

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

# The doorbell's shapes: the flag line and the pairing assertion.
assert lib.hasInfix " --notify-email founder@g.example" notifyExec;
assert !lib.hasInfix " --smtp-addr" notifyExec;
assert !lib.hasInfix " --notify-from" notifyExec;
assert lib.length badNotify == 1;
assert lib.hasInfix "notifyFrom requires notifyEmail" (lib.head badNotify).message;

# The invite-mail sender: setting --smtp-from without a relay trips
# exactly the pairing assertion.
assert lib.length badSmtpFrom == 1;
assert lib.hasInfix "smtpFrom requires smtpAddress" (lib.head badSmtpFrom).message;
assert lib.length (badAssertionsOf { services.guildhall.smtpAddress = "127.0.0.1:25"; services.guildhall.smtpFrom = "hall@g.example"; }) == 0;

# The operator group (#174): the group exists with the operator as
# member, the prestart renders the shared-dir normalization, and
# the pairing/name guards fire on exactly their own bad shapes.
assert cfg.users.groups ? "guildhall-ops";
assert cfg.users.groups."guildhall-ops".members == [ "chrism" ];
assert lib.hasInfix "chgrp guildhall-ops" prestart;
assert lib.hasInfix "chmod 2770" prestart;
assert lib.hasInfix "chmod 0660" prestart;
assert lib.hasInfix "chmod 0666" prestart;
assert lib.length badOpsUsers == 1;
assert lib.hasInfix "operatorUsers requires operatorGroup" (lib.head badOpsUsers).message;
assert lib.length badOpsName == 1;
assert lib.hasInfix "must be a valid group name" (lib.head badOpsName).message;
assert !lib.hasInfix "chmod 2770" opsOffPrestart;
assert !lib.hasInfix "chgrp" opsOffPrestart;
assert !(evalMin.config.users.groups ? "guildhall-ops");

# The rendered unit file: the store seeding runs as root (exactly one
# "+" prefix — NixOS's preStart attr renders WITHOUT one, so the
# module goes through serviceConfig.ExecStartPre), systemd owns the
# state dir (the StateDirectory lines render; no ReadWritePaths,
# #124), and the ExecStart's backslash-newline continuation survived
# rendering as one command:
# the binary alone on the ExecStart line, its first argument on the
# next line.
assert lib.hasInfix "ExecStartPre=+" unitText;
assert !lib.hasInfix "ExecStartPre=++" unitText;
assert lib.hasInfix "guildhall-prestart" unitText;
assert lib.hasInfix "StateDirectory=guildhall" unitText;
assert lib.hasInfix "StateDirectoryMode=0750" unitText;
assert !lib.hasInfix "ReadWritePaths" unitText;
assert lib.length execLines == 1;
assert lib.hasSuffix "/bin/guildhall \\" execLine;
assert lib.hasInfix " --addr 0.0.0.0:443 \\" firstArg;

runCommand "guildhall-module-eval"
{
  # The rendered unit texts, exposed for debugging: `nix eval
  # .#checks.<system>.guildhall-module.passthru.unitText` shows the
  # exact file systemd reads (backupUnitText: the same for the
  # outside-backup-dir shape, whose StateDirectory carries two
  # names, rendered as repeated lines).
  passthru = {
    inherit unitText backupUnitText;
  };
  meta.description = "eval-level assertions for the guildhall NixOS module";
}
  # Eval got this far: every assertion above held. The stamp.
  ''
    touch "$out"
    echo "guildhall module: all assertions passed (unit rendered, hardened, flag line covered)" > "$out"
  ''
