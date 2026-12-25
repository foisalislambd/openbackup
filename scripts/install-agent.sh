#!/bin/sh
# OpenBackup agent installer for Linux and macOS.
#
#   curl -fsSL https://raw.githubusercontent.com/foisalislambd/openbackup/main/scripts/install-agent.sh | sh
#
# Prefers a GitHub release binary; if none exists, builds the agent from git.
# On Linux, after the agent is installed it asks whether you also want the
# desktop app (GUI). Answer y/n. Non-interactive overrides:
#   OPENBACKUP_DESKTOP=1      install GUI without asking
#   OPENBACKUP_SKIP_DESKTOP=1 skip GUI without asking
#
# Nothing is backed up until you connect with a dashboard code (or open the app).
set -eu

VERSION="${OPENBACKUP_VERSION:-}"
RELEASES="${OPENBACKUP_RELEASES:-https://github.com/foisalislambd/openbackup/releases}"
REPO="${OPENBACKUP_REPO:-https://github.com/foisalislambd/openbackup.git}"
REF="${OPENBACKUP_REF:-main}"
GO_VERSION="${OPENBACKUP_GO_VERSION:-1.26.5}"
FORCE_BUILD="${OPENBACKUP_FORCE_BUILD:-0}"
SKIP_DESKTOP="${OPENBACKUP_SKIP_DESKTOP:-0}"
WANT_DESKTOP="${OPENBACKUP_DESKTOP:-}"
PREFIX="${OPENBACKUP_PREFIX:-}"

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

# Overrides are interpolated into URLs and paths; reject values that could
# smuggle in extra path segments or options.
case "$VERSION" in
	'' | v[0-9]*.[0-9]*.[0-9]* | [0-9]*.[0-9]*.[0-9]*) ;;
	*) die "OPENBACKUP_VERSION must look like v1.2.3 (got: $VERSION)" ;;
esac
case "$VERSION" in
	*[!0-9A-Za-z.+-]*) die "OPENBACKUP_VERSION contains unexpected characters (got: $VERSION)" ;;
esac
case "$GO_VERSION" in
	[0-9]*.[0-9]* | [0-9]*.[0-9]*.[0-9]*) ;;
	*) die "OPENBACKUP_GO_VERSION must look like 1.26.5 (got: $GO_VERSION)" ;;
esac
case "$GO_VERSION" in
	*[!0-9.]*) die "OPENBACKUP_GO_VERSION contains unexpected characters (got: $GO_VERSION)" ;;
esac
case "$REF" in
	'' | -* | *[[:space:]]*) die "OPENBACKUP_REF must be a branch, tag or commit (got: $REF)" ;;
esac
case "$RELEASES" in
	https://*) ;;
	http://localhost* | http://127.0.0.1*) ;;
	*) say "warning: OPENBACKUP_RELEASES is not https; downloads cannot be trusted" ;;
esac

need() { command -v "$1" >/dev/null 2>&1 || die "$1 is required but not installed"; }
have() { command -v "$1" >/dev/null 2>&1; }

os=$(uname -s)
case "$os" in
	Linux) goos=linux ;;
	Darwin) goos=darwin ;;
	*) die "unsupported operating system: $os (Windows users: download the installer from $RELEASES)" ;;
esac

arch=$(uname -m)
case "$arch" in
	x86_64 | amd64) goarch=amd64 ;;
	aarch64 | arm64) goarch=arm64 ;;
	armv7l) goarch=arm ;;
	*) die "unsupported architecture: $arch" ;;
esac

case "$PREFIX" in
	'' | /*) ;;
	*) die "OPENBACKUP_PREFIX must be an absolute path (got: $PREFIX)" ;;
esac
if [ "$(id -u)" != "0" ] && [ -z "${HOME:-}" ]; then
	die "HOME is not set; run as your normal user or set OPENBACKUP_PREFIX"
fi

# Root → system-wide. Otherwise → per-user (better for personal machines).
if [ "$(id -u)" = "0" ]; then
	bindir="${PREFIX:-/usr/local}/bin"
	datadir="${PREFIX:-/usr/local}/share"
	scope=system
else
	home_prefix="${PREFIX:-$HOME/.local}"
	bindir="$home_prefix/bin"
	datadir="$home_prefix/share"
	scope=user
fi
mkdir -p "$bindir"

if have curl; then
	fetch() { curl -fsSL "$1" -o "$2"; }
elif have wget; then
	fetch() { wget -qO "$2" "$1"; }
else
	die "curl or wget is required"
fi

if [ -n "$VERSION" ]; then
	agent_url="${RELEASES}/download/${VERSION}/openbackup-${goos}-${goarch}"
	desktop_url="${RELEASES}/download/${VERSION}/openbackup-desktop-${goos}-${goarch}"
	icon_url="${RELEASES}/download/${VERSION}/openbackup.png"
	desktop_entry_url="${RELEASES}/download/${VERSION}/openbackup-desktop.desktop"
else
	agent_url="${RELEASES}/latest/download/openbackup-${goos}-${goarch}"
	desktop_url="${RELEASES}/latest/download/openbackup-desktop-${goos}-${goarch}"
	icon_url="${RELEASES}/latest/download/openbackup.png"
	desktop_entry_url="${RELEASES}/latest/download/openbackup-desktop.desktop"
fi

if [ -n "$VERSION" ]; then
	sums_url="${RELEASES}/download/${VERSION}/SHA256SUMS"
else
	sums_url="${RELEASES}/latest/download/SHA256SUMS"
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM
bin="$tmp/openbackup"

# Release assets ship with a SHA256SUMS file. Verify every download against
# it before the file is executed or installed: TLS proves which host answered,
# the checksum proves the bytes are the ones the release published (and
# catches a truncated or substituted download from a mirror).
sums_file="$tmp/SHA256SUMS"
sums_state=unknown
fetch_sums() {
	[ "$sums_state" = unknown ] || return 0
	if fetch "$sums_url" "$sums_file" 2>/dev/null; then
		sums_state=ok
	else
		sums_state=missing
		say "warning: could not download SHA256SUMS; downloads will not be checksum-verified"
	fi
}

sha256_of() {
	if have sha256sum; then
		sha256sum "$1" | awk '{print $1}'
	elif have shasum; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif have openssl; then
		openssl dgst -sha256 "$1" | awk '{print $NF}'
	else
		return 1
	fi
}

# verify_download <file> <asset-name>: dies on a checksum mismatch.
verify_download() {
	fetch_sums
	[ "$sums_state" = ok ] || return 0
	want=$(awk -v name="$2" '
		{ file = $2; sub(/^\*/, "", file); sub(/^\.\//, "", file) }
		file == name { print $1; exit }' "$sums_file")
	if [ -z "$want" ]; then
		say "warning: $2 is not listed in SHA256SUMS; skipping checksum verification"
		return 0
	fi
	got=$(sha256_of "$1") || {
		say "warning: no sha256 tool found; skipping checksum verification of $2"
		return 0
	}
	if [ "$got" != "$want" ]; then
		die "checksum mismatch for $2 (expected $want, got $got); refusing to install it"
	fi
	say "Checksum verified for $2."
}

# install_file <src> <dest>: copy via a private temp name in the destination
# directory, then rename, so a half-copied binary is never the installed one
# and a pre-planted symlink at a predictable temp name is not followed.
install_file() {
	staged=$(mktemp "$bindir/.openbackup-install.XXXXXX")
	cp "$1" "$staged"
	chmod 755 "$staged"
	mv "$staged" "$2"
}

try_download() {
	say "Downloading the OpenBackup agent (${goos}/${goarch})..."
	if ! fetch "$agent_url" "$bin"; then
		say "Release binary not available at $agent_url"
		rm -f "$bin"
		return 1
	fi
	verify_download "$bin" "openbackup-${goos}-${goarch}"
	chmod +x "$bin"
	if ! "$bin" version >/dev/null 2>&1; then
		say "Downloaded file is not a working agent binary"
		rm -f "$bin"
		return 1
	fi
	return 0
}

ensure_go() {
	if have go; then
		# go.mod needs a recent Go; an older one fails deep inside the build
		# with a message that does not say what to do.
		have_ver=$(go env GOVERSION 2>/dev/null || echo unknown)
		case "$have_ver" in
			go1.26* | go1.2[7-9]* | go1.[3-9][0-9]* | go[2-9]*)
				return 0
				;;
			*)
				say "Go ${have_ver} is too old (need 1.26+); using a temporary toolchain."
				;;
		esac
	fi

	need tar
	gotar="go${GO_VERSION}.${goos}-${goarch}.tar.gz"
	gourl="https://go.dev/dl/${gotar}"
	say "Downloading a temporary Go ${GO_VERSION} toolchain..."
	fetch "$gourl" "$tmp/${gotar}" || die "could not download Go from $gourl — install Go ${GO_VERSION}+ and re-run"
	# go.dev publishes the tarball hash next to it; a toolchain is the one
	# download whose compromise poisons everything built with it.
	if fetch "${gourl}.sha256" "$tmp/${gotar}.sha256" 2>/dev/null; then
		want=$(tr -d ' \t\r\n' <"$tmp/${gotar}.sha256")
		got=$(sha256_of "$tmp/${gotar}") || die "no sha256 tool to verify the Go toolchain"
		[ "$got" = "$want" ] || die "checksum mismatch for the Go toolchain; refusing to use it"
	else
		die "could not download the Go toolchain checksum; install Go ${GO_VERSION}+ yourself and re-run"
	fi
	tar -C "$tmp" -xzf "$tmp/${gotar}"
	export PATH="$tmp/go/bin:$PATH"
	export GOTOOLCHAIN=local
	have go || die "temporary Go toolchain failed to install"
	say "Using temporary Go $(go env GOVERSION)"
}

build_from_git() {
	need git
	ensure_go

	say "Cloning ${REPO} (${REF})..."
	if ! git clone --depth 1 --branch "$REF" -- "$REPO" "$tmp/src" 2>/dev/null; then
		rm -rf "$tmp/src"
		git clone --depth 1 -- "$REPO" "$tmp/src" || die "could not clone $REPO"
		git -C "$tmp/src" fetch --depth 1 origin "$REF" 2>/dev/null || true
		git -C "$tmp/src" checkout "$REF" || die "could not check out $REF"
	fi

	say "Building the agent (first time can take a minute)..."
	(
		cd "$tmp/src"
		ldflags=$(sh scripts/go-ldflags.sh .)
		CGO_ENABLED=0 go build -trimpath -ldflags "$ldflags" -o "$bin" ./cmd/openbackup
	) || die "go build failed — need network access to module proxies, or install Go ${GO_VERSION}+ yourself"
	chmod +x "$bin"
	"$bin" version >/dev/null 2>&1 || die "the built binary does not run on this machine"
	say "Built from source"
}

# On Linux, install the desktop app from Releases when the user wants it.
install_desktop_linux() {
	[ "$goos" = linux ] || return 0

	desk="$tmp/openbackup-desktop"
	say "Downloading the OpenBackup desktop app (${goarch})..."
	if ! fetch "$desktop_url" "$desk" 2>/dev/null; then
		say "No desktop release binary yet — agent CLI only. Re-run later after a desktop release."
		rm -f "$desk"
		return 0
	fi
	verify_download "$desk" "openbackup-desktop-${goos}-${goarch}"
	chmod 755 "$desk"

	install_file "$desk" "$bindir/openbackup-desktop"
	say "Installed $bindir/openbackup-desktop"

	applications="$datadir/applications"
	icons="$datadir/icons/hicolor/256x256/apps"
	mkdir -p "$applications" "$icons" "$datadir/openbackup"

	if fetch "$icon_url" "$tmp/openbackup.png" 2>/dev/null; then
		verify_download "$tmp/openbackup.png" "openbackup.png"
		cp "$tmp/openbackup.png" "$icons/openbackup.png"
		cp "$tmp/openbackup.png" "$datadir/openbackup/appicon.png"
	fi

	desktop_file="$applications/openbackup-desktop.desktop"
	if fetch "$desktop_entry_url" "$tmp/entry.desktop" 2>/dev/null; then
		verify_download "$tmp/entry.desktop" "openbackup-desktop.desktop"
		# Point Exec at the path we actually installed. Escape the sed
		# replacement so a bindir containing & or | cannot corrupt the entry.
		escaped_bindir=$(printf '%s' "$bindir" | sed 's/[&|\\]/\\&/g')
		sed "s|^Exec=.*|Exec=$escaped_bindir/openbackup-desktop|" "$tmp/entry.desktop" >"$desktop_file"
	else
		cat >"$desktop_file" <<EOF
[Desktop Entry]
Type=Application
Version=1.0
Name=OpenBackup
GenericName=Backup
Comment=Automatic backup for your files
Exec=$bindir/openbackup-desktop
Icon=openbackup
Terminal=false
Categories=Utility;Archiving;
StartupWMClass=OpenBackup
Keywords=backup;restore;files;
EOF
	fi
	chmod 644 "$desktop_file"

	if have update-desktop-database; then
		update-desktop-database "$applications" >/dev/null 2>&1 || true
	fi

	# After connect, the desktop app registers itself as the OS service. Point
	# the CLI name at it when people type `openbackup service …` so they do not
	# need two different binaries in their head — the desktop binary understands
	# service/run. Full CLI commands (connect, backup, …) stay on openbackup.
	if [ -x "$bindir/openbackup" ] && [ -x "$bindir/openbackup-desktop" ]; then
		say "Tip: start the background service from the app (Start service), or:"
		say "  $bindir/openbackup-desktop service install"
	fi

	# Runtime WebKitGTK is required to open the window.
	if ! ldconfig -p 2>/dev/null | grep -q 'libwebkit2gtk-4\.1\.so'; then
		if [ ! -e /usr/lib/x86_64-linux-gnu/libwebkit2gtk-4.1.so.0 ] &&
			[ ! -e /usr/lib/aarch64-linux-gnu/libwebkit2gtk-4.1.so.0 ] &&
			[ ! -e /usr/lib64/libwebkit2gtk-4.1.so.0 ]; then
			say ""
			say "Desktop app needs WebKitGTK 4.1. Install then open openbackup-desktop:"
			if have apt-get; then
				say "  sudo apt-get install -y libwebkit2gtk-4.1-0 libgtk-3-0"
			elif have dnf; then
				say "  sudo dnf install -y webkit2gtk4.1 gtk3"
			elif have pacman; then
				say "  sudo pacman -S webkit2gtk-4.1 gtk3"
			else
				say "  (install your distro's webkit2gtk 4.1 package)"
			fi
		fi
	fi
}

# Ask on a real terminal (works even when the script is piped from curl).
ask_want_desktop() {
	[ "$goos" = linux ] || return 1

	case "$SKIP_DESKTOP" in
		1 | true | TRUE | yes | YES) return 1 ;;
	esac
	case "$WANT_DESKTOP" in
		1 | true | TRUE | yes | YES | y | Y) return 0 ;;
	esac

	# No terminal (CI, a provisioning script): default to no. Reading stdin
	# here would consume the rest of this script when it is piped from curl.
	if [ ! -r /dev/tty ] || [ ! -w /dev/tty ]; then
		say "No terminal to ask on; skipping the desktop app (set OPENBACKUP_DESKTOP=1 to install it)."
		return 1
	fi
	say ""
	say "The agent (background backup) is installed."
	say "Do you also want the desktop app (GUI window, like on Windows)?"
	printf 'Install desktop app? [y/N] ' >/dev/tty
	answer=
	read -r answer </dev/tty || answer=
	case "$answer" in
		y | Y | yes | YES) return 0 ;;
		*) return 1 ;;
	esac
}

if [ "$FORCE_BUILD" = "1" ]; then
	say "OPENBACKUP_FORCE_BUILD=1 — skipping release download"
	build_from_git
elif ! try_download; then
	say "Falling back to building from git..."
	build_from_git
fi

install_file "$bin" "$bindir/openbackup"
ob="$bindir/openbackup"
say "Installed $ob"

case ":$PATH:" in
	*":$bindir:"*) ;;
	*)
		say ""
		say "Add $bindir to your PATH (run this now, and put it in your shell profile):"
		say "  export PATH=\"$bindir:\$PATH\""
		;;
esac

if "$ob" service install >"$tmp/service-install.log" 2>&1; then
	say "Registered the background service ($scope)."
else
	say "Could not register the background service automatically:"
	sed 's/^/  /' "$tmp/service-install.log" >&2 || true
	say "Run '$ob service install' yourself, or start it manually with '$ob run'."
fi

if ask_want_desktop; then
	install_desktop_linux
else
	[ "$goos" = linux ] && say "Skipping desktop app. You can re-run this installer later and choose yes."
fi

say ""
say "Installed. Nothing is being backed up yet."
say ""
if [ -x "$bindir/openbackup-desktop" ]; then
	say "Open the app (same as Windows):"
	say "  openbackup-desktop"
	say ""
	say "Or connect from the terminal:"
else
	say "Connect this device using the one-time code from your dashboard:"
fi
say "  $ob connect --server https://YOUR-SERVER --code YOUR-CODE"
say ""
say "Then '$ob status' shows what it is doing, and '$ob folders' shows"
say "which folders it found."
