#!/bin/sh
# guild.sh — the inferguild one-command installer (issue #54,
# attach-only since #110; the guild rename is #157).
#
#   curl -fsSL https://<guildhall>/guild.sh | sh
#
# The guildhall serves this script at /guild.sh with its own URL
# stamped in, so the piped form needs no argument. The script:
#
#   1. prints what it will do and asks first (from /dev/tty — stdin
#      is the script itself under `curl | sh`)
#   2. downloads the guild binary for this platform, the signed
#      SHA256SUMS and its guild-key signature, and verifies all of
#      it BEFORE anything is installed; a tampered artifact aborts
#      with nothing changed
#   3. installs the binary and the pinned public key, writes the
#      attach-mode engine config (keeping an existing config's
#      models), then sets the system service up: Linux gets the
#      guild system user and the guild systemd unit (which runs
#      `guild serve`, #157) (`systemctl enable --now`), macOS gets
#      the same dedicated user via dscl and a LaunchDaemon under
#      /Library/LaunchDaemons (`launchctl bootstrap system`). The
#      serving machine is a node — the role word, not a second
#      command.
#
# Platforms: linux/amd64, linux/arm64, darwin/arm64 (#107). An
# Apple Silicon Mac attaches its own engine — llama-server, Ollama,
# oMLX. Intel Macs get no serving mode: the guild's engines build
# for aarch64-darwin only, and attach mode would be a second
# unsupported shape to package and test. (A consumer install — the
# member verbs alone — builds anywhere Go builds; #157.)
#
# There is no engine bundle: the guild meters an engine you run
# (#110) — llama-server, vLLM, Radiance, Ollama, oMLX, llama-swap.
# The engine stays yours; the daemon dials the guildhall and offers
# its idle hours.
#
# Re-running the script updates in place: the binary is swapped, the
# token, settings, and models stay (DESIGN "Updates by re-running
# the script").
#
# Options:
#   --yes          skip the confirmation (CI, automation)
#   --no-service   install files but leave the service alone (no
#                  unit staged, nothing started)
#   -h, --help     this text
#   [URL]          the guildhall's base URL (default: the hall that
#                  served this script)
#
# The engine — required on a fresh install:
#   --engine-url URL      the engine's base URL (http or https)
#   --engine-identity S   the engine's identity string (default: an
#                         existing config's identity, else "attached")
#   --model ID            a model your engine serves (repeatable:
#                         one entry per id, #81; an existing config's
#                         models are kept). Each --model opens an
#                         intake group the four fact flags fill until
#                         the next --model: the daemon refuses an
#                         id-only model (#147).
#   --container FMT       the catalog format the engine loads:
#                         gguf, rad, safetensors, exl2, exl3, nvfp4
#   --path DIR            the directory the container lies in
#   --quant WORD          the quantization the engine serves
#   --context N           the context window the engine serves
#
# Models and the catalog: every --model needs its four facts —
# container, path, quant, context (#147's byte floor; the daemon
# refuses an id-only config, so one is never written). The guild's
# setup verbs collect and check them: probe, locate, check, write,
# schema, each printing JSON, each exiting nonzero on failure —
# run them from the release tarball before installing, or from
# /usr/local/bin afterwards. The whole intake is agent-friendly:
# this script is idempotent (a re-run updates in place), narrates
# on stderr, and prints one JSON result on stdout when it succeeds.
# The canonical walkthrough lives at <guildhall>/guild-recipe.
#
# Test seams (documented, for the lane and CI):
#   GUILD_INSTALL_ROOT=<dir>    install under this root instead of /
#                               (no sudo, no useradd, no systemctl)
set -eu

PROG=guild.sh
SERVICE=guild
USER_NAME=guild
BIN=/usr/local/bin/guild
ETC_DIR=/etc/inferguild

INSTALL_ROOT=${GUILD_INSTALL_ROOT:-}
ASSUME_YES=0
NO_SERVICE=0
GUILDHALL=${GUILDHALL:-__GUILDHALL_URL__}
SUDO=""
ENGINE_URL=
ENGINE_IDENTITY_GIVEN=

# The model intake's state (#147): each --model opens a group the
# four fact flags fill until the next --model or the end of the
# arguments. Sealed groups land in MODELS as one tab-separated
# record per line — a path may carry spaces, so the records are
# never word-split, only field-split on the tab. NL is a literal
# newline (command substitution strips trailing ones) and TAB a
# literal tab.
NL='
'
TAB='	'
CUR_ID=""
CUR_CONTAINER=""
CUR_PATH=""
CUR_QUANT=""
CUR_CONTEXT=""
MODELS=""

die() { echo "$PROG: $*" >&2; exit 1; }
info() { echo "$PROG: $*" >&2; }

# json_escape makes a string safe inside a JSON string literal: the
# backslash and the quote, escaped in that order. Every value the
# result JSON carries is either installer-generated (URLs, versions)
# or operator-supplied paths — none may inject a structure.
json_escape() { # <string>
	printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\\\"/g'
}

# printable_ascii prints the count of bytes outside printable ASCII
# in its argument: 0 means clean. The count, not a -z test on the
# residue — command substitution strips trailing newlines, so a
# lone-newline string would look clean to an emptiness check.
# Defined early: the argument loop below calls it while parsing.
printable_ascii() { # <string>
	printf '%s' "$1" | LC_ALL=C tr -d '\40-\176' | wc -c
}

# flush_model seals the current --model group: a model the arguments
# started must leave with the whole intake (#147). Byte validation
# is the trust floor, so an id alone is not a config the daemon
# boots, and a draft (#119) is measurements — a fact the config
# does not state is a draft the proposal lane never sends.
flush_model() {
	[ -n "$CUR_ID" ] || return 0
	[ -n "$CUR_CONTAINER" ] || die "--model $CUR_ID needs --container FORMAT — byte validation is the trust floor (#147): the declared rung is not produced at launch"
	[ -n "$CUR_PATH" ] || die "--model $CUR_ID needs --path DIR — name the directory the container lies in"
	[ -n "$CUR_QUANT" ] || die "--model $CUR_ID needs --quant WORD — the quantization the engine serves (a draft is measurements, #119)"
	[ -n "$CUR_CONTEXT" ] || die "--model $CUR_ID needs --context N — the context window the engine serves"
	case $CUR_CONTAINER in
	gguf | rad | safetensors | exl2 | exl3 | nvfp4) ;;
	*) die "--container must be one of gguf, rad, safetensors, exl2, exl3, nvfp4 — got: $CUR_CONTAINER" ;;
	esac
	case $CUR_PATH in
	*'"'* | *'\\'* | *"$TAB"* | *"$NL"*)
		die "--path must not contain quotes, backslashes, or line breaks: $CUR_PATH"
		;;
	esac
	[ "$(printable_ascii "$CUR_PATH")" -eq 0 ] || die "--path must be printable ASCII: $CUR_PATH"
	case $CUR_PATH in
	/*) ;;
	*)
		die "--path must be absolute — the daemon runs with no working directory, so a relative path would resolve against /: $CUR_PATH"
		;;
	esac
	case $CUR_QUANT in
	*[[:space:]]* | *'"'* | *'\\'*)
		die "--quant must be one word without quotes or backslashes: $CUR_QUANT"
		;;
	esac
	[ "$(printable_ascii "$CUR_QUANT")" -eq 0 ] || die "--quant must be printable ASCII: $CUR_QUANT"
	case $CUR_CONTEXT in
	"" | *[!0-9]* | 0 | 0[0-9]*)
		die "--context must be a token count without a leading zero: $CUR_CONTEXT"
		;;
	esac
	MODELS="$MODELS$CUR_ID$TAB$CUR_CONTAINER$TAB$CUR_PATH$TAB$CUR_QUANT$TAB$CUR_CONTEXT$NL"
	CUR_ID=""
	CUR_CONTAINER=""
	CUR_PATH=""
	CUR_QUANT=""
	CUR_CONTEXT=""
}

usage() {
	echo "usage: sh $PROG [--yes] [--no-service] --engine-url URL" \
		"[--engine-identity S] --model ID --container FMT --path DIR" \
		"--quant WORD --context N [--model ID ...] [https://guildhall-url]" >&2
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
		# The duplicate check runs before the previous group seals: a
		# repeated id is a usage error, not an intake gap.
		[ "$2" = "$CUR_ID" ] && die "--model repeats $2 — one entry per id"
		case "$NL$MODELS" in
		*"$NL$2$TAB"*) die "--model repeats $2 — one entry per id" ;;
		esac
		flush_model
		CUR_ID=$2
		shift
		;;
	--container)
		[ -n "$CUR_ID" ] || die "--container follows its --model — declare the model first"
		[ $# -ge 2 ] || die "--container needs a format"
		[ -n "$2" ] || die "--container needs a non-empty format"
		CUR_CONTAINER=$2
		shift
		;;
	--path)
		[ -n "$CUR_ID" ] || die "--path follows its --model — declare the model first"
		[ $# -ge 2 ] || die "--path needs a directory"
		[ -n "$2" ] || die "--path needs a non-empty directory"
		CUR_PATH=$2
		shift
		;;
	--quant)
		[ -n "$CUR_ID" ] || die "--quant follows its --model — declare the model first"
		[ $# -ge 2 ] || die "--quant needs a word"
		[ -n "$2" ] || die "--quant needs a non-empty word"
		CUR_QUANT=$2
		shift
		;;
	--context)
		[ -n "$CUR_ID" ] || die "--context follows its --model — declare the model first"
		[ $# -ge 2 ] || die "--context needs a token count"
		[ -n "$2" ] || die "--context needs a non-empty token count"
		CUR_CONTEXT=$2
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
# The URL is embedded verbatim in the generated service file and in
# every fetch path: it gets the same charset the hall's own stamp
# site enforces (release.go SafeOrigin). Anything else is refused,
# not interpolated — a crafted URL cannot smuggle XML keys into the
# root-owned LaunchDaemon or shell into the unit.
case $GUILDHALL in
*[!A-Za-z0-9.:/_+-]*) die "the guildhall URL must be plain ASCII — letters, digits, and . : / _ + - only; nothing was changed" ;;
esac
case ${GUILDHALL%%://*} in
https) WS_SCHEME=wss ;;
*) WS_SCHEME=ws ;;
esac
NODE_URL="$WS_SCHEME://${GUILDHALL#*://}/node"

# The engine is the whole point (#110): the guild meters one you
# run. Attach-only means --engine-url is not a mode switch — it is
# the install.
case $ENGINE_URL in
http://* | https://*) ;;
*)
	usage
	die "--engine-url URL is required — attach-only (#110): the guild meters an engine you run, it never installs one; point it at your llama-server, vLLM, Radiance, Ollama, or oMLX"
	;;
esac
ENGINE_URL=${ENGINE_URL%/}
[ -n "${ENGINE_URL#*://}" ] || die "--engine-url needs a host: $ENGINE_URL"
[ "$(printable_ascii "$ENGINE_URL")" -eq 0 ] || die "--engine-url must be printable ASCII"
# The URL pairing checked, the last --model's group can seal: from
# here a started model must leave with its whole intake.
flush_model
if [ -n "$ENGINE_IDENTITY_GIVEN" ]; then
	case $ENGINE_IDENTITY_GIVEN in
	*'"'* | *'\\'*) die "--engine-identity must not contain quotes or backslashes" ;;
	esac
	[ "$(printable_ascii "$ENGINE_IDENTITY_GIVEN")" -eq 0 ] || die "--engine-identity must be printable ASCII"
fi

# ---------------------------------------------------------------- deps
for cmd in tar openssl awk sed grep mktemp id uname; do
	command -v "$cmd" >/dev/null 2>&1 || die "$cmd is required to install and verify the download"
done
if command -v sha256sum >/dev/null 2>&1; then
	: # GNU coreutils, Linux
elif command -v shasum >/dev/null 2>&1; then
	# macOS ships shasum, not sha256sum — same output format (hex,
	# two spaces, name), same -c check.
	sha256sum() { shasum -a 256 "$@"; }
else
	die "sha256sum (or shasum) is required to verify the download"
fi
if command -v curl >/dev/null 2>&1; then
	fetch() { curl -fsSL "$1" -o "$2"; }
elif command -v wget >/dev/null 2>&1; then
	fetch() { wget -qO "$2" "$1"; }
else
	die "curl or wget is required to download the release"
fi

# ------------------------------------------------------------- platform
# The tarball the release channel serves is guild-<goos>-<goarch>,
# so uname's answer maps to the Go names. darwin is arm64 only
# (#107): an Intel Mac is refused with the reason, not a failure
# deep in the download.
case $(uname -s) in
Linux) GOOS=linux ;;
Darwin) GOOS=darwin ;;
*) die "no guild bundle for $(uname -s) — the guild serves Linux and Apple Silicon Macs; nothing was changed" ;;
esac
case $(uname -m) in
x86_64) GOARCH=amd64 ;;
aarch64 | arm64) GOARCH=arm64 ;;
*) die "no guild bundle for $(uname -m) — the guild serves amd64 and arm64; nothing was changed" ;;
esac
if [ "$GOOS" = darwin ] && [ "$GOARCH" != arm64 ]; then
	die "Intel Macs get no serving mode — attach mode on a Mac wants Apple Silicon (the guild's engines build for aarch64-darwin only); nothing was changed"
fi
GUILD_FILE="guild-$GOOS-$GOARCH.tar.gz"

# The paths. macOS's state lives where the OS puts application
# support and the service file in LaunchDaemons (DESIGN "Daemon
# distribution"); Linux keeps the FHS paths and systemd's.
case $GOOS in
darwin)
	STATE_DIR="/Library/Application Support/inferguild"
	UNIT_DIR=/Library/LaunchDaemons
	UNIT_FILE="$UNIT_DIR/$SERVICE.plist"
	;;
*)
	STATE_DIR=/var/lib/inferguild
	UNIT_DIR=/etc/systemd/system
	UNIT_FILE="$UNIT_DIR/$SERVICE.service"
	;;
esac

tmp=$(mktemp -d "${TMPDIR:-/tmp}/$PROG.XXXXXXXXXX")
cleanup() { rm -rf "$tmp"; }
trap cleanup EXIT

# verify_sums_sig checks the guild's signature over the sums, and
# says which failure it hit: a rejected signature is a trust event,
# a too-old openssl is a tooling gap — the two must not share a
# message. ed25519_capable probes exactly what verification needs
# (genpkey ED25519 exists wherever pkeyutl speaks raw ed25519 —
# LibreSSL 3.4 and up, any OpenSSL 3). Stock macOS ships LibreSSL
# older than that, so an Apple Silicon install without Homebrew's
# openssl@3 gets told how to fix it instead of being told the
# download is the guild's.
ed25519_capable() { # <openssl-path>
	"$1" genpkey -algorithm ED25519 >/dev/null 2>&1
}
verify_sums_sig() { # <key> <sums> <sig>
	if openssl pkeyutl -verify -pubin -inkey "$1" -rawin -in "$2" -sigfile "$3" >/dev/null 2>&1; then
		return 0
	fi
	alt=""
	if [ "$GOOS" = darwin ]; then
		if [ -x /opt/homebrew/opt/openssl@3/bin/openssl ]; then
			alt=/opt/homebrew/opt/openssl@3/bin/openssl
		elif command -v brew >/dev/null 2>&1; then
			alt="$(brew --prefix openssl@3 2>/dev/null)/bin/openssl"
			[ -x "$alt" ] || alt=""
		fi
		if [ -n "$alt" ] && ed25519_capable "$alt"; then
			if "$alt" pkeyutl -verify -pubin -inkey "$1" -rawin -in "$2" -sigfile "$3" >/dev/null 2>&1; then
				return 0
			fi
			# A capable openssl looked at the bytes and refused
			# them: the tamper path.
			return 1
		fi
	fi
	ed25519_capable openssl ||
		die "this machine's openssl has no ed25519 support — it cannot verify the guild's signature; on macOS install Homebrew's openssl@3 and re-run: brew install openssl@3"
	return 1
}

fetch_to() { # <remote-file> <local-name>
	fetch "$GUILDHALL/release/$1" "$tmp/$2" || die "cannot download $GUILDHALL/release/$1 — is the guildhall up?"
	[ -s "$tmp/$2" ] || die "$GUILDHALL/release/$1 came back empty"
}

# The signed sums are the index: every artifact this hall serves is
# one of its lines.
fetch_to SHA256SUMS SHA256SUMS
fetch_to SHA256SUMS.sig SHA256SUMS.sig
fetch_to guild-engine-signing.pub guild.pub

sums_line() { # <exact-file-name> — the sums line for one artifact
	awk -v f="$1" '$2 == f && substr($0, 65, 2) == "  " {print; found=1; exit} END {exit !found}' "$tmp/SHA256SUMS"
}

sums_line "$GUILD_FILE" >/dev/null 2>&1 ||
	die "the guildhall serves no guild for $GOOS/$GOARCH yet ($GUILD_FILE missing from its release set)"
fetch_to guild.version guild.version
GUILD_VER=$(head -n1 "$tmp/guild.version")

MODE="system service ($SERVICE, enabled at boot)"
[ "$NO_SERVICE" = 1 ] && MODE="files only (--no-service: no service file staged, nothing started)"
if [ -n "$INSTALL_ROOT" ]; then
	MODE="files only (GUILD_INSTALL_ROOT: no user, no service)"
	[ "$GOOS" = darwin ] && MODE="files only (GUILD_INSTALL_ROOT: no user, no launchd service)"
fi

info "this will:"
info "  1. verify the download against the guild's signed SHA256SUMS (openssl, sha256)"
info "  2. install the guild binary to $BIN"
info "  3. attach to your engine at $ENGINE_URL — no bundle installed, your engine stays yours"
info "  4. pin the guild's public key at $ETC_DIR/guild.pub"
info "  5. write $STATE_DIR/engine.json (an existing one keeps its models)"
info "  6. set it up as a $MODE"
info "the daemon dials out only (like a browser) — it never opens a port; the guild's work pauses when yours needs the GPU (guild pause)"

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
fetch_to "$GUILD_FILE" "$GUILD_FILE"

verify_sums_sig "$tmp/guild.pub" "$tmp/SHA256SUMS" "$tmp/SHA256SUMS.sig" ||
	die "the guild's signature over SHA256SUMS does NOT verify — the download is not the guild's; refusing (nothing was installed)"

: >"$tmp/verified.sums"
line=$(sums_line "$GUILD_FILE") || die "$GUILD_FILE is not in the signed SHA256SUMS — refusing"
printf '%s\n' "$line" >>"$tmp/verified.sums"
# The version stamp is metadata CI pins too when the set was signed
# by a current engine-sign.sh; older sets may not list it. One is
# already in $tmp (fetched for the plan) — reuse it rather than
# refetching, so the displayed version and the verified one are the
# same bytes.
line=$(sums_line "guild.version") || line=""
if [ -n "$line" ]; then
	printf '%s\n' "$line" >>"$tmp/verified.sums"
fi
(cd "$tmp" && sha256sum -c verified.sums >/dev/null 2>&1) ||
	die "an artifact's checksum does not match the signed SHA256SUMS — the download is corrupted or tampered; refusing (nothing was installed)"

# The pre-existing guild, now that the download is proven — the
# update story's "old" side. The rename (#157) means an old install
# may carry the pre-rename binary (it answered `beadle -version`, a
# flag that no longer exists), so the probe uses the current shape
# and an old binary simply reports nothing — the migration below
# owns that case.
OLD_VER=""
if [ -x "$INSTALL_ROOT$BIN" ]; then
	OLD_VER=$("$INSTALL_ROOT$BIN" serve -version 2>/dev/null | awk '{print $2}') || OLD_VER=""
fi
if [ -n "$OLD_VER" ]; then
	info "updating: guild $OLD_VER -> $GUILD_VER on $GOOS/$GOARCH"
else
	info "installing: guild $GUILD_VER on $GOOS/$GOARCH"
fi
info "engine: attach mode — the daemon points at $ENGINE_URL"
tar -xzf "$tmp/$GUILD_FILE" -C "$tmp"
[ -f "$tmp/guild" ] || die "the guild archive does not contain the guild binary — refusing"

# The engine config's shape is checked BEFORE anything on disk is
# touched: a non-conforming existing config aborts here, with the
# old binary intact (the config is the one file this installer
# shares with the member's own edits).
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
	# file, above the models block.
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

# The config's three facts resolve here: the identity (the flag,
# else the existing config's, else the default), the models (an
# existing config's block wins; a fresh one is built from the
# --model flags and must not be empty), and the URL itself.
RESOLVED_IDENTITY=""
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
	[ -n "$MODELS" ] || die "attach mode needs at least one model your engine serves — add --model ID with its --container, --path, --quant, and --context (#147)"
	# The records are already complete (flush_model sealed each) and
	# dup-free (the --model handler refused repeats), so the fresh
	# block is one fully-fact entry per record — a config the daemon
	# boots. Never an id-only entry: byte validation is the trust
	# floor (#147).
	MODELS_BLOCK='  "models": ['
	rest=$MODELS
	while [ -n "$rest" ]; do
		rec=${rest%%"$NL"*}
		case $rest in
		*"$NL"*) rest=${rest#*"$NL"} ;;
		*) rest="" ;;
		esac
		rid=${rec%%"$TAB"*}
		rem=${rec#*"$TAB"}
		rcont=${rem%%"$TAB"*}
		rem=${rem#*"$TAB"}
		rpath=${rem%%"$TAB"*}
		rem=${rem#*"$TAB"}
		rquant=${rem%%"$TAB"*}
		rctx=${rem#*"$TAB"}
		MODELS_BLOCK="$MODELS_BLOCK
    {\"id\": \"$rid\", \"container\": \"$rcont\", \"path\": \"$rpath\","
		MODELS_BLOCK="$MODELS_BLOCK \"quant\": \"$rquant\", \"context\": $rctx},"
	done
	MODELS_BLOCK="${MODELS_BLOCK%,}
  ]"
	;;
*)
	# A kept block is the member's, but it must still be a config
	# the daemon boots: no spawn-era keys — path, port, and source
	# named guild-bundle layout that no longer exists (#110). Several
	# ids and per-model url keys are fine (#81's map): the daemon
	# groups the ids behind the one --engine-url and accepts a
	# model's own url beside them. A repeated id inside the block is
	# still a config the daemon refuses at boot, so the id values
	# are extracted and counted: the block is flattened first — grep
	# counts lines, and an id split across a line boundary would
	# otherwise be missed.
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
	*'"port"'* | *'"source"'* | *'"command"'*)
		die "$ENGINE_JSON's models name ports, sources, or a command — that is the retired spawn mode's shape (#110); attach mode wants your engine's model ids (a container's path is fine, #89)"
		;;
	*'"parallel"'*)
		die "$ENGINE_JSON's models carry a parallel — attach slots are the engine's (#82): move parallel to the config's top level, beside url"
		;;
	esac
	# The retired shapes said, the current floor says: the id-only
	# shape joins them (#147). A block with fewer containers than ids
	# has a model the daemon refuses at boot — say so here, where the
	# fix is a hand edit and a re-run, not a crash loop.
	case $MODELS_BLOCK in
	*'"container"'*) ;;
	*)
		die "$ENGINE_JSON's models name no container — byte validation is the trust floor (#147): add container and path to every model, or the daemon refuses the config at boot"
		;;
	esac
	n_ids=$(printf '%s\n' "$MODELS_BLOCK" | tr '\n\t' '  ' |
		grep -Eo '"id"[[:space:]]*:' | wc -l)
	n_conts=$(printf '%s\n' "$MODELS_BLOCK" | tr '\n\t' '  ' |
		grep -Eo '"container"[[:space:]]*:' | wc -l)
	if [ "$n_conts" -lt "$n_ids" ]; then
		die "$ENGINE_JSON has models without a container — byte validation is the trust floor (#147): every model needs container and path; the daemon refuses the config at boot"
	fi
	;;
esac

info "verified: signature + checksums pass — installing"

# ---------------------------------------------------------------- install
if [ -z "$INSTALL_ROOT" ] && [ "$(id -u)" != 0 ]; then
	command -v sudo >/dev/null 2>&1 || die "root is needed to install — run under sudo, or as root"
	SUDO=sudo
fi

$SUDO mkdir -p "$INSTALL_ROOT/usr/local/bin" "$INSTALL_ROOT$ETC_DIR" \
	"$INSTALL_ROOT$STATE_DIR" "$INSTALL_ROOT$UNIT_DIR"

if [ "$GOOS" = darwin ] && [ -x "$INSTALL_ROOT$BIN" ]; then
	# The update path, macOS shape: an old daemon may hold $BIN
	# mapped, macOS returns no ETXTBSY, and a Go binary rewritten in
	# place loses its code signature — every later exec dies
	# (SIGKILL from the code-signing gate), KeepAlive turns that
	# into a crash loop. Fresh bytes under a new name, then one
	# rename over the target: atomic, and the running daemon keeps
	# the old vnode until the service is reloaded below.
	$SUDO install -m 755 "$tmp/guild" "$INSTALL_ROOT$BIN.new" ||
		die "cannot stage the new guild binary"
	$SUDO mv -f "$INSTALL_ROOT$BIN.new" "$INSTALL_ROOT$BIN" ||
		die "cannot swap the guild binary ($BIN.new is left in place; remove it and re-run)"
else
	$SUDO install -m 755 "$tmp/guild" "$INSTALL_ROOT$BIN"
fi
$SUDO install -m 644 "$tmp/guild.pub" "$INSTALL_ROOT$ETC_DIR/guild.pub"

# The engine config: attach mode's identity resolves above and the
# URL is the member's own. MODELS_BLOCK was settled by the pre-install
# shape check (an existing config's models block, or the fresh one).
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
$SUDO install -m 644 "$tmp/engine.json" "$ENGINE_JSON"

# The dedicated unprivileged user and the unit (DESIGN: root is
# needed once, at install; the running daemon never has it). The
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

# The #157 rename's migration: installs made before the rename ran
# as the inferguild-beadle user under the inferguild-beadle unit,
# with the binary at /usr/local/bin/inferguild-beadle. Re-running
# this script must replace that install, not add a second one — an
# old daemon left running beside the new one dials the guildhall
# twice from one GPU, and the chown below would strip its access to
# node.json. So: stop and disable the old unit, bootout the old
# LaunchDaemon, remove the old binary and plist (the new one takes
# the state dir's engine.json and node.json untouched), and retire
# the old user. The service-control half runs only on a real
# machine; the file half runs under GUILD_INSTALL_ROOT too, where
# the installer tests pin it. Best effort with a loud line per
# step: an old install that cannot be fully retired leaves the new
# one working, and the message names what to remove by hand.
OLD_SERVICE=inferguild-beadle
OLD_BIN=/usr/local/bin/inferguild-beadle
OLD_USER=inferguild-beadle
migrate_note() { info "rename cleanup: $*"; }
ROOT_SUDO=""
[ -n "$INSTALL_ROOT" ] || ROOT_SUDO=$SUDO

if [ "$GOOS" = darwin ]; then
	# Gate on any trace of the old install, not only the user: an
	# operator who already removed the user but left the daemon or
	# plist still gets the cleanup.
	old_darwin_present=0
	if [ -z "$INSTALL_ROOT" ]; then
		dscl . -list /Users 2>/dev/null | grep -qx "$OLD_USER" && old_darwin_present=1
	fi
	[ -x "$INSTALL_ROOT$OLD_BIN" ] && old_darwin_present=1
	[ -f "$INSTALL_ROOT/Library/LaunchDaemons/guild.$OLD_SERVICE.plist" ] && old_darwin_present=1
	if [ "$old_darwin_present" = 1 ]; then
		if [ -z "$INSTALL_ROOT" ]; then
			$SUDO launchctl bootout "system/guild.$OLD_SERVICE" >/dev/null 2>&1 \
				|| migrate_note "no loaded guild.$OLD_SERVICE LaunchDaemon"
			migrate_note "the old '$OLD_USER' service user is retired — remove it by hand if you want: sudo dscl . -delete /Users/$OLD_USER"
		fi
		$ROOT_SUDO rm -f "$INSTALL_ROOT/Library/LaunchDaemons/guild.$OLD_SERVICE.plist" 2>/dev/null \
			|| migrate_note "could not remove the old LaunchDaemon plist"
		$ROOT_SUDO rm -f "$INSTALL_ROOT$OLD_BIN" \
			|| migrate_note "could not remove the old binary"
		migrate_note "replaced the pre-rename install (old binary and plist removed; the state dir, its node identity, and its engine config carry over)"
	fi
else
	if [ -z "$INSTALL_ROOT" ] && [ -f "/etc/systemd/system/$OLD_SERVICE.service" ]; then
		$SUDO systemctl stop "$OLD_SERVICE" >/dev/null 2>&1 || true
		$SUDO systemctl disable "$OLD_SERVICE" >/dev/null 2>&1 || true
		$SUDO rm -f "/etc/systemd/system/$OLD_SERVICE.service" \
			|| migrate_note "could not remove /etc/systemd/system/$OLD_SERVICE.service — disable it by hand"
		$SUDO systemctl daemon-reload >/dev/null 2>&1 \
			|| migrate_note "systemctl daemon-reload failed — run it by hand"
	fi
	if [ -x "$INSTALL_ROOT$OLD_BIN" ]; then
		$ROOT_SUDO rm -f "$INSTALL_ROOT$OLD_BIN" \
			|| migrate_note "could not remove the old binary"
		migrate_note "replaced the pre-rename install (old binary removed; the state dir, its node identity, and its engine config carry over)"
	fi
	if [ -z "$INSTALL_ROOT" ] && id -u "$OLD_USER" >/dev/null 2>&1; then
		migrate_note "the old '$OLD_USER' service user is retired — remove it by hand if you want: sudo userdel $OLD_USER"
	fi
fi

if [ "$SKIP_SERVICE" = 0 ]; then
	if [ "$GOOS" = darwin ]; then
		# The dedicated unprivileged user, macOS shape: a dscl
		# service user with no shell, no password, and a home at the
		# state dir. The ID lands in the 200–500 service band; the
		# first free one after the band's current max.
		if ! dscl . -list /Users 2>/dev/null | grep -qx "$USER_NAME"; then
			uid=$(dscl . -list /Users UniqueID 2>/dev/null | awk '$2 >= 200 && $2 < 500 && ($2 + 0) > m { m = $2 + 0 } END { print (m ? m + 1 : 200) }')
			# A full band would hand the new user an occupied ID
			# (dscl will not refuse it): refuse here instead.
			if [ -n "$(dscl . -search /Users UniqueID "$uid" 2>/dev/null)" ]; then
				die "no free user ID in the 200–500 service band for $USER_NAME — free one and re-run"
			fi
			if ! { $SUDO dscl . -create "/Users/$USER_NAME" &&
				$SUDO dscl . -create "/Users/$USER_NAME" UserShell /usr/bin/false &&
				$SUDO dscl . -create "/Users/$USER_NAME" RealName "inferguild guild" &&
				$SUDO dscl . -create "/Users/$USER_NAME" UniqueID "$uid" &&
				$SUDO dscl . -create "/Users/$USER_NAME" PrimaryGroupID 20 &&
				$SUDO dscl . -create "/Users/$USER_NAME" NFSHomeDirectory "$STATE_DIR" &&
				$SUDO dscl . -passwd "/Users/$USER_NAME" '*'; }; then
				# A half-created record would make every re-run skip
				# creation (the guard above checks existence only) and
				# die later in chown. Remove the partial record.
				$SUDO dscl . -delete "/Users/$USER_NAME" >/dev/null 2>&1 || true
				die "cannot create the $USER_NAME service user"
			fi
		fi
		$SUDO chown -R "$USER_NAME:staff" "$INSTALL_ROOT$STATE_DIR"
	else
		NOLOGIN=/usr/sbin/nologin
		[ -x "$NOLOGIN" ] || NOLOGIN=/sbin/nologin
		id -u "$USER_NAME" >/dev/null 2>&1 || $SUDO useradd --system \
			--home-dir "$STATE_DIR" --shell "$NOLOGIN" "$USER_NAME" ||
			die "cannot create the $USER_NAME system user"
		$SUDO chown -R "$USER_NAME:$USER_NAME" "$INSTALL_ROOT$STATE_DIR"
	fi
fi

if [ "$WRITE_UNIT" = 1 ]; then
	if [ "$GOOS" = darwin ]; then
		# The LaunchDaemon (DESIGN "Daemon distribution", phase 1's
		# macOS path): boots with nobody logged in, restarts on exit,
		# runs as the dedicated unprivileged user. The log lives in the
		# state dir — readable, and the approval link's home. printf
		# not echo: echo's backslash handling is shell-dependent, and
		# this text lands on root-writable files on member machines.
		{
			printf '%s\n' '<?xml version="1.0" encoding="UTF-8"?>'
			printf '%s\n' '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">'
			printf '%s\n' '<plist version="1.0">'
			printf '%s\n' '<dict>'
			printf '%s\n' '  <key>Label</key>'
			printf '%s\n' "  <string>$SERVICE</string>"
			printf '%s\n' '  <key>ProgramArguments</key>'
			printf '%s\n' '  <array>'
			printf '%s\n' "    <string>$BIN</string>"
			printf '%s\n' '    <string>serve</string>'
			printf '%s\n' '    <string>-guildhall</string>'
			printf '%s\n' "    <string>$NODE_URL</string>"
			printf '%s\n' '    <string>-state</string>'
			printf '%s\n' "    <string>$STATE_DIR</string>"
			printf '%s\n' '    <string>-engine</string>'
			printf '%s\n' "    <string>$STATE_DIR/engine.json</string>"
			printf '%s\n' '    <string>-catalog-key</string>'
			printf '%s\n' "    <string>$ETC_DIR/guild.pub</string>"
			printf '%s\n' '  </array>'
			printf '%s\n' '  <key>UserName</key>'
			printf '%s\n' "  <string>$USER_NAME</string>"
			printf '%s\n' '  <key>RunAtLoad</key>'
			printf '%s\n' '  <true/>'
			printf '%s\n' '  <key>KeepAlive</key>'
			printf '%s\n' '  <true/>'
			printf '%s\n' '  <key>ThrottleInterval</key>'
			printf '%s\n' '  <integer>5</integer>'
			printf '%s\n' '  <key>StandardOutPath</key>'
			printf '%s\n' "  <string>$STATE_DIR/guild.log</string>"
			printf '%s\n' '  <key>StandardErrorPath</key>'
			printf '%s\n' "  <string>$STATE_DIR/guild.log</string>"
			printf '%s\n' '</dict>'
			printf '%s\n' '</plist>'
		} >"$tmp/unit"
	else
		{
			echo "[Unit]"
			echo "Description=inferguild guild serve (the member machine as a node)"
			echo "After=network-online.target"
			echo "Wants=network-online.target"
			echo ""
			echo "[Service]"
			echo "Type=simple"
			# The dedicated unprivileged user runs the daemon in production,
			# and an INSTALL_ROOT copy is a fixture, never a booted unit.
			echo "User=$USER_NAME"
			echo "Group=$USER_NAME"
			echo "ExecStart=$BIN serve -guildhall $NODE_URL -state $STATE_DIR -engine $STATE_DIR/engine.json -catalog-key $ETC_DIR/guild.pub"
			echo "Restart=always"
			echo "RestartSec=5"
			echo "# RAM-only privacy, kernel-enforced (docs/DESIGN.md: guild distribution)"
			echo "NoNewPrivileges=true"
			echo "ProtectSystem=strict"
			echo "ProtectHome=true"
			echo "ReadWritePaths=$STATE_DIR"
			echo "PrivateTmp=true"
			echo ""
			echo "[Install]"
			echo "WantedBy=multi-user.target"
		} >"$tmp/unit"
	fi
	$SUDO install -m 644 "$tmp/unit" "$INSTALL_ROOT$UNIT_FILE"
fi

if [ "$SKIP_SERVICE" = 0 ]; then
	LINK=""
	if [ "$GOOS" = darwin ]; then
		# The log file exists before launchd hands the daemon its
		# stdout: the daemon runs unprivileged, and a launchd-created
		# file would be root's.
		$SUDO touch "$INSTALL_ROOT$STATE_DIR/guild.log" ||
			die "cannot create $STATE_DIR/guild.log"
		$SUDO chown "$USER_NAME:staff" "$INSTALL_ROOT$STATE_DIR/guild.log"
		# bootout first: bootstrap refuses an already-loaded label, and
		# a re-run must swap the running daemon (the restart path).
		$SUDO launchctl bootout "system/$SERVICE" >/dev/null 2>&1 || true
		$SUDO launchctl bootstrap system "$INSTALL_ROOT$UNIT_FILE" ||
			die "cannot load the $SERVICE LaunchDaemon (launchctl bootstrap failed) — it loads again at the next boot; diagnose: launchctl print system/$SERVICE"
		info "service $SERVICE is loaded — it starts at boot and restarts on exit"
		# The device flow's claim id, best effort: the fresh daemon
		# prints it into the log within seconds of starting. The tail,
		# not the head: the log is append-only across installs, and
		# the newest install's code is the one that is live.
		sleep 3
		LINK=$(tail -n 50 "$INSTALL_ROOT$STATE_DIR/guild.log" 2>/dev/null |
			grep -oE 'code [A-Z]{4}-[0-9]{4}' | cut -d' ' -f2 | tail -n1 || true)
		if [ -n "$LINK" ]; then
			info "approve this machine: 'guild link approve $LINK -hall $GUILDHALL' from a machine holding your member key ('guild link list' shows every machine asking)"
		else
			info "next: approve this machine from the code in the log (tail $STATE_DIR/guild.log): 'guild link approve <code> -hall $GUILDHALL'"
		fi
	else
		# Every systemctl call keeps stdout clean: the machine-
		# readable result (#148) is the only thing stdout carries,
		# and `systemctl enable` would otherwise print its symlink
		# line into it. Their human output rides stderr with the
		# rest of the narration.
		$SUDO systemctl daemon-reload >&2
		if [ "$HAD_UNIT" = 1 ]; then
			$SUDO systemctl restart "$SERVICE" >&2
		else
			$SUDO systemctl enable --now "$SERVICE" >&2
		fi
		info "service $SERVICE is enabled — logs: journalctl -u $SERVICE -f"
		# The device flow's claim id, best effort: the fresh daemon
		# prints it into the journal within seconds of starting.
		sleep 3
		LINK=$($SUDO journalctl -u "$SERVICE" --no-pager -n 50 2>/dev/null |
			grep -oE 'code [A-Z]{4}-[0-9]{4}' | cut -d' ' -f2 | tail -n1 || true)
		if [ -n "$LINK" ]; then
			info "approve this machine: 'guild link approve $LINK -hall $GUILDHALL' from a machine holding your member key ('guild link list' shows every machine asking)"
		else
			info "next: approve this machine from the code in the journal (journalctl -u $SERVICE -n 20): 'guild link approve <code> -hall $GUILDHALL'"
		fi
	fi
else
	info "not starting a service here — run it as the service does:"
	info "  $BIN serve -guildhall $NODE_URL -state \"$STATE_DIR\" -engine \"$STATE_DIR/engine.json\" -catalog-key $ETC_DIR/guild.pub"
fi

# The result (#148): one JSON object on stdout — the narration
# went to stderr, so the machine-readable contract is the only
# thing a piped stdout carries. awaiting_member is the one human
# step: the claim id of the link request (#158 — no approval URL
# exists). The agent hands the id to the member and stops there.
LINK=${LINK:-}
AWAITING=null
[ -n "$LINK" ] && AWAITING="\"$(json_escape "$LINK")\""
RESULT=$(printf '{"installed": true, "version": "%s", "guild": "%s", "engine_json": "%s", "state_dir": "%s", "guildhall": "%s", "node_url": "%s", "awaiting_member": %s}' \
	"$(json_escape "$GUILD_VER")" \
	"$(json_escape "$INSTALL_ROOT$BIN")" \
	"$(json_escape "$ENGINE_JSON")" \
	"$(json_escape "$INSTALL_ROOT$STATE_DIR")" \
	"$(json_escape "$GUILDHALL")" \
	"$(json_escape "$NODE_URL")" \
	"$AWAITING")
printf '%s\n' "$RESULT"

info "done — the daemon is on the guild at $NODE_URL; pause it any time with: guild pause"
