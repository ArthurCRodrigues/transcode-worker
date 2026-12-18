#!/bin/sh
# Install or upgrade transcode-worker on Linux, macOS or FreeBSD.
#
#   curl -fsSL https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.sh | sh
#
# Install, configure and start the service in one go:
#
#   curl -fsSL https://raw.githubusercontent.com/ArthurCRodrigues/transcode-worker/main/scripts/install.sh \
#     | sh -s -- --orchestrator http://192.168.1.10:8080 --nas /mnt/nas
#
# Run with --help for all options. Re-running is safe: it replaces the binary,
# restarts a running service and leaves an existing config alone.
set -eu

REPO="ArthurCRodrigues/transcode-worker"
NAME="transcode-worker"

VERSION="${VERSION:-}"
ORCHESTRATOR="${ORCHESTRATOR:-}"
NAS_PATH="${NAS_PATH:-}"
WORKER_ID="${WORKER_ID:-}"
INSTALL_DIR="${INSTALL_DIR:-/usr/local/bin}"
NO_SERVICE="${NO_SERVICE:-}"
NO_PROMPT="${NO_PROMPT:-}"
FORCE="${FORCE:-}"
GITHUB_TOKEN="${GITHUB_TOKEN:-}"
DOWNLOAD_URL="${DOWNLOAD_URL:-}"

usage() {
	cat <<'EOF'
Install or upgrade transcode-worker (Linux, macOS, FreeBSD).

Usage: install.sh [options]        (or: curl -fsSL .../install.sh | sh -s -- [options])

Options (each can also be given as the environment variable on the right):
  --version vX.Y.Z      VERSION        release to install (default: latest)
  --orchestrator URL    ORCHESTRATOR   e.g. http://192.168.1.10:8080, or "auto" (mDNS)
  --nas PATH            NAS_PATH       where the NAS share is mounted here, e.g. /mnt/nas
  --worker-id ID        WORKER_ID      name shown on the orchestrator (default: hostname)
  --install-dir DIR     INSTALL_DIR    default /usr/local/bin
  --no-service          NO_SERVICE=1   configure, but don't install/start the service
  --no-prompt           NO_PROMPT=1    never ask questions (for scripts)
  --force               FORCE=1        overwrite an existing config
  -h, --help

GITHUB_TOKEN, if set, is used for the GitHub API (avoids rate limits).
DOWNLOAD_URL replaces https://github.com/.../releases/download/<tag> (mirrors, testing).

With --orchestrator and --nas the script runs:
  transcode-worker init, service install, service start, check
EOF
}

# ---------------------------------------------------------------- helpers ---

info() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}
have() { command -v "$1" >/dev/null 2>&1; }

SUDO=""
as_root() {
	if [ -n "$SUDO" ]; then
		"$SUDO" "$@"
	else
		"$@"
	fi
}

# fetch URL FILE
fetch() {
	if have curl; then
		if [ -n "$DOWNLOAD_URL" ]; then
			curl -fsSL --retry 3 -o "$2" "$1"
		else
			curl -fsSL --retry 3 --proto '=https' --tlsv1.2 -o "$2" "$1"
		fi
	else
		wget -q -O "$2" "$1"
	fi
}

# api_get URL  (prints the body; uses GITHUB_TOKEN if set)
api_get() {
	if have curl; then
		if [ -n "$GITHUB_TOKEN" ]; then
			curl -fsSL --retry 3 -H "Authorization: Bearer $GITHUB_TOKEN" "$1"
		else
			curl -fsSL --retry 3 "$1"
		fi
	else
		if [ -n "$GITHUB_TOKEN" ]; then
			wget -q -O - --header="Authorization: Bearer $GITHUB_TOKEN" "$1"
		else
			wget -q -O - "$1"
		fi
	fi
}

sha256_of() {
	if have sha256sum; then
		sha256sum "$1" | awk '{print $1}'
	elif have shasum; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif have sha256; then # FreeBSD
		sha256 -q "$1"
	else
		die "need sha256sum or shasum to verify the download"
	fi
}

can_prompt() {
	[ -z "$NO_PROMPT" ] && (exec </dev/tty) 2>/dev/null
}

# ask "Question" DEFAULT -> prints the answer
ask() {
	printf '%s ' "$1" >/dev/tty
	answer=""
	read -r answer </dev/tty || true
	printf '%s' "${answer:-$2}"
}

# ------------------------------------------------------------------ steps ---

parse_args() {
	while [ $# -gt 0 ]; do
		case "$1" in
		--version | --orchestrator | --nas | --worker-id | --install-dir)
			[ $# -ge 2 ] || die "$1 needs a value"
			case "$1" in
			--version) VERSION=$2 ;;
			--orchestrator) ORCHESTRATOR=$2 ;;
			--nas) NAS_PATH=$2 ;;
			--worker-id) WORKER_ID=$2 ;;
			--install-dir) INSTALL_DIR=$2 ;;
			esac
			shift 2
			;;
		--version=*) VERSION=${1#*=} && shift ;;
		--orchestrator=*) ORCHESTRATOR=${1#*=} && shift ;;
		--nas=*) NAS_PATH=${1#*=} && shift ;;
		--worker-id=*) WORKER_ID=${1#*=} && shift ;;
		--install-dir=*) INSTALL_DIR=${1#*=} && shift ;;
		--no-service) NO_SERVICE=1 && shift ;;
		--no-prompt) NO_PROMPT=1 && shift ;;
		--force) FORCE=1 && shift ;;
		-h | --help)
			usage
			exit 0
			;;
		*) die "unknown option: $1 (see --help)" ;;
		esac
	done
}

detect_platform() {
	case "$(uname -s)" in
	Linux) OS=linux ;;
	Darwin) OS=darwin ;;
	FreeBSD) OS=freebsd ;;
	*) die "unsupported OS $(uname -s). On Windows use scripts/install.ps1." ;;
	esac

	machine=$(uname -m)
	case "$machine" in
	x86_64 | amd64) ARCH=amd64 ;;
	aarch64 | arm64) ARCH=arm64 ;; # also a 64-bit Pi kernel with a 32-bit OS: the binary is static
	armv7* | armv8l) ARCH=armv7 ;;
	armv6*) ARCH=armv6 ;;
	*) die "unsupported CPU architecture: $machine" ;;
	esac

	# Apple Silicon running this shell under Rosetta reports x86_64.
	if [ "$OS" = darwin ] && [ "$ARCH" = amd64 ] &&
		[ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = 1 ]; then
		ARCH=arm64
	fi
	if [ "$OS" = freebsd ] && [ "$ARCH" != amd64 ]; then
		die "FreeBSD builds are amd64 only"
	fi
	# The system-wide config, as `transcode-worker init` run as root writes it.
	case "$OS" in
	linux) CONFIG_PATH=/etc/transcode-worker/config.yml ;;
	*) CONFIG_PATH=/usr/local/etc/transcode-worker/config.yml ;;
	esac
	info "platform: ${OS}/${ARCH}"
}

check_tools() {
	have curl || have wget || die "need curl or wget"
	have tar || die "need tar"
	if [ "$(id -u)" -ne 0 ]; then
		if have sudo; then
			SUDO=sudo
		elif have doas; then
			SUDO=doas
		else
			die "run this as root (neither sudo nor doas is available)"
		fi
	fi
}

resolve_version() {
	if [ -n "$VERSION" ]; then
		# Release tags are v-prefixed (v2.0.0); accept "2.0.0" too.
		case "$VERSION" in
		v*) ;;
		*) VERSION="v$VERSION" ;;
		esac
	else
		json=$(api_get "https://api.github.com/repos/$REPO/releases/latest" 2>/dev/null) || json=""
		VERSION=$(printf '%s\n' "$json" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
	fi
	if [ -z "$VERSION" ] && have curl; then
		# API down or rate limited: follow the /releases/latest redirect instead.
		url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest" 2>/dev/null) || url=""
		case "$url" in
		*/releases/tag/*) VERSION=${url##*/} ;;
		esac
	fi
	[ -n "$VERSION" ] || die "could not determine the latest release; pass --version vX.Y.Z"
	info "version: $VERSION"
}

download_and_verify() {
	TMP=$(mktemp -d 2>/dev/null || mktemp -d -t transcode-worker)
	trap 'rm -rf "$TMP"' EXIT
	trap 'exit 130' INT TERM

	archive="${NAME}_${VERSION#v}_${OS}_${ARCH}.tar.gz"
	base="${DOWNLOAD_URL:-https://github.com/$REPO/releases/download/$VERSION}"
	info "downloading $archive"
	fetch "$base/$archive" "$TMP/$archive" || die "download failed: $base/$archive"
	fetch "$base/checksums.txt" "$TMP/checksums.txt" || die "download failed: $base/checksums.txt"

	expected=$(awk -v f="$archive" '$2 == f || $2 == "*" f { print $1; exit }' "$TMP/checksums.txt")
	[ -n "$expected" ] || die "$archive is not listed in checksums.txt"
	actual=$(sha256_of "$TMP/$archive")
	[ "$expected" = "$actual" ] || die "checksum mismatch for $archive (expected $expected, got $actual)"
	info "checksum OK"

	mkdir "$TMP/x"
	tar -xzf "$TMP/$archive" -C "$TMP/x"
	[ -f "$TMP/x/$NAME" ] || die "$NAME not found in $archive"
}

install_binary() {
	BIN="$INSTALL_DIR/$NAME"
	if [ -e "$BIN" ]; then
		info "upgrading $BIN"
	else
		info "installing to $BIN"
	fi
	use_root=""
	if [ ! -d "$INSTALL_DIR" ] || [ ! -w "$INSTALL_DIR" ]; then
		use_root=1
	fi
	run() {
		if [ -n "$use_root" ]; then as_root "$@"; else "$@"; fi
	}
	run mkdir -p "$INSTALL_DIR"
	# Copy next to the target, then rename over it: atomic, and safe even
	# while the old binary is running (it keeps its open inode).
	run cp "$TMP/x/$NAME" "$INSTALL_DIR/.$NAME.new"
	run chmod 0755 "$INSTALL_DIR/.$NAME.new"
	run mv -f "$INSTALL_DIR/.$NAME.new" "$BIN"

	if [ "$OS" = linux ] && [ "$BIN" != "/usr/bin/$NAME" ] && [ -x "/usr/bin/$NAME" ]; then
		warn "a packaged $NAME is also installed in /usr/bin; upgrade that one with your package manager"
	fi
	case ":$PATH:" in
	*":$INSTALL_DIR:"*) ;;
	*) warn "$INSTALL_DIR is not on your PATH" ;;
	esac
}

# On upgrade, move a running service onto the new binary.
restart_if_running() {
	if [ "$OS" = linux ] && have systemctl && [ -d /run/systemd/system ]; then
		if systemctl is-active --quiet "$NAME" 2>/dev/null; then
			info "restarting the running $NAME service"
			as_root systemctl restart "$NAME" || warn "restart failed; see: journalctl -u $NAME"
		fi
		return 0
	fi
	status=$(as_root "$BIN" service status 2>&1) || return 0
	case "$status" in
	*"not running"* | *stopped* | *"not installed"*) ;;
	*running*)
		info "restarting the running $NAME service"
		as_root "$BIN" service restart || warn "restart failed"
		;;
	esac
}

check_ffmpeg() {
	if have ffmpeg && have ffprobe; then
		info "found $(ffmpeg -hide_banner -version 2>/dev/null | head -n 1)"
		return 0
	fi
	warn "ffmpeg/ffprobe not found. The worker needs both. Install them with:"
	case "$OS" in
	darwin) echo "    brew install ffmpeg" ;;
	freebsd) echo "    sudo pkg install ffmpeg" ;;
	linux)
		id="" like=""
		if [ -r /etc/os-release ]; then
			id=$(sed -n 's/^ID=//p' /etc/os-release | tr -d '"')
			like=$(sed -n 's/^ID_LIKE=//p' /etc/os-release | tr -d '"')
		fi
		case " $id $like " in
		*" debian "* | *" ubuntu "* | *" raspbian "*) echo "    sudo apt install ffmpeg" ;;
		*" fedora "*)
			echo "    Fedora's own ffmpeg-free has no libx264. Enable RPM Fusion, then:"
			echo "    sudo dnf install ffmpeg --allowerasing"
			;;
		*" rhel "* | *" centos "*) echo "    enable EPEL and RPM Fusion, then: sudo dnf install ffmpeg" ;;
		*" arch "*) echo "    sudo pacman -S ffmpeg" ;;
		*" suse "* | *" opensuse "*) echo "    sudo zypper install ffmpeg" ;;
		*" alpine "*) echo "    sudo apk add ffmpeg" ;;
		*) echo "    your distribution's package manager (package name: ffmpeg)" ;;
		esac
		;;
	esac
}

maybe_prompt() {
	if [ -n "$ORCHESTRATOR" ] && [ -n "$NAS_PATH" ]; then
		return 0
	fi
	can_prompt || return 0
	echo
	echo "Configure this worker now? (press Enter at the first question to skip)"
	if [ -z "$NAS_PATH" ]; then
		NAS_PATH=$(ask "  Where is the NAS share mounted on this computer (e.g. /mnt/nas)?" "")
		[ -n "$NAS_PATH" ] || return 0
	fi
	if [ -z "$ORCHESTRATOR" ]; then
		ORCHESTRATOR=$(ask "  Orchestrator URL, e.g. http://192.168.1.10:8080 [auto = find it via mDNS]:" "auto")
	fi
}

CONFIGURED=""
configure() {
	if [ -z "$ORCHESTRATOR" ] || [ -z "$NAS_PATH" ]; then
		if [ -n "$ORCHESTRATOR$NAS_PATH" ]; then
			warn "both --orchestrator and --nas are needed to configure the worker; skipping"
		fi
		return 0
	fi
	if [ ! -d "$NAS_PATH" ]; then
		warn "$NAS_PATH does not exist (yet). Is the share mounted? Continuing anyway."
	fi
	set -- init --config "$CONFIG_PATH" --orchestrator "$ORCHESTRATOR" --nas "$NAS_PATH"
	if [ -n "$WORKER_ID" ]; then set -- "$@" --worker-id "$WORKER_ID"; fi
	if [ -n "$FORCE" ]; then set -- "$@" --force; fi
	info "writing the config: $NAME $*"
	if as_root "$BIN" "$@"; then
		CONFIGURED=1
		pin_ffmpeg_paths
	elif [ -z "$FORCE" ] && as_root test -f "$CONFIG_PATH"; then
		warn "keeping the existing $CONFIG_PATH (pass --force to overwrite it)"
		CONFIGURED=existing
	else
		die "init failed (see the message above)"
	fi
}

# launchd starts services with PATH=/usr/bin:/bin:/usr/sbin:/sbin, which does
# not include Homebrew, so a macOS service would not find ffmpeg. Write the
# full paths into the config we just created.
pin_ffmpeg_paths() {
	[ "$OS" = darwin ] || return 0
	ff=$(command -v ffmpeg 2>/dev/null) || return 0
	fp=$(command -v ffprobe 2>/dev/null) || return 0
	case "$ff" in
	/usr/bin/* | /bin/*) return 0 ;;
	esac
	as_root sed -e "s|^ffmpeg_path:.*|ffmpeg_path: '$ff'|" -e "s|^ffprobe_path:.*|ffprobe_path: '$fp'|" \
		"$CONFIG_PATH" >"$TMP/config.yml" || return 0
	as_root cp "$TMP/config.yml" "$CONFIG_PATH" # cp keeps the file's owner and mode
	info "pinned ffmpeg_path to $ff (launchd services do not see Homebrew's PATH)"
}

install_service() {
	[ -n "$CONFIGURED" ] || return 0
	[ -z "$NO_SERVICE" ] || return 0
	info "installing the background service"
	as_root "$BIN" service install --config "$CONFIG_PATH" || warn "service install failed (already installed?); continuing"
	info "starting the service"
	as_root "$BIN" service start || warn "service start failed (already running?)"
}

run_check() {
	echo
	info "running: $NAME check"
	if [ -n "$CONFIGURED" ]; then
		as_root "$BIN" check --config "$CONFIG_PATH" || warn "check reported problems (see above)"
	else
		as_root "$BIN" check || warn "check reported problems (see above)"
	fi
}

next_steps() {
	echo
	if [ -n "$CONFIGURED" ]; then
		info "done. $NAME $VERSION is installed."
		if [ -z "$NO_SERVICE" ]; then
			echo "    status: sudo $BIN service status"
			if [ "$OS" = linux ]; then
				echo "    logs:   journalctl -u $NAME -f"
			fi
		fi
		if [ "$OS" = darwin ]; then
			echo
			echo "    macOS: a background service cannot use a share you mounted in Finder."
			echo "    See docs/setup/macos.md (autofs) if check cannot reach the NAS."
		fi
		return 0
	fi
	info "$NAME $VERSION is installed. To finish setting up this worker:"
	echo "    sudo $BIN init --orchestrator http://<nas-ip>:8080 --nas /mnt/nas"
	echo "    sudo $BIN service install"
	echo "    sudo $BIN service start"
	echo "    sudo $BIN check"
	echo "    (or re-run this script with --orchestrator and --nas)"
}

main() {
	parse_args "$@"
	detect_platform
	check_tools
	resolve_version
	download_and_verify
	install_binary
	restart_if_running
	check_ffmpeg
	maybe_prompt
	configure
	install_service
	run_check
	next_steps
}

main "$@"
