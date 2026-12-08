#!/usr/bin/env bash
# ctmgr installer — https://github.com/epiclabs-cc/ctmgr
#
# Downloads a ctmgr release, verifies it against the release's checksums.txt,
# installs the binary, and (unless told otherwise) wires up a service unit for
# whichever init system it finds (systemd or OpenRC).
#
# Security posture:
#   * Every downloaded artifact is checksum-verified (sha256, via the release's
#     checksums.txt) BEFORE anything is extracted or installed.
#   * Every remote call is `curl -fsSL` — fail loudly on HTTP errors, stay
#     silent, follow redirects; never show the transfer meter.
#   * Nothing downloaded is ever passed to `eval`. The archive is unpacked and
#     its `ctmgr` member is installed as a plain file; the unit files are
#     generated here, not fetched.
#   * The asset naming contract is GoReleaser's default: archives named
#     ctmgr_<version-without-v>_<os>_<arch>.tar.gz plus a checksums.txt at the
#     release root — the same contract .goreleaser.yaml and `ctmgr self-update`
#     rely on (see ADR-0011). Do not rename either without updating this script.
#
# Usage:
#   ./install.sh [--version <v>] [--user <name>] [--prefix <path>]
#                [--no-service] [--uninstall]
#
# Flags:
#   --version <v>    install a specific release tag (e.g. v0.2.1); default:
#                    the latest published release (GitHub API).
#   --user <name>    the operator user the service runs AS (the daemon reads
#                    that user's SSH keys and writes backups into their home).
#                    Default: $SUDO_USER when run via sudo, else prompted for
#                    (falling back to the current user when there is no tty).
#   --prefix <path>  install prefix, default /usr/local. The binary goes to
#                    <prefix>/bin/ctmgr. For root-free testing, service units
#                    follow the prefix too — see "Testing without root" below.
#   --no-service     binary only; skip service setup entirely.
#   --uninstall      remove the binary and the service unit (disabling the
#                    service first when running as root).
#
# Testing without root:
#   ./install.sh --prefix /tmp/ctmgr-test [--no-service]
#   installs to /tmp/ctmgr-test/bin/ctmgr. Unit paths follow a NON-DEFAULT
#   prefix: <prefix>/etc/systemd/system/ctmgr.service and
#   <prefix>/etc/init.d/ctmgr, and service activation commands are printed
#   instead of run — so the generated files can be inspected root-free.
#   With the DEFAULT prefix (/usr/local) the units go to the real locations
#   (/etc/systemd/system, /etc/init.d), because systemd and OpenRC do not
#   scan /usr/local/etc.

set -euo pipefail

REPO="epiclabs-cc/ctmgr"
DEFAULT_PREFIX="/usr/local"

WANT_VERSION=""
WANT_USER=""
PREFIX="$DEFAULT_PREFIX"
NO_SERVICE=0
UNINSTALL=0

log() { printf '%s\n' "$*"; }
die() { printf 'install.sh: %s\n' "$*" >&2; exit 1; }

usage() {
	cat <<'USAGE'
Usage: install.sh [OPTIONS]

Options:
  --version <v>    install a specific release tag (e.g. v0.2.1); default: the
                   latest published release (GitHub API)
  --user <name>    operator user the service runs AS (default: $SUDO_USER when
                   run via sudo, else prompted)
  --prefix <path>  install prefix (default /usr/local; binary at <prefix>/bin/ctmgr;
                   a non-default prefix also routes the service-unit paths)
  --no-service     binary only; skip service setup
  --uninstall      remove the binary and the service unit
  -h, --help       show this help

Downloads the release archive and checksums.txt from GitHub, verifies the
archive's sha256 BEFORE extracting, installs the binary, and (unless
--no-service) writes a systemd or OpenRC unit for the detected init system.
USAGE
	exit 0
}

# ---------------------------------------------------------------- arguments

while [ "$#" -gt 0 ]; do
	case "$1" in
		--version)
			[ "$#" -ge 2 ] || die "--version requires a value"
			WANT_VERSION="$2"; shift 2 ;;
		--user)
			[ "$#" -ge 2 ] || die "--user requires a value"
			WANT_USER="$2"; shift 2 ;;
		--prefix)
			[ "$#" -ge 2 ] || die "--prefix requires a value"
			PREFIX="$2"; shift 2 ;;
		--no-service) NO_SERVICE=1; shift ;;
		--uninstall)  UNINSTALL=1; shift ;;
		-h|--help)    usage ;;
		*) die "unknown argument: $1 (see --help)" ;;
	esac
done

case "$PREFIX" in
	/*) ;;
	*) die "--prefix must be an absolute path (got: $PREFIX)" ;;
esac

# ------------------------------------------------------------------- platform

OS="$(uname -s)"
[ "$OS" = "Linux" ] || die "unsupported OS: $OS (ctmgr release binaries are linux only)"

MACHINE="$(uname -m)"
case "$MACHINE" in
	x86_64)  ARCH="amd64" ;;
	aarch64) ARCH="arm64" ;;
	*) die "unsupported architecture: $MACHINE (install.sh supports x86_64 and aarch64; see https://github.com/$REPO/releases for other platforms)" ;;
esac

# ---------------------------------------------------------------- init system
# systemd: systemctl present AND the runtime check — a systemctl binary can
# exist on machines booted with something else; /run/systemd/system only
# exists when systemd PID 1 is actually running.
detect_init() {
	if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
		printf 'systemd'
	elif command -v rc-status >/dev/null 2>&1 || [ -x /sbin/openrc ]; then
		printf 'openrc'
	else
		printf 'unknown'
	fi
}
INIT="$(detect_init)"

# ------------------------------------------------------ unit/install locations
# The default prefix keeps the real system paths (systemd and OpenRC do not
# scan /usr/local/etc); a non-default prefix routes the units under itself so
# a root-free run can generate them for inspection.
if [ "$PREFIX" = "$DEFAULT_PREFIX" ]; then
	SYSTEMD_UNIT_DIR="/etc/systemd/system"
	OPENRC_INIT_DIR="/etc/init.d"
else
	SYSTEMD_UNIT_DIR="${PREFIX}/etc/systemd/system"
	OPENRC_INIT_DIR="${PREFIX}/etc/init.d"
fi
BIN_PATH="${PREFIX}/bin/ctmgr"
SYSTEMD_UNIT="${SYSTEMD_UNIT_DIR}/ctmgr.service"
OPENRC_SCRIPT="${OPENRC_INIT_DIR}/ctmgr"

# Root plus the default prefix → activation commands run for real; otherwise
# (non-root, or a test prefix) they are printed for the admin to run.
can_activate() {
	[ "$PREFIX" = "$DEFAULT_PREFIX" ] && [ "$(id -u)" -eq 0 ]
}

# ------------------------------------------------------------ operator user
# Service identity: --user > $SUDO_USER > prompt (falling back to the current
# user when there is no tty, e.g. in CI). ctmgr creates NO service user — the
# unit runs AS the operator user, so it reads their SSH keys and their config.
resolve_user() {
	if [ -n "$WANT_USER" ]; then
		OPERATOR_USER="$WANT_USER"
	elif [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != "root" ]; then
		OPERATOR_USER="$SUDO_USER"
		log "install.sh: using operator user '$OPERATOR_USER' (from \$SUDO_USER)"
	elif [ -t 0 ]; then
		printf 'Operator user the ctmgr service should run as: '
		read -r OPERATOR_USER
		[ -n "$OPERATOR_USER" ] || die "no user given (pass --user <name> to skip the prompt)"
	else
		OPERATOR_USER="$(id -un)"
		log "install.sh: no tty to prompt on; using operator user '$OPERATOR_USER' (override with --user)"
	fi
	# POSIX user-name guard: the value lands in unit files and shell commands.
	case "$OPERATOR_USER" in
		*[!A-Za-z0-9._-]*|[^A-Za-z0-9_]*)
			die "invalid user name: '$OPERATOR_USER'" ;;
	esac
}

operator_home() {
	# `|| true`: a missing user makes getent fail, and a failing command
	# substitution would abort under `set -e` before the caller's die().
	getent passwd "$1" 2>/dev/null | cut -d: -f6 || true
}

# ------------------------------------------------------------ version resolve
resolve_version() {
	VERSION="$WANT_VERSION"
	if [ -n "$VERSION" ]; then
		# Strip the leading v for asset naming (the v-less naming contract).
		VERSION="${VERSION#v}"
		return
	fi
	log "install.sh: looking up the latest release on GitHub…"
	# GITHUB_TOKEN (optional) raises the API rate limit; sent only to the API,
	# never on asset downloads — same policy as `ctmgr self-update`.
	API_ARGS=(-fsSL)
	[ -n "${GITHUB_TOKEN:-}" ] && API_ARGS+=(-H "Authorization: Bearer $GITHUB_TOKEN")
	JSON="$(curl "${API_ARGS[@]}" "https://api.github.com/repos/$REPO/releases/latest")" ||
		die "could not reach the GitHub API to resolve the latest release (network down, or rate-limited — retry, or pass --version <tag>)"
	# awk (not sed|head): awk exits right after the match, so the pipeline
	# can't die of a SIGPIPE under `set -o pipefail`.
	VERSION="$(printf '%s' "$JSON" | awk '
		/"tag_name": *"/ { sub(/^.*"tag_name": *"/, ""); sub(/".*/, ""); print; exit }')"
	[ -n "$VERSION" ] || die "could not parse the latest release tag from the GitHub API response"
	VERSION="${VERSION#v}"
	log "install.sh: latest release is v$VERSION"
}

# ------------------------------------------------------------------- uninstall

uninstall() {
	log "install.sh: uninstalling (binary: $BIN_PATH)"
	case "$INIT" in
		systemd)
			if can_activate; then
				systemctl disable --now ctmgr.service 2>/dev/null || true
				systemctl daemon-reload
			else
				log "install.sh: not root — run yourself: sudo systemctl disable --now ctmgr.service && sudo systemctl daemon-reload"
			fi
			if [ -e "$SYSTEMD_UNIT" ]; then
				rm -f "$SYSTEMD_UNIT"
				log "install.sh: removed $SYSTEMD_UNIT"
			fi
			;;
		openrc)
			if can_activate; then
				rc-service ctmgr stop 2>/dev/null || true
				rc-update del ctmgr default 2>/dev/null || true
			else
				log "install.sh: not root — run yourself: sudo rc-service ctmgr stop && sudo rc-update del ctmgr default"
			fi
			if [ -e "$OPENRC_SCRIPT" ]; then
				rm -f "$OPENRC_SCRIPT"
				log "install.sh: removed $OPENRC_SCRIPT"
			fi
			;;
		*)
			log "install.sh: unknown init system — nothing to disable; remove any unit you added by hand"
			;;
	esac
	if [ -e "$BIN_PATH" ]; then
		rm -f "$BIN_PATH"
		log "install.sh: removed $BIN_PATH"
	else
		log "install.sh: $BIN_PATH not present (nothing to remove)"
	fi
	log "install.sh: uninstall complete. The operator's data (~/.local/share/ctmgr, ~/.config/ctmgr, backups) was left untouched."
}

if [ "$UNINSTALL" -eq 1 ]; then
	uninstall
	exit 0
fi

# -------------------------------------------------------------------- install

resolve_version
ARCHIVE="ctmgr_${VERSION}_linux_${ARCH}.tar.gz"
BASE_URL="https://github.com/$REPO/releases/download/v${VERSION}"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

log "install.sh: downloading v$VERSION (linux/$ARCH)…"
curl -fsSL -o "$WORK/$ARCHIVE" "$BASE_URL/$ARCHIVE" ||
	die "download failed: $BASE_URL/$ARCHIVE"
curl -fsSL -o "$WORK/checksums.txt" "$BASE_URL/checksums.txt" ||
	die "download failed: $BASE_URL/checksums.txt"

# Verify BEFORE extracting — checksums.txt names every release asset, so pick
# exactly this archive's line and check it. Fails loudly; temps are cleaned by
# the EXIT trap.
cd "$WORK"
awk -v a="$ARCHIVE" '$2 == a { print }' checksums.txt | sha256sum -c - ||
	die "checksum verification FAILED for $ARCHIVE — refusing to extract (possible tampering or a broken download; temps discarded)"
log "install.sh: checksum OK ($ARCHIVE against checksums.txt)"

tar -xzf "$ARCHIVE" ctmgr ||
	die "could not extract the ctmgr binary from $ARCHIVE"
[ -f "$WORK/ctmgr" ] || die "$ARCHIVE did not contain a ctmgr binary"

install -Dm755 "$WORK/ctmgr" "$BIN_PATH" ||
	die "could not install the binary to $BIN_PATH (permissions?)"
log "install.sh: installed $BIN_PATH (v$VERSION)"

# ------------------------------------------------------------- service setup

if [ "$NO_SERVICE" -eq 1 ]; then
	log "install.sh: --no-service — skipping service setup"
	INIT="none"
elif [ "$INIT" = "unknown" ]; then
	log "install.sh: no systemd or OpenRC detected — installing the binary only."
	log "install.sh: run the daemon by hand as the operator user, e.g.:"
	log "  sudo -u <operator-user> $BIN_PATH serve"
	log "install.sh: or wire a unit yourself following docs/deployment.md."
	INIT="none"
else
	resolve_user
	# The operator user must exist locally: the unit runs AS them and needs
	# their home directory (Environment=HOME=…).
	USER_HOME="$(operator_home "$OPERATOR_USER")"
	if [ -z "$USER_HOME" ]; then
		die "user '$OPERATOR_USER' does not exist on this machine — create it first or pass --user <name>"
	fi
fi

write_systemd_unit() {
	mkdir -p "$SYSTEMD_UNIT_DIR"
	# ProtectHome is intentionally OMITTED: the daemon reads the operator's
	# SSH keys (config + known_hosts under $HOME) and writes backups into
	# their home directory — protecting $HOME would break both.
	cat >"$SYSTEMD_UNIT" <<EOF
[Unit]
Description=ctmgr — container manager daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$OPERATOR_USER
Environment=HOME=$USER_HOME
ExecStart=$BIN_PATH serve
Restart=on-failure
RestartSec=3
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF
}

write_openrc_script() {
	mkdir -p "$OPENRC_INIT_DIR"
	# command_user carries the user only, no ":group" suffix: start-stop-daemon
	# defaults the group to the user's primary one, and an EMPTY group
	# ("user:") makes getgrnam("") fail hard ("group '' not found").
	cat >"$OPENRC_SCRIPT" <<EOF
#!/sbin/openrc-run

description="ctmgr — container manager daemon"
command="$BIN_PATH"
command_args="serve"
command_background="yes"
pidfile="/run/ctmgr-${OPERATOR_USER}.pid"
command_user="${OPERATOR_USER}"
output_log="/var/log/ctmgr/serve.log"
error_log="/var/log/ctmgr/serve.err"

depend() {
	need net
}
EOF
	chmod +x "$OPENRC_SCRIPT"
}

print_bootstrap() {
	log ""
	log "install.sh: done. FIRST next step — bootstrap the operator's ctmgr account:"
	log "  sudo -u $OPERATOR_USER $BIN_PATH user add $OPERATOR_USER --admin"
	case "$INIT" in
		systemd)
			log "The service is up and holds until that admin exists: the daemon refuses"
			log "to start with zero users, and systemd keeps retrying (Restart=on-failure,"
			log "every 3s) — once the user is added, the next retry succeeds on its own."
			;;
		openrc)
			log "The service holds until that admin exists: the daemon refuses to start"
			log "with zero users (OpenRC does not retry) — afterwards, start it by hand:"
			log "  rc-service ctmgr start"
			;;
		*)
			log "Then start the daemon by hand as the operator user:"
			log "  sudo -u $OPERATOR_USER $BIN_PATH serve"
			;;
	esac
	log "Dashboard: http://127.0.0.1:8080 (the default serve.listen — the daemon listens on localhost only; see docs/deployment.md)"
}

case "$INIT" in
	systemd)
		write_systemd_unit
		log "install.sh: wrote $SYSTEMD_UNIT (User=$OPERATOR_USER, HOME=$USER_HOME)"
		if can_activate; then
			systemctl daemon-reload
			systemctl enable --now ctmgr
			log "install.sh: service enabled and started"
		else
			log "install.sh: not running as root (or using a test prefix) — run yourself:"
			log "  sudo systemctl daemon-reload"
			log "  sudo systemctl enable --now ctmgr"
		fi
		print_bootstrap
		;;
	openrc)
		write_openrc_script
		log "install.sh: wrote $OPENRC_SCRIPT (command_user=$OPERATOR_USER)"
		if can_activate; then
			mkdir -p /var/log/ctmgr
			rc-update add ctmgr default
			rc-service ctmgr start
			log "install.sh: service added to the default runlevel and started"
		else
			log "install.sh: not running as root (or using a test prefix) — run yourself:"
			log "  sudo rc-update add ctmgr default"
			log "  sudo rc-service ctmgr start"
		fi
		print_bootstrap
		;;
	*)
		# --no-service or unknown init: binary only.
		resolve_user
		print_bootstrap
		;;
esac
