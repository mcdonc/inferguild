{ pkgs
, lib
, config
, ...
}:

{
  # The Go toolchain. devenv.lock pins nixpkgs, so dev and CI get the
  # identical toolchain (issue #3: "identical in dev and CI").
  languages.go.enable = true;

  # The phase-0 inner loop: guildhall, beadle, and a mock engine.
  # The guildhall is live (issue #8): `go run ./guildhall` serving the
  # /node WebSocket endpoint with the dev tokens file — a committed
  # localhost fixture, not a secret. The beadle is live too (issue
  # #12): it dials the guildhall, authenticates as n_dev_1 with the
  # same tokens file, and advertises capacity on the welcome
  # heartbeat — its own reconnect backoff covers the guildhall not
  # being up yet, which is why process order needs no dependency
  # wiring. The mock engine remains a placeholder until its subissue;
  # the dev beadle will point at the mock engine URL — the beadle
  # wraps the *class* "a local OpenAI-compatible inference server",
  # so an external engine in dev is architecturally honest (issue #3;
  # DESIGN: node anatomy). The beadle-spawns-its-engine path belongs
  # to the e2e pinned real-engine lane, not to this loop.
  processes = {
    guildhall.exec = ''
      exec ${pkgs.go}/bin/go run ./guildhall -addr 127.0.0.1:8080 -tokens dev/tokens.json
    '';
    beadle.exec = ''
      exec ${pkgs.go}/bin/go run ./beadle -guildhall ws://127.0.0.1:8080/node -node n_dev_1 -tokens dev/tokens.json
    '';
    mock-engine.exec = ''
      echo "mock-engine: placeholder — stub llama-server (becomes the e2e mock lane)"
      exec ${pkgs.coreutils}/bin/sleep infinity
    '';
  };

  # https://devenv.sh/git-hooks/
  git-hooks.hooks = {
    nixpkgs-fmt.enable = true;

    gofmt = {
      enable = true;
      name = "gofmt";
      description = "Format Go sources";
      entry = "${pkgs.go}/bin/gofmt -l -w";
      files = "\\.go$";
      language = "system";
    };

    go-vet = {
      enable = true;
      name = "go-vet";
      description = "go vet";
      entry = "${pkgs.writeShellScript "go-vet-hook" ''
        if [ -f go.mod ]; then
          ${pkgs.go}/bin/go vet ./...
        else
          echo "go-vet: no go.mod at the repo root — skipping"
        fi
      ''}";
      files = "\\.go$";
      language = "system";
    };

    gocyclo = {
      enable = true;
      name = "gocyclo";
      description = "Cyclomatic complexity gate (fail over 15, runtime code only)";
      entry = "${pkgs.writeShellScript "gocyclo-hook" ''
        # Runtime code only: table-driven tests legitimately nest
        # (cases × subtests × branches), so _test.go is out of scope.
        declare -a runtime=()
        for f in "$@"; do
          case "$f" in
            *_test.go) ;;
            *) runtime+=("$f") ;;
          esac
        done
        if [ ''${#runtime[@]} -eq 0 ]; then
          exit 0
        fi
        # Fail closed on tool errors: gocyclo 0.6.0 exits 0 with the
        # message on *stderr* when it cannot read a file, so an
        # stdout-only check would pass the gate on IO errors.
        tmp=$(mktemp)
        out=$(${pkgs.gocyclo}/bin/gocyclo -over 15 "''${runtime[@]}" 2>"$tmp"); rc=$?
        if [ -s "$tmp" ]; then
          cat "$tmp" >&2
          echo "gocyclo: tool error — failing closed" >&2
          rm -f "$tmp"
          exit 1
        fi
        rm -f "$tmp"
        if [ -n "$out" ] || [ $rc -ne 0 ]; then
          echo "gocyclo: runtime functions over complexity 15:"
          echo "$out"
          exit 1
        fi
      ''}";
      files = "\\.go$";
      language = "system";
    };

    golangci-lint = {
      enable = true;
      name = "golangci-lint";
      description = "golangci-lint — dupl on runtime code (tests excluded), file-length cap on all files (#9); config verified every commit";
      entry = "${pkgs.writeShellScript "golangci-lint-hook" ''
        set -e
        ${pkgs.golangci-lint}/bin/golangci-lint config verify
        if [ -f go.mod ]; then
          ${pkgs.golangci-lint}/bin/golangci-lint run
        else
          echo "golangci-lint: no go.mod at the repo root — config verified, run skipped"
        fi
      ''}";
      # golangci-lint is a built-in hook id in git-hooks.nix; its default
      # files filter ("\\.go$") would skip non-Go commits — override so
      # the config is verified on every commit, as the description says.
      always_run = true;
      language = "system";
    };
  };

  # https://devenv.sh/tasks/
  tasks = {
    "inferguild:build".exec = ''
      if [ -f go.mod ]; then
        go build ./...
      else
        echo "inferguild:build — no go.mod at the repo root; nothing to build"
      fi
    '';

    "inferguild:fmt".exec = ''
      # Prune (don't filter) trees we must never touch: .devenv, .git,
      # and .worktrees — in-flight worktrees hold other branches' files
      # and gofmt -w would rewrite them (review finding #1).
      mapfile -t go_files < <(find . \
        \( -name .devenv -o -name .git -o -name .worktrees \) -prune \
        -o -name '*.go' -print)
      if [ ''${#go_files[@]} -gt 0 ]; then
        ${pkgs.go}/bin/gofmt -l -w "''${go_files[@]}"
      else
        echo "inferguild:fmt — no .go files found; nothing to format"
      fi
    '';
  };

  # https://devenv.sh/basics/
  # The banner goes to stderr on purpose: `devenv shell -- <cmd>`
  # must keep stdout clean for the command itself, or anything that
  # captures it (the CI gofmt gate) captures the banner too — that
  # was review finding #1 / a real red CI run on PR #5.
  enterShell = ''
    echo "inferguild devenv — the phase-0 inner loop" >&2
    echo "  devenv up                 # guildhall + beadle (live: ws://127.0.0.1:8080/node) + mock-engine (placeholder)" >&2
    echo "  devenv tasks run          # inferguild:build, inferguild:fmt" >&2
  '';

  # https://devenv.sh/tests/
  enterTest = ''
    go version
  '';
}
