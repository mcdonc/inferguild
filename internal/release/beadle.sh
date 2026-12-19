#!/bin/sh
# beadle.sh — the inferguild one-command installer (issue #54).
#
#   curl -fsSL https://<guildhall>/beadle.sh | sh
#
# The guildhall serves this script at /beadle.sh with its own URL
# stamped in, so the piped form needs no argument. The script:
#
#   1. prints what it will do and asks first (from /dev/tty — stdin
#      is the script itself under `curl | sh`)
#   2. detects the hardware through the API it will actually run on
#      (DESIGN "Beadle distribution"): nvidia-smi offers the cuda12
#      bundle, vulkaninfo --summary the vulkan default, /dev/kfd
#      plus rocm-smi the rocm bundle, cpu is the always-there
#      fallback — and it never asks for a vendor SDK: the bundle
#      carries the runtime
#   3. downloads the chosen bundle, the beadle binary for this
#      platform, the signed SHA256SUMS and its guild-key signature,
#      and verifies all of it BEFORE anything is installed; a
#      tampered artifact aborts with nothing changed
#   4. installs the binary, the bundle, the pinned public key, and
#      the engine config (keeping an existing config's models), then
#      creates the inferguild-beadle system user and unit and runs
#      `systemctl enable --now`
#
#   --engine-url selects the second path (issue #80): no bundle is
#   downloaded or installed — the beadle points at an OpenAI-
#   compatible engine the member already runs (vLLM, Radiance,
#   llama-server, Ollama). The engine stays the member's.
#
# Re-running the script updates in place: the bundle and binary are
# swapped, the token, settings, and models stay (DESIGN "Updates by
# re-running the script").
#
# Options:
#   --yes          skip the confirmation (CI, automation)
#   --no-service   install files but leave systemd alone
#   -h, --help     this text
#   [URL]          the guildhall's base URL (default: the hall that
#                  served this script)
#
# Attach mode (issue #80) — skip the engine bundle, point the beadle
# at an OpenAI-compatible engine you already run:
#   --engine-url URL      the engine's base URL (http or https)
#   --engine-identity S   the engine's identity string (default: an
#                         existing config's identity, else "attached")
#   --model ID            a model your engine serves (repeatable:
#                         one entry per id, #81; required on a fresh
#                         install)
#
# Test seams (documented, for the lane and CI):
#   BEADLE_INSTALL_ROOT=<dir>   install under this root instead of /
#                               (no sudo, no useradd, no systemctl)
set -eu

PROG=beadle.sh
SERVICE=inferguild-beadle
USER_NAME=inferguild-beadle
BIN=/usr/local/bin/inferguild-beadle
STATE_DIR=/var/lib/inferguild
ETC_DIR=/etc/inferguild
UNIT_DIR=/etc/systemd/system
UNIT_FILE="$UNIT_DIR/$SERVICE.service"

INSTALL_ROOT=${BEADLE_INSTALL_ROOT:-}
ASSUME_YES=0
NO_SERVICE=0
GUILDHALL=${GUILDHALL:-__GUILDHALL_URL__}
SUDO=""
ENGINE_MODE=bundle
ENGINE_URL=
ENGINE_IDENTITY_GIVEN=
MODELS_ARGS=""

die() { echo "$PROG: $*" >&2; exit 1; }
info() { echo "$PROG: $*" >&2; }

# printable_ascii prints the count of bytes outside printable ASCII
# in its argument: 0 means clean. The count, not a -z test on the
# residue — command substitution strips trailing newlines, so a
# lone-newline string would look clean to an emptiness check.
# Defined early: the argument loop below calls it while parsing.
printable_ascii() { # <string>
	printf '%s' "$1" | LC_ALL=C tr -d '\40-\176' | wc -c
}

usage() {
	echo "usage: sh $PROG [--yes] [--no-service] [--engine-url URL] [" \
		"--engine-identity S] [--model ID] [https://guildhall-url]" >&2
}

# ---------------------------------------------------------------- args
url_given=0
while [ $# -gt 0 ]; do
	case $1 in
	--yes | -y) ASSUME_YES=1 ;;
	--no-service) NO_SERVICE=1 ;;
	--engine-url)
		[ $# -ge 2 ] || die "--engine-url needs a URL"
		[ -n "$2" ] || die "--engine-url needs a non-empty URL"
		ENGINE_URL=$2
		shift
		;;
	--engine-identity)
		[ $# -ge 2 ] || die "--engine-identity needs a string"
		[ -n "$2" ] || die "--engine-identity needs a non-empty string"
		ENGINE_IDENTITY_GIVEN=$2
		shift
		;;
	--model)
		[ $# -ge 2 ] || die "--model needs a model id"
		[ -n "$2" ] || die "--model needs a non-empty model id"
		case $2 in
		*[[:space:]]*) die "--model ids must not contain whitespace: $2" ;;
		*'"'* | *'\\'*) die "--model ids must not contain quotes or backslashes: $2" ;;
		esac
		# Checked on the quoted argument, never on a word-split
		# expansion: an id may carry glob metacharacters, and a loop
		# over the unquoted list would expand them against the cwd.
		[ "$(printable_ascii "$2")" -eq 0 ] || die "--model ids must be printable ASCII"
		MODELS_ARGS="$MODELS_ARGS $2"
		shift
		;;
	-h | --help) usage; exit 0 ;;
	--) shift; break ;;
	-*) usage; die "unknown option: $1" ;;
	*)
		[ "$url_given" = 0 ] || die "one guildhall URL only"
		GUILDHALL=$1
		url_given=1
		;;
	esac
	shift
done

# The served copy carries the hall's URL in place of the
# placeholder; a script run from a checkout has neither and must be
# told where to install from. The sentinel below is written split
# ("__""GUILDHALL_URL__") so the stamp — which rewrites the literal
# placeholder everywhere it appears — cannot make the default value
# compare equal to the check.
sentinel="__""GUILDHALL_URL__"
[ -n "$GUILDHALL" ] && [ "$GUILDHALL" != "$sentinel" ] ||
	{ usage; die "no guildhall URL — pass it: sh $PROG https://your-guildhall"; }

GUILDHALL=${GUILDHALL%/}
case $GUILDHALL in
http://* | https://*) ;;
*) die "the guildhall URL must be http(s): $GUILDHALL" ;;
esac
case ${GUILDHALL%%://*} in
https) WS_SCHEME=wss ;;
*) WS_SCHEME=ws ;;
esac
NODE_URL="$WS_SCHEME://${GUILDHALL#*://}/node"

# ---------------------------------------------------------------- deps
for cmd in tar sha256sum openssl awk sed grep mktemp id uname; do
	command -v "$cmd" >/dev/null 2>&1 || die "$cmd is required to install and verify the bundle"
done
if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL "$1" -o "$2"; }
elif command -v wget >/dev/null 2>&1; then
	fetch() { wget -qO "$2" "$1"; }
else
	die "curl or wget is required to download the bundle"
fi

# ------------------------------------------------------------- platform
[ "$(uname -s)" = "Linux" ] || die "phase 0 installs on Linux only (macOS is phase 1) — nothing was changed"
case $(uname -m) in
x86_64) GOARCH=amd64 ;;
aarch64 | arm64) GOARCH=arm64 ;;
*) die "no beadle bundle for $(uname -m) — the guild serves amd64 and arm64" ;;
esac
BEADLE_FILE="beadle-linux-$GOARCH.tar.gz"

# Attach mode (issue #80): --engine-url points the beadle at an
# engine the member already runs; nothing else attaches. The other
# attach flags hang off that one.
case $ENGINE_URL in
"") ;;
http://* | https://*) ENGINE_MODE=attach ;;
*) die "--engine-url must be http(s): $ENGINE_URL" ;;
esac
ENGINE_URL=${ENGINE_URL%/}

if [ "$ENGINE_MODE" = attach ]; then
	[ -n "${ENGINE_URL#*://}" ] || die "--engine-url needs a host: $ENGINE_URL"
	[ "$(printable_ascii "$ENGINE_URL")" -eq 0 ] || die "--engine-url must be printable ASCII"
	if [ -n "$ENGINE_IDENTITY_GIVEN" ]; then
		case $ENGINE_IDENTITY_GIVEN in
		*'"'* | *'\\'*) die "--engine-identity must not contain quotes or backslashes" ;;
		esac
		[ "$(printable_ascii "$ENGINE_IDENTITY_GIVEN")" -eq 0 ] || die "--engine-identity must be printable ASCII"
	fi
fi
if [ -z "$ENGINE_URL" ] && [ -n "$MODELS_ARGS" ]; then
	die "--model needs --engine-url: attach mode names the models your engine serves"
fi
if [ -z "$ENGINE_URL" ] && [ -n "$ENGINE_IDENTITY_GIVEN" ]; then
	die "--engine-identity needs --engine-url"
fi

# ------------------------------------------------------------ detection
# Detect hardware through the API the engine will actually run on.
# Each probe guards itself: a missing tool is a missing capability,
# never an error — the fallback is always cpu.
have_gpu_cuda() {
	command -v nvidia-smi >/dev/null 2>&1 && nvidia-smi -L >/dev/null 2>&1
}
have_gpu_vulkan() {
	command -v vulkaninfo >/dev/null 2>&1 && vulkaninfo --summary 2>/dev/null | grep -q "deviceName"
}
have_gpu_rocm() {
	[ -e /dev/kfd ] && command -v rocm-smi >/dev/null 2>&1
}

tmp=$(mktemp -d)
cleanup() { rm -rf "$tmp"; }
trap cleanup EXIT

fetch_to() { # <remote-file> <local-name>
	fetch "$GUILDHALL/release/$1" "$tmp/$2" || die "cannot download $GUILDHALL/release/$1 — is the guildhall up?"
	[ -s "$tmp/$2" ] || die "$GUILDHALL/release/$1 came back empty"
}

# The signed sums are the index: every bundle this hall serves is
# one of its lines, so bundle selection is a lookup, not a guess.
fetch_to SHA256SUMS SHA256SUMS
fetch_to SHA256SUMS.sig SHA256SUMS.sig
fetch_to guild-engine-signing.pub guild.pub

sums_line() { # <exact-file-name> — the sums line for one artifact
	awk -v f="$1" '$2 == f && substr($0, 65, 2) == "  " {print; found=1; exit} END {exit !found}' "$tmp/SHA256SUMS"
}

pick_bundle() {
	for backend in cuda12 vulkan rocm cpu; do
		case $backend in
		cuda12) have_gpu_cuda || continue ;;
		vulkan) have_gpu_vulkan || continue ;;
		rocm) have_gpu_rocm || continue ;;
		esac
		# Names carry the build: llama-engine-<backend>-b<build>.tar.gz.
		line=$(awk -v f="llama-engine-$backend-b" '$2 ~ (f "[0-9]+\\.tar\\.gz") {print; found=1; exit} END {exit !found}' "$tmp/SHA256SUMS") || continue
		ENGINE_FILE=$(printf '%s\n' "$line" | awk '{print $2}')
		ENGINE_BACKEND=$backend
		return 0
	done
	die "no engine bundle matches this machine and the guildhall serves none — the guild may not have staged your backend yet"
}
if [ "$ENGINE_MODE" = bundle ]; then
	pick_bundle
	ENGINE_BUILD=$(printf '%s\n' "$ENGINE_FILE" | sed 's/.*-b\([0-9]*\)\.tar\.gz/\1/')
fi

sums_line "$BEADLE_FILE" >/dev/null 2>&1 ||
	die "the guildhall serves no beadle for Linux/$GOARCH yet ($BEADLE_FILE missing from its release set)"
fetch_to beadle.version beadle.version
BEADLE_VER=$(head -n1 "$tmp/beadle.version")

# The installed version, when there is one — the update story.
# Read only after verification passes (below): a pre-existing binary
# is executed only once the download is proven to be the guild's.

MODE="system service ($SERVICE, enabled at boot)"
[ "$NO_SERVICE" = 1 ] && MODE="files only (--no-service: no unit staged, no service)"
[ -n "$INSTALL_ROOT" ] && MODE="files only (BEADLE_INSTALL_ROOT: no user, no systemd)"

info "this will:"
info "  1. verify the download against the guild's signed SHA256SUMS (openssl, sha256)"
info "  2. install the beadle binary to $BIN"
if [ "$ENGINE_MODE" = bundle ]; then
	info "  3. install the $ENGINE_BACKEND engine bundle to $STATE_DIR/engines/"
else
	info "  3. attach to your engine at $ENGINE_URL — no bundle installed, your engine stays yours"
fi
info "  4. pin the guild's public key at $ETC_DIR/guild.pub"
info "  5. write $STATE_DIR/engine.json (an existing one keeps its models)"
info "  6. set it up as a $MODE"
info "the beadle dials out only (like a browser) — it never opens a port; the guild's work pauses when yours needs the GPU (inferguild-beadle pause)"

if [ "$ASSUME_YES" != 1 ]; then
	# stdin is the script itself under `curl | sh` — the answer must
	# come from the terminal.
	reply=""
	if [ -r /dev/tty ]; then
		printf "%s: proceed? [y/N] " "$PROG" >&2
		if IFS= read -r reply </dev/tty 2>/dev/null; then :; else reply=""; fi
		[ -n "$reply" ] || info "no terminal answer — re-run with --yes to proceed without asking"
	else
		info "no terminal to ask you — re-run with --yes to proceed without asking"
	fi
	case $reply in
	y | Y | yes | YES | Yes) ;;
	*) die "aborted — nothing was installed" ;;
	esac
fi

# ---------------------------------------------------------------- verify
# Everything is checked before anything is touched: the guild's
# signature over the sums, then each artifact's hash. A tampered
# artifact aborts here, with the system untouched. Downloads keep
# their release names so sha256sum -c can check them by name.
if [ "$ENGINE_MODE" = bundle ]; then
	fetch_to "$ENGINE_FILE" "$ENGINE_FILE"
fi
fetch_to "$BEADLE_FILE" "$BEADLE_FILE"

openssl pkeyutl -verify -pubin -inkey "$tmp/guild.pub" -rawin \
	-in "$tmp/SHA256SUMS" -sigfile "$tmp/SHA256SUMS.sig" >/dev/null 2>&1 ||
	die "the guild's signature over SHA256SUMS does NOT verify — the download is not the guild's; refusing (nothing was installed)"

: >"$tmp/verified.sums"
VERIFY_FILES="$BEADLE_FILE"
[ "$ENGINE_MODE" = bundle ] && VERIFY_FILES="$ENGINE_FILE $BEADLE_FILE"
for f in $VERIFY_FILES; do
	line=$(sums_line "$f") || die "$f is not in the signed SHA256SUMS — refusing"
	printf '%s\n' "$line" >>"$tmp/verified.sums"
done
# The version files are metadata CI pins too when the set was signed
# by a current engine-sign.sh; older sets may not list them. One is
# already in $tmp (beadle.version, fetched for the plan) — reuse it
# rather than refetching, so the displayed version and the verified
# one are the same bytes.
for f in version.json beadle.version; do
	line=$(sums_line "$f") || line=""
	if [ -n "$line" ]; then
		[ -f "$tmp/$f" ] || fetch_to "$f" "$f"
		printf '%s\n' "$line" >>"$tmp/verified.sums"
	fi
done
(cd "$tmp" && sha256sum -c verified.sums >/dev/null 2>&1) ||
	die "an artifact's checksum does not match the signed SHA256SUMS — the download is corrupted or tampered; refusing (nothing was installed)"

# The pre-existing beadle, now that the download is proven — the
# update story's "old" side.
OLD_VER=""
if [ -x "$INSTALL_ROOT$BIN" ]; then
	OLD_VER=$("$INSTALL_ROOT$BIN" -version 2>/dev/null | awk '{print $2}') || OLD_VER=""
fi
if [ -n "$OLD_VER" ]; then
	info "updating: beadle $OLD_VER -> $BEADLE_VER on Linux/$GOARCH"
else
	info "installing: beadle $BEADLE_VER on Linux/$GOARCH"
fi
if [ "$ENGINE_MODE" = bundle ]; then
	info "engine: $ENGINE_BACKEND bundle, llama.cpp b$ENGINE_BUILD (detected on this machine)"
	tar -tzf "$tmp/$ENGINE_FILE" | grep -q "^$ENGINE_BACKEND-b$ENGINE_BUILD/bin/llama-server\$" ||
		die "the engine bundle's layout is not <backend>-b<build>/bin/llama-server — refusing an unexpected archive"
	tar -tzf "$tmp/$ENGINE_FILE" | grep -q "^$ENGINE_BACKEND-b$ENGINE_BUILD/bin/llama-server-run\$" ||
		die "the engine bundle carries no bin/llama-server-run wrapper — refusing an unexpected archive"
	tar -tzf "$tmp/$ENGINE_FILE" | grep -qE '(^|/)\.\.(/|$)' &&
		die "the engine bundle contains relative-parent paths — refusing"
else
	info "engine: attach mode — the beadle points at $ENGINE_URL"
fi
tar -xzf "$tmp/$BEADLE_FILE" -C "$tmp"
[ -f "$tmp/beadle" ] || die "the beadle archive does not contain the beadle binary — refusing"

# The engine config's shape is checked BEFORE anything on disk is
# touched: a non-conforming existing config aborts here, with the
# old bundle and binary intact (the config is the one file this
# installer shares with the member's own edits).
ENGINE_JSON="$INSTALL_ROOT$STATE_DIR/engine.json"
EXISTING_IDENTITY=""
EXISTING_PARALLEL=""
if [ -f "$ENGINE_JSON" ]; then
	MODELS_BLOCK=$(sed -n '/^  "models": \[$/,/^\  \]$/p' "$ENGINE_JSON") || MODELS_BLOCK=""
	[ -n "$MODELS_BLOCK" ] || die "$ENGINE_JSON exists but does not match the installer's shape — its models belong in a two-line 'models: [ ... ]' block; restore that shape and re-run"
	EXISTING_IDENTITY=$(awk -F'"' '/^  "identity": "/ {print $4; exit}' "$ENGINE_JSON")
	# A top-level parallel (#82) is the member's concurrency fact, in
	# the same class as the identity: the rewritten config keeps it
	# instead of silently dropping it. Read only from the head of the
	# file, above the models block — a model-level parallel is the old
	# shape, refused below, never mistaken for this one.
	EXISTING_PARALLEL=$(sed -n '1,/^  "models": \[/p' "$ENGINE_JSON" \
		| grep -Eo '"parallel"[[:space:]]*:[[:space:]]*[0-9]+' \
		| grep -Eo '[0-9]+$') || EXISTING_PARALLEL=""
	case $EXISTING_PARALLEL in
	*[!0-9]*) die "$ENGINE_JSON's parallel is not a number — fix it and re-run" ;;
	esac
else
	MODELS_BLOCK='  "models": [
  ]'
fi

# Attach mode resolves the config's three facts here: the identity
# (the flag, else the existing config's, else the default), the
# models (an existing config's block wins; a fresh one is built from
# the --model flags and must not be empty), and the URL itself.
RESOLVED_IDENTITY=""
if [ "$ENGINE_MODE" = attach ]; then
	if [ -n "$ENGINE_IDENTITY_GIVEN" ]; then
		RESOLVED_IDENTITY=$ENGINE_IDENTITY_GIVEN
	elif [ -n "$EXISTING_IDENTITY" ]; then
		# A preserved identity passes the same guards as a given one:
		# the config is member-owned, and a hand-edited label is
		# refused loudly, not re-embedded unvalidated.
		case $EXISTING_IDENTITY in
		*'"'* | *'\\'*) die "$ENGINE_JSON's identity must not contain quotes or backslashes" ;;
		esac
		[ "$(printable_ascii "$EXISTING_IDENTITY")" -eq 0 ] || die "$ENGINE_JSON's identity must be printable ASCII"
		RESOLVED_IDENTITY=$EXISTING_IDENTITY
	else
		RESOLVED_IDENTITY="attached"
	fi
	case $MODELS_BLOCK in
	"" | '  "models": [
  ]')
		# The word count, not -n: a whitespace-only --model leaves
		# MODELS_ARGS non-empty but zero words, and the config would
		# come out empty (the daemon refuses it at boot).
		set -f
		set -- $MODELS_ARGS
		count=$#
		set +f
		[ "$count" -ge 1 ] || die "attach mode needs at least one model your engine serves — add --model ID"
		# A repeated id is a config the daemon refuses at boot
		# (duplicate model ids); refuse it here, at install.
		seen=
		set -f
		for m in $MODELS_ARGS; do
			for dup in $seen; do
				[ "$m" = "$dup" ] && die "--model repeats $m — one entry per id"
			done
			seen="$seen $m"
		done
		set +f
		MODELS_BLOCK='  "models": ['
		set -f
		for m in $MODELS_ARGS; do
			MODELS_BLOCK="$MODELS_BLOCK
    {\"id\": \"$m\"},"
		done
		set +f
		MODELS_BLOCK="${MODELS_BLOCK%,}
  ]"
		;;
	*)
		# A kept block is the member's, but it must still be a config
		# the daemon boots: no spawn-mode path entries — those name
		# guild-bundle layout this install does not have. Several ids
		# and per-model url keys are fine (#81's map): the daemon
		# groups the ids behind the one --engine-url and accepts a
		# model's own url beside them.
		# A repeated id inside the block is still a config the daemon
		# refuses at boot, so the id values are extracted and counted:
		# the block is flattened first — grep counts lines, and an id
		# split across a line boundary would otherwise be missed.
		seen=
		set -f
		for m in $(printf '%s\n' "$MODELS_BLOCK" | tr '\n\t' '  ' |
			grep -Eo '"id"[[:space:]]*:[[:space:]]*"[^"]*"' |
			sed 's/.*"id"[[:space:]]*:[[:space:]]*"//; s/"$//'); do
			for dup in $seen; do
				[ "$m" = "$dup" ] && die "$ENGINE_JSON repeats model id $m — one entry per id"
			done
			seen="$seen $m"
		done
		set +f
		case $MODELS_BLOCK in
		*'"path"'* | *'"port"'* | *'"source"'*)
			die "$ENGINE_JSON's models name local paths or ports — that is guild-built mode's shape; attach mode wants your engine's model ids"
			;;
		*'"parallel"'*)
			die "$ENGINE_JSON's models carry a parallel — attach slots are the engine's (#82): move parallel to the config's top level, beside url"
			;;
		esac
		;;
	esac
elif [ -f "$ENGINE_JSON" ] && grep -Eq '"url"[[:space:]]*:' "$ENGINE_JSON"; then
	die "$ENGINE_JSON is attach mode (a url key) — re-run with --engine-url to keep attaching; the bundle install would rewrite it into a config its models cannot boot"
fi

info "verified: signature + checksums pass — installing"

# ---------------------------------------------------------------- install
if [ -z "$INSTALL_ROOT" ] && [ "$(id -u)" != 0 ]; then
	command -v sudo >/dev/null 2>&1 || die "root is needed to install — run under sudo, or as root"
	SUDO=sudo
fi

ENGINE_DIR=""
[ "$ENGINE_MODE" = bundle ] && ENGINE_DIR="$INSTALL_ROOT$STATE_DIR/engines"
$SUDO mkdir -p "$INSTALL_ROOT/usr/local/bin" "$INSTALL_ROOT$ETC_DIR" \
	"$INSTALL_ROOT$STATE_DIR" $ENGINE_DIR "$INSTALL_ROOT$UNIT_DIR"

# Swap the bundle: the new build directory is REPLACED, not merged
# (tar over an existing dir would leave stale members of an older
# layout beside the new ones — exactly what happens when this
# installer's own layout change lands on an existing b<build> dir),
# then the older build directories go away (the new engine.json
# points at the new one; a half-updated disk never names two live
# engines). The engines directory is entirely the release channel's
# product — the member's models live in models/ — so a clean
# replace never discards member state. Attach mode installs no
# bundle: the engines directory stays the release channel's product,
# and nothing in it names a live engine.
if [ "$ENGINE_MODE" = bundle ]; then
	$SUDO rm -rf "$INSTALL_ROOT$STATE_DIR/engines/$ENGINE_BACKEND-b$ENGINE_BUILD"
	$SUDO tar -xzf "$tmp/$ENGINE_FILE" -C "$INSTALL_ROOT$STATE_DIR/engines"
	for old in "$INSTALL_ROOT$STATE_DIR/engines/$ENGINE_BACKEND"-b*; do
		[ "$old" = "$INSTALL_ROOT$STATE_DIR/engines/$ENGINE_BACKEND-b$ENGINE_BUILD" ] && continue
		[ -d "$old" ] && $SUDO rm -rf "$old"
	done
fi
$SUDO install -m 755 "$tmp/beadle" "$INSTALL_ROOT$BIN"
$SUDO install -m 644 "$tmp/guild.pub" "$INSTALL_ROOT$ETC_DIR/guild.pub"

# The engine config: command mode's identity and command follow the
# installed bundle; attach mode's identity resolves above and the URL
# is the member's own. MODELS_BLOCK was settled by the pre-install
# shape check (an existing config's models block, or the fresh one).
# Command mode execs the wrapper (bin/llama-server-run), which
# launches the engine through the bundle's own loader and libc — the
# host's glibc never enters the process (issue #64).
if [ "$ENGINE_MODE" = attach ]; then
	{
		echo '{'
		echo '  "identity": "'"$RESOLVED_IDENTITY"'",'
		echo '  "url": "'"$ENGINE_URL"'",'
		if [ -n "$EXISTING_PARALLEL" ]; then
			echo '  "parallel": '"$EXISTING_PARALLEL"','
		fi
		printf '%s\n' "$MODELS_BLOCK"
		echo '}'
	} >"$tmp/engine.json"
else
	{
		echo '{'
		echo '  "identity": "llama.cpp b'"$ENGINE_BUILD"'",'
		echo '  "command": ["'"$STATE_DIR"'/engines/'"$ENGINE_BACKEND-b$ENGINE_BUILD"'/bin/llama-server-run"],'
		printf '%s\n' "$MODELS_BLOCK"
		echo '}'
	} >"$tmp/engine.json"
fi
$SUDO install -m 644 "$tmp/engine.json" "$ENGINE_JSON"

# The dedicated unprivileged user and the unit (DESIGN: root is
# needed once, at install; the running beadle never has it). The
# unit file is staged wherever the service will be set up, and only
# there: --no-service leaves /etc/systemd alone entirely.
SKIP_SERVICE=0
[ -n "$INSTALL_ROOT" ] && SKIP_SERVICE=1
[ "$NO_SERVICE" = 1 ] && SKIP_SERVICE=1
WRITE_UNIT=1
[ "$NO_SERVICE" = 1 ] && WRITE_UNIT=0
HAD_UNIT=0
if [ "$WRITE_UNIT" = 1 ] && [ -f "$INSTALL_ROOT$UNIT_FILE" ]; then
	HAD_UNIT=1
fi

if [ "$SKIP_SERVICE" = 0 ]; then
	NOLOGIN=/usr/sbin/nologin
	[ -x "$NOLOGIN" ] || NOLOGIN=/sbin/nologin
	id -u "$USER_NAME" >/dev/null 2>&1 || $SUDO useradd --system \
		--home-dir "$STATE_DIR" --shell "$NOLOGIN" "$USER_NAME" ||
		die "cannot create the $USER_NAME system user"
	$SUDO chown -R "$USER_NAME:$USER_NAME" "$INSTALL_ROOT$STATE_DIR"
fi

{
	echo "[Unit]"
	echo "Description=inferguild beadle (the guild node agent)"
	echo "After=network-online.target"
	echo "Wants=network-online.target"
	echo ""
	echo "[Service]"
	echo "Type=simple"
	# The unit's shape is identical in every mode: the dedicated
	# unprivileged user runs the beadle in production, and an
	# INSTALL_ROOT copy is a fixture, never a booted unit.
	echo "User=$USER_NAME"
	echo "Group=$USER_NAME"
	echo "ExecStart=$BIN -guildhall $NODE_URL -state $STATE_DIR -engine $STATE_DIR/engine.json -catalog-key $ETC_DIR/guild.pub"
	echo "Restart=always"
	echo "RestartSec=5"
	echo "# RAM-only privacy, kernel-enforced (docs/DESIGN.md: beadle distribution)"
	echo "NoNewPrivileges=true"
	echo "ProtectSystem=strict"
	echo "ProtectHome=true"
	echo "ReadWritePaths=$STATE_DIR"
	echo "PrivateTmp=true"
	echo ""
	echo "[Install]"
	echo "WantedBy=multi-user.target"
} >"$tmp/unit"
if [ "$WRITE_UNIT" = 1 ]; then
	$SUDO install -m 644 "$tmp/unit" "$INSTALL_ROOT$UNIT_FILE"
fi

if [ "$SKIP_SERVICE" = 0 ]; then
	$SUDO systemctl daemon-reload
	if [ "$HAD_UNIT" = 1 ]; then
		$SUDO systemctl restart "$SERVICE"
	else
		$SUDO systemctl enable --now "$SERVICE"
	fi
	info "service $SERVICE is enabled — logs: journalctl -u $SERVICE -f"
	# The device flow's approval link, best effort: the fresh beadle
	# prints it into the journal within seconds of starting.
	sleep 3
	LINK=$($SUDO journalctl -u "$SERVICE" --no-pager -n 50 2>/dev/null |
		grep -m1 -oE 'https?://[^ ]*' || true)
	if [ -n "$LINK" ]; then
		info "approve this machine: open $LINK and press yes (you are already signed in)"
	else
		info "next: approve the machine from the link in the journal (journalctl -u $SERVICE -n 20)"
	fi
else
	info "not starting a service here — run it as the unit does:"
	info "  $BIN -guildhall $NODE_URL -state $STATE_DIR -engine $STATE_DIR/engine.json -catalog-key $ETC_DIR/guild.pub"
fi

info "done — the beadle is on the guild at $NODE_URL; pause it any time with: inferguild-beadle pause"
