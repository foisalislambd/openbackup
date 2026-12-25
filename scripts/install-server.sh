#!/bin/sh
# OpenBackup server installer for a VPS.
#
#   curl -fsSL https://raw.githubusercontent.com/foisalislambd/openbackup/main/scripts/install-server.sh | sudo sh
#
# For someone who has never used Docker: this script installs whatever is
# missing (curl, git, Docker, Compose), pulls or builds the server image,
# starts it, and prints the dashboard address and login. The only thing you
# type is that one line.
#
# Optional environment variables (all have working defaults):
#   OPENBACKUP_PUBLIC_URL   https://backup.example.com  (set this for real use)
#   OPENBACKUP_PORT         18200
#   OPENBACKUP_ADMIN_EMAIL  admin@localhost
#   OPENBACKUP_IMAGE        foisalislambd/openbackup:latest
#   OPENBACKUP_DIR          /opt/openbackup
#
# Default port is 18200 (not 8080) so it is less likely to clash with other
# apps on a typical VPS. Override with OPENBACKUP_PORT if needed.
#
set -eu

DIR="${OPENBACKUP_DIR:-/opt/openbackup}"
IMAGE="${OPENBACKUP_IMAGE:-foisalislambd/openbackup:latest}"
REPO="${OPENBACKUP_REPO:-https://github.com/foisalislambd/openbackup.git}"
REF="${OPENBACKUP_REF:-main}"
PORT="${OPENBACKUP_PORT:-18200}"
PUBLIC_URL="${OPENBACKUP_PUBLIC_URL:-}"
ADMIN_EMAIL="${OPENBACKUP_ADMIN_EMAIL:-}"

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

# These values are written into .env and docker-compose.yml. Reject anything
# with whitespace or quotes, which could inject extra settings into either.
case "$PORT" in
	'' | *[!0-9]*) die "OPENBACKUP_PORT must be a number (got: $PORT)" ;;
esac
if [ "$PORT" -lt 1 ] || [ "$PORT" -gt 65535 ]; then
	die "OPENBACKUP_PORT must be between 1 and 65535 (got: $PORT)"
fi
case "$DIR" in
	/*) ;;
	*) die "OPENBACKUP_DIR must be an absolute path (got: $DIR)" ;;
esac
[ "$DIR" != "/" ] || die "OPENBACKUP_DIR must not be /"
case "$IMAGE" in
	*[[:space:]\"\']*) die "OPENBACKUP_IMAGE contains unexpected characters (got: $IMAGE)" ;;
esac
case "$PUBLIC_URL" in
	*[[:space:]\"\']*) die "OPENBACKUP_PUBLIC_URL contains unexpected characters" ;;
esac
case "$ADMIN_EMAIL" in
	*[[:space:]\"\']*) die "OPENBACKUP_ADMIN_EMAIL contains unexpected characters" ;;
esac
case "$REF" in
	'' | -* | *[[:space:]]*) die "OPENBACKUP_REF must be a branch, tag or commit (got: $REF)" ;;
esac

# ---------------------------------------------------------------------------
# Must be root: we may install Docker and open a firewall port
# ---------------------------------------------------------------------------

if [ "$(id -u)" != "0" ]; then
	die "run as root so missing tools can be installed automatically:

  curl -fsSL https://raw.githubusercontent.com/foisalislambd/openbackup/main/scripts/install-server.sh | sudo sh"
fi

# ---------------------------------------------------------------------------
# Tiny helpers for package installs across common VPS distros
# ---------------------------------------------------------------------------

have() { command -v "$1" >/dev/null 2>&1; }

pkg_install() {
	# $@ = package names. Quiet where the manager allows it; failures are fatal
	# because the caller only asks for things that are required next.
	if have apt-get; then
		export DEBIAN_FRONTEND=noninteractive
		apt-get update -qq
		apt-get install -y -qq "$@"
	elif have dnf; then
		dnf install -y "$@"
	elif have yum; then
		yum install -y "$@"
	elif have apk; then
		apk add --no-cache "$@"
	elif have zypper; then
		zypper --non-interactive install "$@"
	else
		die "cannot install packages automatically on this OS; install $* by hand and re-run"
	fi
}

ensure_cmd() {
	# ensure_cmd curl curl ca-certificates
	# First arg is the binary to check; the rest are packages to install if missing.
	bin=$1
	shift
	have "$bin" && return 0
	say "Installing $*..."
	pkg_install "$@"
	have "$bin" || die "installed $* but still cannot find $bin"
}

fetch() {
	# Download a URL to stdout. Prefer curl; fall back to wget.
	url=$1
	if have curl; then
		curl -fsSL "$url"
	elif have wget; then
		wget -qO- "$url"
	else
		die "curl or wget is required"
	fi
}

# ---------------------------------------------------------------------------
# Base tools every step below needs
# ---------------------------------------------------------------------------

say "Checking the machine..."
ensure_cmd curl curl ca-certificates
# openssl is nice for password generation; not fatal if missing.
have openssl || pkg_install openssl 2>/dev/null || true

# ---------------------------------------------------------------------------
# Docker Engine + Compose
# ---------------------------------------------------------------------------

install_docker() {
	say "Docker is not installed. Installing it now (official installer)..."
	# get.docker.com covers Ubuntu, Debian, Fedora, CentOS, Raspberry Pi OS, etc.
	fetch https://get.docker.com | sh
	have docker || die "Docker install finished but the docker command is missing"
}

start_docker() {
	if have systemctl; then
		systemctl enable docker >/dev/null 2>&1 || true
		systemctl start docker >/dev/null 2>&1 || true
	elif have service; then
		service docker start >/dev/null 2>&1 || true
	fi
	# Give the daemon a moment on a fresh install.
	i=0
	while ! docker info >/dev/null 2>&1; do
		i=$((i + 1))
		if [ "$i" -gt 30 ]; then
			die "Docker is installed but not running; try: systemctl start docker"
		fi
		sleep 1
	done
}

ensure_compose() {
	if docker compose version >/dev/null 2>&1; then
		compose="docker compose"
		return 0
	fi
	if have docker-compose && docker-compose version >/dev/null 2>&1; then
		compose="docker-compose"
		return 0
	fi

	say "Docker Compose is missing. Installing the Compose plugin..."
	if have apt-get; then
		pkg_install docker-compose-plugin
	elif have dnf; then
		pkg_install docker-compose-plugin
	elif have yum; then
		pkg_install docker-compose-plugin
	fi

	if docker compose version >/dev/null 2>&1; then
		compose="docker compose"
		return 0
	fi
	die "could not install Docker Compose; see https://docs.docker.com/compose/install/"
}

if ! have docker; then
	install_docker
fi
start_docker
ensure_compose
say "Docker is ready."

# ---------------------------------------------------------------------------
# Generate what the user should not have to invent
# ---------------------------------------------------------------------------

random() {
	if have openssl; then
		openssl rand -base64 24 | tr -d '/+=' | cut -c1-24
	else
		tr -dc 'A-Za-z0-9' </dev/urandom | head -c 24
	fi
}

mkdir -p "$DIR"
cd "$DIR"

# Read one key from .env without sourcing it: the file holds a password and
# is edited by hand, so treating it as shell code would execute whatever a
# stray edit (or a copied snippet) put there, as root.
env_get() {
	awk -v key="$1" '
		index($0, key "=") == 1 { value = substr($0, length(key) + 2) }
		END { print value }' .env
}

# Set one key in .env, preserving the rest, via a temp file so an interrupted
# write cannot truncate the file that holds the admin password.
env_set() {
	OB_ENV_KEY=$1 OB_ENV_VALUE=$2 awk '
		BEGIN { key = ENVIRON["OB_ENV_KEY"]; value = ENVIRON["OB_ENV_VALUE"] }
		index($0, key "=") == 1 {
			if (!done) { print key "=" value; done = 1 }
			next
		}
		{ print }
		END { if (!done) print key "=" value }' .env >.env.tmp
	chmod 600 .env.tmp
	mv .env.tmp .env
}

if [ -f .env ]; then
	say "Found an existing install in $DIR; keeping its settings."
	chmod 600 .env
	admin_email=$(env_get OPENBACKUP_ADMIN_EMAIL)
	admin_password=""
	saved_public_url=$(env_get OPENBACKUP_PUBLIC_URL)
	# Re-runs must honour the saved public URL (HTTPS domain), not only a
	# one-shot OPENBACKUP_PUBLIC_URL on the command line — and when a new
	# one is given, write it back, or the container keeps the old value
	# while the port binding below follows the new one.
	if [ -n "$PUBLIC_URL" ] && [ "$PUBLIC_URL" != "$saved_public_url" ]; then
		env_set OPENBACKUP_PUBLIC_URL "$PUBLIC_URL"
		say "Updated OPENBACKUP_PUBLIC_URL in $DIR/.env."
	else
		PUBLIC_URL="$saved_public_url"
	fi
	# Behind an HTTPS proxy the server must trust X-Forwarded-For; directly
	# exposed it must not, or clients can spoof their address past the login
	# rate limit. Keep the two in step with the public URL.
	case "$PUBLIC_URL" in
	https://* | HTTPS://*)
		env_set OPENBACKUP_TRUST_PROXY true
		;;
	esac
else
	admin_email="${ADMIN_EMAIL:-admin@localhost}"
	admin_password=$(random)
	# Trust the proxy headers only when there is an HTTPS proxy in front.
	# The default install is directly exposed on $PORT, where trusting
	# X-Forwarded-For would let anyone spoof their address.
	trust_proxy=false
	case "$PUBLIC_URL" in
	https://* | HTTPS://*) trust_proxy=true ;;
	esac
	{
		echo "OPENBACKUP_PUBLIC_URL=${PUBLIC_URL}"
		echo "OPENBACKUP_ADMIN_EMAIL=${admin_email}"
		echo "OPENBACKUP_ADMIN_PASSWORD=${admin_password}"
		echo "OPENBACKUP_TRUST_PROXY=${trust_proxy}"
		echo "OPENBACKUP_RETENTION_DAYS=30"
	} >.env
	chmod 600 .env
fi

# Behind HTTPS (Caddy/nginx) the container should only listen on localhost, and
# we must not punch 18200 through the firewall on every upgrade.
PORT_BIND="${PORT}:18200"
case "${PUBLIC_URL}" in
https://*|HTTPS://*)
	PORT_BIND="127.0.0.1:${PORT}:18200"
	;;
esac

# ---------------------------------------------------------------------------
# Firewall: only if one is already active, so we do not invent a policy
# ---------------------------------------------------------------------------

open_port() {
	case "${PUBLIC_URL}" in
	https://*|HTTPS://*)
		say "PUBLIC_URL is HTTPS — leaving port ${PORT} closed to the internet (proxy on this host)."
		return 0
		;;
	esac
	if have ufw && ufw status 2>/dev/null | grep -qi 'Status: active'; then
		say "Opening TCP port ${PORT} in ufw..."
		ufw allow "${PORT}/tcp" comment 'OpenBackup' >/dev/null 2>&1 || ufw allow "${PORT}/tcp" || true
	elif have firewall-cmd && firewall-cmd --state 2>/dev/null | grep -qi running; then
		say "Opening TCP port ${PORT} in firewalld..."
		firewall-cmd --permanent --add-port="${PORT}/tcp" >/dev/null 2>&1 || true
		firewall-cmd --reload >/dev/null 2>&1 || true
	fi
}
open_port

# ---------------------------------------------------------------------------
# Image: always pull so re-running this script upgrades; build only if needed
# ---------------------------------------------------------------------------

use_build=0
build_version=dev
build_commit=unknown
build_date=$(date -u +%Y-%m-%dT%H:%M:%SZ)
say "Checking for updates to ${IMAGE}..."
if docker pull "$IMAGE"; then
	say "Using ${IMAGE} from the registry."
elif docker image inspect "$IMAGE" >/dev/null 2>&1; then
	say "Could not reach the registry; using the image already on this machine."
else
	use_build=1
	say "Published image not found — building from ${REPO} (${REF})."
	ensure_cmd git git
	if [ -d src/.git ]; then
		say "Updating the local checkout..."
		git -C src fetch --depth 1 origin "$REF"
		git -C src checkout -q FETCH_HEAD
	else
		rm -rf src
		git clone --depth 1 --branch "$REF" -- "$REPO" src 2>/dev/null || {
			rm -rf src
			git clone --depth 1 -- "$REPO" src
			git -C src fetch --depth 1 origin "$REF" || die "could not fetch $REF from $REPO"
			git -C src checkout -q FETCH_HEAD || die "could not check out $REF"
		}
	fi
	IMAGE="foisalislambd/openbackup:local"
	# Stamp the same version the repository releases, so the dashboard does not
	# show the unstamped "dev" build.
	if [ -f src/scripts/read-version.sh ]; then
		build_version=$(sh src/scripts/read-version.sh src/VERSION.md)
		build_version="v${build_version}"
	else
		build_version=$(git -C src describe --tags --always 2>/dev/null || echo "$REF")
	fi
	build_commit=$(git -C src rev-parse --short HEAD 2>/dev/null || echo unknown)
	build_date=$(date -u +%Y-%m-%dT%H:%M:%SZ)
fi

# ---------------------------------------------------------------------------
# Compose file
# ---------------------------------------------------------------------------

# Written fresh each run so an upgrade picks up changes here, while .env (which
# holds the generated password) is only written once.
if [ "$use_build" = 1 ]; then
	cat > docker-compose.yml <<YAML
services:
  openbackup:
    image: ${IMAGE}
    build:
      context: ./src
      dockerfile: Dockerfile
      args:
        VERSION: "${build_version}"
        COMMIT: "${build_commit}"
        DATE: "${build_date}"
    container_name: openbackup
    restart: unless-stopped
    ports:
      - '${PORT_BIND}'
    volumes:
      - openbackup-data:/data
    env_file:
      - .env
    security_opt:
      - no-new-privileges:true
    read_only: true
    tmpfs:
      - /tmp
    stop_grace_period: 35s

volumes:
  openbackup-data:
YAML
	say "Building the server image (first time can take a few minutes)..."
	$compose build
else
	cat > docker-compose.yml <<YAML
services:
  openbackup:
    image: ${IMAGE}
    container_name: openbackup
    restart: unless-stopped
    ports:
      - '${PORT_BIND}'
    volumes:
      - openbackup-data:/data
    env_file:
      - .env
    security_opt:
      - no-new-privileges:true
    read_only: true
    tmpfs:
      - /tmp
    stop_grace_period: 35s

volumes:
  openbackup-data:
YAML
fi

say "Starting OpenBackup..."
# Recreate so a newly pulled :latest digest actually replaces the running container.
$compose up -d --force-recreate --remove-orphans

# ---------------------------------------------------------------------------
# Wait until it actually answers, so failures surface here and not later
# ---------------------------------------------------------------------------

say "Waiting for the server to become ready..."
i=0
until curl -fsS "http://127.0.0.1:${PORT}/api/v1/health" >/dev/null 2>&1; do
	i=$((i + 1))
	if [ "$i" -gt 60 ]; then
		say ""
		say "The server did not become healthy. Recent logs:"
		$compose logs --tail 40
		die "startup failed"
	fi
	sleep 2
done

# Prefer a public IPv4; fall back to the first address hostname -I returns.
detect_ip() {
	if have curl; then
		ip=$(curl -4 -fsS --max-time 3 https://ifconfig.me 2>/dev/null || true)
		# Only print it if it is shaped like an IPv4 address: the response
		# is third-party text going straight to the user's terminal.
		case "$ip" in
		*[!0-9.]* | .* | *. | *..*) ;;
		*.*.*.*)
			printf '%s' "$ip"
			return 0
			;;
		esac
	fi
	hostname -I 2>/dev/null | awk '{print $1}'
}

url="${PUBLIC_URL:-http://$(detect_ip):${PORT}}"

say ""
say "============================================"
say "  OpenBackup is running"
say "============================================"
say ""
say "  Open this in your browser:"
say "    ${url}"
say ""
if [ -n "$admin_password" ]; then
	say "  Login:"
	say "    Email:     ${admin_email}"
	say "    Password:  ${admin_password}"
	say ""
	say "  (saved in ${DIR}/.env — change it after you sign in)"
	say ""
fi
say "  Next steps:"
say "    1. Sign in to the dashboard"
say "    2. Go to Devices → create a connection code"
say "    3. On each computer:"
say ""
say "       Linux / macOS:"
say "         curl -fsSL https://raw.githubusercontent.com/foisalislambd/openbackup/main/scripts/install-agent.sh | sh"
say "         openbackup-desktop          # Linux, when a desktop release exists"
say "         # or: openbackup connect --server ${url} --code YOUR-CODE"
say ""
say "       Windows: download the installer from GitHub Releases"
say ""
if [ -z "$PUBLIC_URL" ]; then
	say "  Warning: this address is plain HTTP. Anyone on the network path can"
	say "  read sign-ins and device tokens. For use over the internet, point a"
	say "  domain at this VPS, put HTTPS in front (Caddy/nginx), then re-run"
	say "  this installer with OPENBACKUP_PUBLIC_URL=https://your-domain — it"
	say "  updates ${DIR}/.env, binds the port to localhost, and enables"
	say "  OPENBACKUP_TRUST_PROXY for the proxy."
	say ""
fi
if [ "$use_build" = 1 ]; then
	say "  Note: built from source because no published image was on Docker Hub yet."
	say "  After you push foisalislambd/openbackup:latest, re-run this script to pull."
	say ""
fi
say "  Manage later:"
say "    cd ${DIR}"
say "    ${compose} logs -f      # watch logs"
say "    ${compose} restart      # restart"
say "    ${compose} pull && ${compose} up -d --force-recreate   # upgrade (or re-run this installer)"
say "    ${compose} down         # stop (keeps your backups)"
say ""
