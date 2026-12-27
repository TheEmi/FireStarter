#!/usr/bin/env bash
# FireStarter installer for a fresh Linux host (systemd, x86_64 or aarch64).
#
# Installs the host packages FireStarter needs, Firecracker, KraftKit (kraft),
# a Firecracker-compatible Linux kernel for microVMs, Docker (for Dockerfile
# builds), the FireStarter binary and a systemd service that restarts it.
# Running it again upgrades everything in place; app data is never touched.
#
#   sudo ./deploy/install.sh [options]
#
# Run it from a checkout of the repository: it installs bin/firestarter if
# present, otherwise builds it (fetching a Go toolchain if needed).
set -Eeuo pipefail

# ---------------- options ----------------

# Empty = from the previous install (/etc/firestarter/install.conf), else the default.
DATA_DIR=""            # default /var/lib/firestarter
LISTEN=""              # default: 127.0.0.1:8080 with --domain, else :8080
DOMAIN=""
REPO_URL=""
UPDATE=0
CONF=/etc/firestarter/install.conf
SRC_CLONE=/usr/local/src/firestarter
BUILD_USER=firestarter-build
BUILD_HOME=/var/lib/firestarter-build
BIN_DIR=/usr/local/bin
FIRECRACKER_VERSION=latest
KRAFT_VERSION=latest
KERNEL=auto            # auto = newest 6.1 kernel from Firecracker's CI bucket, or a path to a vmlinux
WITH_DOCKER=1
BINARY=""
UNINSTALL=0
START=1

usage() {
	cat <<EOF
Usage: sudo $0 [options]

  --data DIR                  state directory (default /var/lib/firestarter)
  --domain NAME               serve the dashboard at https://NAME (Let's Encrypt via the built-in
                              proxy; point NAME's DNS here first). Port 8080 then listens on
                              127.0.0.1 only
  --listen ADDR               dashboard address (default 127.0.0.1:8080 with --domain, else :8080)
  --binary PATH               install this firestarter binary instead of building one
                              (firestarter-agent is taken from the same directory)
  --firecracker-version VER   e.g. v1.19.0 (default: latest release)
  --kraft-version VER         e.g. v0.13.1 (default: latest release)
  --kernel PATH|auto          microVM kernel; auto downloads Firecracker's CI kernel (default)
  --no-docker                 skip Docker (Dockerfile-based microVMs and kraft rootfs builds need it)
  --no-start                  install but don't start the service
  --repo URL                  clone (or pull) URL into $SRC_CLONE and install from there,
                              instead of from the checkout this script is in
  --update                    only rebuild and reinstall FireStarter and restart it (what
                              \`firestarter update\` runs); skips packages, Firecracker, kraft
                              and the kernel unless they are missing
  --uninstall                 stop and remove the service and the firestarter binary (data is kept)

Options not given are taken from the previous install ($CONF).
  -h, --help                  this help
EOF
}

while [[ $# -gt 0 ]]; do
	case "$1" in
	--data) DATA_DIR="$2"; shift 2 ;;
	--listen) LISTEN="$2"; shift 2 ;;
	--domain) DOMAIN="$2"; shift 2 ;;
	--repo) REPO_URL="$2"; shift 2 ;;
	--update) UPDATE=1; shift ;;
	--binary) BINARY="$2"; shift 2 ;;
	--firecracker-version) FIRECRACKER_VERSION="$2"; shift 2 ;;
	--kraft-version) KRAFT_VERSION="$2"; shift 2 ;;
	--kernel) KERNEL="$2"; shift 2 ;;
	--no-docker) WITH_DOCKER=0; shift ;;
	--no-start) START=0; shift ;;
	--uninstall) UNINSTALL=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
	esac
done

# ---------------- helpers ----------------

if [[ -t 1 ]]; then B=$'\e[1m' G=$'\e[32m' Y=$'\e[33m' R=$'\e[31m' N=$'\e[0m'; else B="" G="" Y="" R="" N=""; fi
step() { echo "${B}==>${N} ${B}$*${N}"; }
info() { echo "    $*"; }
warn() { echo "${Y}warning:${N} $*" >&2; WARNINGS+=("$*"); }
die() { echo "${R}error:${N} $*" >&2; exit 1; }
WARNINGS=()

TMP=$(mktemp -d)
trap 'chmod -R u+w "$TMP" 2>/dev/null; rm -rf "$TMP" || true' EXIT
trap 'die "failed at line $LINENO: $BASH_COMMAND"' ERR

fetch() { curl -fsSL --retry 3 --connect-timeout 15 -o "$2" "$1"; }

# latest_tag owner/repo -> tag of the newest GitHub release (no API token needed)
latest_tag() {
	local url
	url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$1/releases/latest")
	[[ "$url" == */tag/* ]] || die "could not resolve the latest release of $1"
	echo "${url##*/}"
}

# Installed tool versions; "" if unknown. sed (not head) reads all input, so
# the producer never dies of SIGPIPE under pipefail.
fc_version() { "$BIN_DIR/firecracker" --version 2>/dev/null | sed -n 1p || true; }
kraft_version() { # newer kraft has `kraft version`, older ones `--version`
	{ "$BIN_DIR/kraft" version 2>/dev/null || "$BIN_DIR/kraft" --version 2>/dev/null || true; } |
		grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | sed -n 1p || true
}

verify_sha256() { # file expected
	local got
	got=$(sha256sum "$1" | cut -d' ' -f1)
	[[ "$got" == "$2" ]] || die "checksum mismatch for $(basename "$1"): got $got, want $2"
}

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_DIR=$(cd "$SCRIPT_DIR/.." && pwd)
UNIT=/etc/systemd/system/firestarter.service

# The previous install's choices are the defaults. Read as data, not sourced.
PREV_SOURCE=""
if [[ -f $CONF ]]; then
	if [[ "$(stat -c %u "$CONF")" != 0 || -n "$(find "$CONF" -perm /022)" ]]; then
		echo "warning: ignoring $CONF: it must belong to root and not be writable by others" >&2
	else
		while IFS='=' read -r k v; do
			v=${v#\'}; v=${v%\'}
			case $k in
			DATA_DIR) [[ -n $DATA_DIR ]] || DATA_DIR=$v ;;
			LISTEN) [[ -n $LISTEN ]] || LISTEN=$v ;;
			DOMAIN) [[ -n $DOMAIN ]] || DOMAIN=$v ;;
			SOURCE_DIR) PREV_SOURCE=$v ;;
			REPO_URL) [[ -n $REPO_URL ]] || REPO_URL=$v ;;
			esac
		done <"$CONF"
	fi
fi
DATA_DIR=${DATA_DIR:-/var/lib/firestarter}
# A value written to install.conf: no quotes, spaces or shell syntax.
safe_value() { [[ $1 =~ ^[A-Za-z0-9._/:@+=,~-]*$ ]]; }
for v in "$DATA_DIR" "$LISTEN" "$DOMAIN" "$BIN_DIR" "$REPO_URL"; do
	safe_value "$v" || { echo "error: unsupported characters in option value: $v" >&2; exit 2; }
done

# ---------------- preflight ----------------

[[ $EUID -eq 0 ]] || die "run as root (sudo $0)"
[[ -d /run/systemd/system ]] || die "systemd is required (the service and its restart policy are systemd units)"
case "$(uname -m)" in
x86_64) ARCH=x86_64 GOARCH=amd64 ;;
aarch64 | arm64) ARCH=aarch64 GOARCH=arm64 ;;
*) die "unsupported architecture $(uname -m); Firecracker runs on x86_64 and aarch64" ;;
esac

# ---------------- source checkout ----------------

if [[ -n $REPO_URL && $UNINSTALL -eq 0 ]]; then
	step "Fetching FireStarter from $REPO_URL"
	command -v git >/dev/null || die "git is needed for --repo"
	if [[ -d $SRC_CLONE/.git ]]; then
		git -C "$SRC_CLONE" remote set-url origin "$REPO_URL"
		git -C "$SRC_CLONE" -c core.hooksPath=/dev/null pull --ff-only --quiet || die "could not fast-forward $SRC_CLONE; fix it by hand"
	else
		mkdir -p "$(dirname "$SRC_CLONE")"
		git -c core.hooksPath=/dev/null clone --quiet -- "$REPO_URL" "$SRC_CLONE"
	fi
	# Continue with the fetched installer, not this copy.
	if [[ "$(cd "$SRC_CLONE" && pwd)" != "$REPO_DIR" ]]; then
		args=(--data "$DATA_DIR" --repo "$REPO_URL")
		[[ -n $LISTEN ]] && args+=(--listen "$LISTEN")
		[[ -n $DOMAIN ]] && args+=(--domain "$DOMAIN")
		[[ $UPDATE -eq 1 ]] && args+=(--update)
		[[ $START -eq 0 ]] && args+=(--no-start)
		[[ $WITH_DOCKER -eq 0 ]] && args+=(--no-docker)
		[[ -n $BINARY ]] && args+=(--binary "$BINARY")
		[[ $KERNEL != auto ]] && args+=(--kernel "$KERNEL")
		args+=(--firecracker-version "$FIRECRACKER_VERSION" --kraft-version "$KRAFT_VERSION")
		exec bash "$SRC_CLONE/deploy/install.sh" "${args[@]}"
	fi
fi
if [[ $UPDATE -eq 1 && -n $PREV_SOURCE && $PREV_SOURCE != "$REPO_DIR" ]]; then
	warn "the previous install was from $PREV_SOURCE; updates now come from $REPO_DIR"
fi
GITQ=(git -c "safe.directory=$REPO_DIR" -c core.hooksPath=/dev/null -C "$REPO_DIR")

# ---------------- uninstall ----------------

if [[ $UNINSTALL -eq 1 ]]; then
	step "Removing the FireStarter service"
	systemctl disable --now firestarter 2>/dev/null || true
	rm -f "$UNIT" "$BIN_DIR/firestarter" "$BIN_DIR/firestarter-agent" "$CONF"
	systemctl daemon-reload
	# VMs run in their own session and outlive the service; stop them too.
	n=0
	for p in /proc/[0-9]*; do
		cmdline=$(tr '\0' ' ' <"$p/cmdline" 2>/dev/null || true)
		if [[ "$cmdline" == *"--id firestarter-"* ]]; then
			kill "${p#/proc/}" 2>/dev/null && n=$((n + 1))
		fi
	done
	info "stopped $n VM process(es)"
	nft delete table ip firestarter 2>/dev/null || true
	rm -f /etc/sysctl.d/90-firestarter.conf /etc/modules-load.d/firestarter.conf
	info "kept: $DATA_DIR (apps, volumes, settings), $BIN_DIR/firecracker, $BIN_DIR/kraft, Docker"
	info "the bridge (default fsbr0) disappears on reboot, or: ip link del fsbr0"
	exit 0
fi

if [[ -z $LISTEN ]]; then
	if [[ -n $DOMAIN ]]; then LISTEN=127.0.0.1:8080; else LISTEN=:8080; fi
fi
if [[ -n $DOMAIN && ! $DOMAIN =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ ]]; then
	die "--domain $DOMAIN is not a domain name"
fi

# ---------------- packages ----------------

if [[ $UPDATE -eq 1 ]]; then
	for c in git curl ip nft mkfs.ext4 resize2fs e2fsck fallocate; do
		command -v "$c" >/dev/null || die "$c is missing; run deploy/install.sh without --update"
	done
	WITH_DOCKER=0 # leave Docker as it is
fi
if [[ $UPDATE -eq 0 ]]; then
step "Installing host packages"
if command -v apt-get >/dev/null; then
	PM=apt
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq
	apt-get install -y -qq git curl ca-certificates tar gzip iproute2 nftables e2fsprogs util-linux openssh-client >/dev/null
elif command -v dnf >/dev/null; then
	PM=dnf
	dnf install -y -q git curl ca-certificates tar gzip iproute nftables e2fsprogs util-linux openssh-clients >/dev/null
elif command -v pacman >/dev/null; then
	PM=pacman
	pacman -Sy --needed --noconfirm git curl ca-certificates tar gzip iproute2 nftables e2fsprogs util-linux openssh >/dev/null
elif command -v zypper >/dev/null; then
	PM=zypper
	zypper -q -n install git curl ca-certificates tar gzip iproute2 nftables e2fsprogs util-linux openssh-clients >/dev/null
else
	die "no supported package manager (apt, dnf, pacman, zypper); install git, curl, iproute2, nftables, e2fsprogs and util-linux, then rerun"
fi
for c in git curl ip nft mkfs.ext4 resize2fs e2fsck fallocate; do
	command -v "$c" >/dev/null || die "$c is still missing after installing packages"
done
info "git, iproute2, nftables, e2fsprogs, util-linux ($PM)"
fi

if [[ $WITH_DOCKER -eq 1 ]]; then
	step "Installing Docker"
	if command -v docker >/dev/null; then
		info "already installed: $(docker --version)"
	else
		case $PM in
		apt) apt-get install -y -qq docker.io >/dev/null && (apt-get install -y -qq docker-buildx >/dev/null 2>&1 || true) ;;
		dnf) dnf install -y -q moby-engine >/dev/null 2>&1 || dnf install -y -q docker >/dev/null 2>&1 || true ;;
		pacman) pacman -S --needed --noconfirm docker docker-buildx >/dev/null ;;
		zypper) zypper -q -n install docker docker-buildx >/dev/null 2>&1 || zypper -q -n install docker >/dev/null ;;
		esac
		command -v docker >/dev/null || warn "Docker could not be installed from the distribution's packages; install it (https://docs.docker.com/engine/install/) for Dockerfile-based microVMs"
	fi
	if command -v docker >/dev/null; then
		systemctl enable --now docker >/dev/null 2>&1 || warn "could not start the docker service"
	fi
fi

# ---------------- kernel support ----------------

step "Checking KVM and kernel modules"
if [[ ! -e /dev/kvm ]]; then
	modprobe kvm_intel 2>/dev/null || modprobe kvm_amd 2>/dev/null || modprobe kvm 2>/dev/null || true
fi
if [[ -e /dev/kvm ]]; then
	info "/dev/kvm is available"
else
	warn "/dev/kvm is missing: enable virtualization (VT-x/AMD-V) in the firmware, or nested virtualization on a cloud VM. FireStarter installs, but VMs won't start."
fi
modprobe tun 2>/dev/null || true
[[ -e /dev/net/tun ]] || warn "/dev/net/tun is missing (tun module); VMs need it for networking"
cat >/etc/modules-load.d/firestarter.conf <<EOF
# FireStarter: tap devices for VM networking
tun
EOF
cat >/etc/sysctl.d/90-firestarter.conf <<EOF
# FireStarter: route and NAT traffic of the VM bridge; allow port forwards from localhost
net.ipv4.ip_forward = 1
net.ipv4.conf.all.route_localnet = 1
EOF
sysctl -q -p /etc/sysctl.d/90-firestarter.conf || warn "could not apply sysctls"
info "tun module and IP forwarding enabled (persisted in /etc/modules-load.d and /etc/sysctl.d)"

# ---------------- Firecracker ----------------

if [[ $UPDATE -eq 1 && -x "$BIN_DIR/firecracker" && -x "$BIN_DIR/jailer" ]]; then
	step "Firecracker"
	info "kept $(fc_version) (run install.sh without --update to upgrade)"
else
step "Installing Firecracker"
[[ $FIRECRACKER_VERSION == latest ]] && FIRECRACKER_VERSION=$(latest_tag firecracker-microvm/firecracker)
[[ $FIRECRACKER_VERSION == v* ]] || FIRECRACKER_VERSION="v$FIRECRACKER_VERSION"
current=$(fc_version)
if [[ "$current" == "Firecracker $FIRECRACKER_VERSION" ]]; then
	info "already at $FIRECRACKER_VERSION"
else
	fc="firecracker-$FIRECRACKER_VERSION-$ARCH"
	fetch "https://github.com/firecracker-microvm/firecracker/releases/download/$FIRECRACKER_VERSION/$fc.tgz" "$TMP/fc.tgz"
	fetch "https://github.com/firecracker-microvm/firecracker/releases/download/$FIRECRACKER_VERSION/$fc.tgz.sha256.txt" "$TMP/fc.sha"
	verify_sha256 "$TMP/fc.tgz" "$(cut -d' ' -f1 "$TMP/fc.sha")"
	tar -xzf "$TMP/fc.tgz" -C "$TMP"
	install -m 0755 "$TMP/release-$FIRECRACKER_VERSION-$ARCH/$fc" "$BIN_DIR/firecracker"
	install -m 0755 "$TMP/release-$FIRECRACKER_VERSION-$ARCH/jailer-$FIRECRACKER_VERSION-$ARCH" "$BIN_DIR/jailer"
	[[ -n "$current" ]] && info "upgraded from ${current#Firecracker } (suspended apps cold-boot once: snapshots are tied to the version)"
	info "$(fc_version) → $BIN_DIR/firecracker"
fi
fi

# ---------------- KraftKit ----------------

if [[ $UPDATE -eq 1 && -x "$BIN_DIR/kraft" ]]; then
	step "KraftKit"
	info "kept kraft $(kraft_version)"
else
step "Installing KraftKit (kraft)"
[[ $KRAFT_VERSION == latest ]] && KRAFT_VERSION=$(latest_tag unikraft/kraftkit)
[[ $KRAFT_VERSION == v* ]] || KRAFT_VERSION="v$KRAFT_VERSION"
kv=${KRAFT_VERSION#v}
current=$(kraft_version)
if [[ "$current" == "$kv" ]]; then
	info "already at $KRAFT_VERSION"
else
	tarball="kraft_${kv}_linux_${GOARCH}.tar.gz"
	fetch "https://github.com/unikraft/kraftkit/releases/download/$KRAFT_VERSION/$tarball" "$TMP/$tarball"
	fetch "https://github.com/unikraft/kraftkit/releases/download/$KRAFT_VERSION/kraftkit_${kv}_checksums.txt" "$TMP/kraft.sums"
	verify_sha256 "$TMP/$tarball" "$(awk -v f="$tarball" '$2 == f {print $1}' "$TMP/kraft.sums")"
	mkdir -p "$TMP/kraft"
	tar -xzf "$TMP/$tarball" -C "$TMP/kraft"
	install -m 0755 "$TMP/kraft/kraft" "$BIN_DIR/kraft"
	info "kraft $kv → $BIN_DIR/kraft"
fi
fi

# ---------------- microVM kernel ----------------

step "Installing the microVM Linux kernel"
mkdir -p "$DATA_DIR/kernels"
chmod 0700 "$DATA_DIR"
if [[ $UPDATE -eq 1 && $KERNEL == auto && -e "$DATA_DIR/kernels/vmlinux" ]]; then
	info "kept $(readlink "$DATA_DIR/kernels/vmlinux")"
elif [[ $KERNEL != auto ]]; then
	[[ -f $KERNEL ]] || die "kernel $KERNEL not found"
	install -m 0644 "$KERNEL" "$DATA_DIR/kernels/$(basename "$KERNEL")"
	ln -sfn "$(basename "$KERNEL")" "$DATA_DIR/kernels/vmlinux"
	info "$(basename "$KERNEL") → $DATA_DIR/kernels/vmlinux"
else
	# Firecracker publishes the kernels it tests with per minor version; newer
	# releases may not have their own folder yet, so walk back to the newest one.
	minor=$(echo "$FIRECRACKER_VERSION" | sed -E 's/^v([0-9]+)\.([0-9]+).*/\2/')
	key=""
	for ((m = minor; m >= 10 && m > minor - 12; m--)); do
		key=$(curl -fsSL "https://s3.amazonaws.com/spec.ccfc.min?list-type=2&prefix=firecracker-ci/v1.$m/$ARCH/vmlinux-6.1." |
			grep -oE "<Key>[^<]*</Key>" | sed -E 's/<\/?Key>//g' | grep -E '/vmlinux-6\.1\.[0-9]+$' | sort -V | tail -1 || true)
		[[ -n "$key" ]] && break
	done
	[[ -n "$key" ]] || die "no kernel found in Firecracker's CI bucket; pass --kernel /path/to/vmlinux"
	name=$(basename "$key")
	if [[ -s "$DATA_DIR/kernels/$name" ]]; then
		info "already have $name"
	else
		fetch "https://s3.amazonaws.com/spec.ccfc.min/$key" "$TMP/$name"
		[[ $ARCH != x86_64 || "$(head -c4 "$TMP/$name" | od -An -tx1 | tr -d ' \n')" == 7f454c46 ]] || die "downloaded kernel is not an ELF image"
		install -m 0644 "$TMP/$name" "$DATA_DIR/kernels/$name"
	fi
	ln -sfn "$name" "$DATA_DIR/kernels/vmlinux"
	info "$name (from ${key%/*}) → $DATA_DIR/kernels/vmlinux"
fi

# ---------------- FireStarter ----------------

step "Installing FireStarter"
VERSION=dev COMMIT=""
if "${GITQ[@]}" rev-parse HEAD >/dev/null 2>&1; then
	COMMIT=$("${GITQ[@]}" rev-parse HEAD)
	VERSION=$("${GITQ[@]}" describe --tags --always --dirty 2>/dev/null || echo "${COMMIT:0:12}")
fi
LDFLAGS="-s -w -X main.version=$VERSION -X main.commit=$COMMIT"
[[ $UPDATE -eq 1 ]] && BINARY="" # an update always builds what it pulled
if [[ $UPDATE -eq 0 && -z "$BINARY" && -x "$REPO_DIR/bin/firestarter" && -x "$REPO_DIR/bin/firestarter-agent" ]]; then
	BINARY="$REPO_DIR/bin/firestarter"
	# A stale build would silently install old code.
	if [[ -n "$(find "$REPO_DIR/cmd" "$REPO_DIR/internal" "$REPO_DIR/web" -newer "$BINARY" -type f -print -quit 2>/dev/null || true)" ||
		-n "$(find "$REPO_DIR/cmd" "$REPO_DIR/internal" -newer "$REPO_DIR/bin/firestarter-agent" -type f -print -quit 2>/dev/null || true)" ]]; then
		info "bin/ is older than the sources; rebuilding"
		BINARY=""
	fi
fi
# The guest agent (shell into microVMs) sits next to the firestarter binary.
AGENT=""
[[ -n "$BINARY" && -x "$(dirname "$BINARY")/firestarter-agent" ]] && AGENT="$(dirname "$BINARY")/firestarter-agent"
if [[ -z "$BINARY" ]]; then
	[[ -f "$REPO_DIR/go.mod" && -d "$REPO_DIR/cmd/firestarter" ]] || die "no binary given and no source checkout at $REPO_DIR; pass --binary"
	GO=$(command -v go || true)
	if [[ -z "$GO" ]]; then
		gov=$(awk '/^go /{print $2}' "$REPO_DIR/go.mod")
		info "fetching Go $gov to build (temporary)"
		fetch "https://go.dev/dl/go$gov.linux-$GOARCH.tar.gz" "$TMP/go.tgz"
		fetch "https://dl.google.com/go/go$gov.linux-$GOARCH.tar.gz.sha256" "$TMP/go.sha"
		verify_sha256 "$TMP/go.tgz" "$(tr -d ' \n' <"$TMP/go.sha")"
		tar -xzf "$TMP/go.tgz" -C "$TMP"
		GO="$TMP/go/bin/go"
	fi
	info "building $VERSION with $("$GO" version | cut -d' ' -f3)"
	# -buildvcs=false: the version comes from -ldflags. Go's own VCS stamping
	# runs git, which refuses a checkout owned by another user when not under
	# sudo (the dashboard's update runs in a systemd unit).
	(cd "$REPO_DIR" && CGO_ENABLED=0 GOCACHE="$TMP/gocache" GOMODCACHE="$TMP/gomod" GOTOOLCHAIN=auto GOFLAGS="-modcacherw -buildvcs=false" \
		"$GO" build -trimpath -ldflags "$LDFLAGS" -o "$TMP/firestarter" ./cmd/firestarter &&
		CGO_ENABLED=0 GOCACHE="$TMP/gocache" GOMODCACHE="$TMP/gomod" GOTOOLCHAIN=auto GOFLAGS="-modcacherw -buildvcs=false" \
			"$GO" build -trimpath -ldflags "-s -w" -o "$TMP/firestarter-agent" ./cmd/firestarter-agent)
	BINARY="$TMP/firestarter"
	AGENT="$TMP/firestarter-agent"
fi
usage_text=$("$BINARY" -h 2>&1 || true)
[[ "$usage_text" == *reset-password* ]] || die "$BINARY does not look like a FireStarter binary"
install -m 0755 "$BINARY" "$BIN_DIR/firestarter.new"
mv -f "$BIN_DIR/firestarter.new" "$BIN_DIR/firestarter" # atomic: a running service keeps its old inode
info "$BIN_DIR/firestarter"
if [[ -n "$AGENT" ]]; then
	install -m 0755 "$AGENT" "$BIN_DIR/firestarter-agent.new"
	mv -f "$BIN_DIR/firestarter-agent.new" "$BIN_DIR/firestarter-agent"
	info "$BIN_DIR/firestarter-agent (guest agent for the Shell tab and firestarter shell)"
else
	warn "no firestarter-agent next to $BINARY: microVMs will have no shell (build it with make build)"
fi

# The project was called Watcher before; its service would hold the same ports.
if [[ -f /etc/systemd/system/watcher.service ]]; then
	info "disabling the old watcher.service (VMs keep running and are taken over)"
	systemctl disable --now watcher 2>/dev/null || true
	if [[ $DATA_DIR == /var/lib/firestarter && ! -e /var/lib/firestarter/firestarter.db && -e /var/lib/watcher/watcher.db ]]; then
		DATA_DIR=/var/lib/watcher
		mkdir -p "$DATA_DIR/kernels"
		cp -an /var/lib/firestarter/kernels/. "$DATA_DIR/kernels/"
		info "keeping the existing data in /var/lib/watcher"
	fi
fi

# ---------------- isolation ----------------

step "Setting up build and VM isolation"
# Unikernel builds run the repository's Makefiles on the host: as this user,
# not root. Its passwd home belongs to root (FireStarter stages builds there).
if ! id -u "$BUILD_USER" >/dev/null 2>&1; then
	useradd --system --home-dir "$BUILD_HOME" --no-create-home --shell /usr/sbin/nologin "$BUILD_USER" 2>/dev/null ||
		useradd -r -d "$BUILD_HOME" -M -s /sbin/nologin "$BUILD_USER"
fi
mkdir -p "$BUILD_HOME"
chown root:root "$BUILD_HOME"
chmod 755 "$BUILD_HOME"
info "build user $BUILD_USER (home $BUILD_HOME)"
if command -v docker >/dev/null && docker info >/dev/null 2>&1; then
	# The build user has no Docker access (that would be root); kraft reaches
	# BuildKit through a socket only that user's group can use.
	gid=$(id -g "$BUILD_USER")
	if ! docker inspect firestarter-buildkitd >/dev/null 2>&1; then
		docker run -d --name firestarter-buildkitd --restart unless-stopped --privileged \
			-v /run/firestarter-buildkit:/run/buildkit moby/buildkit:buildx-stable-1 \
			--addr unix:///run/buildkit/buildkitd.sock --group "$gid" >/dev/null ||
			warn "could not start BuildKit for unprivileged builds; Kraftfiles with a Dockerfile rootfs will fail to build"
	else
		docker start firestarter-buildkitd >/dev/null 2>&1 || true
	fi
	chmod 755 /run/firestarter-buildkit 2>/dev/null || true
	info "BuildKit for unprivileged kraft builds: unix:///run/firestarter-buildkit/buildkitd.sock"
fi
[[ -x "$BIN_DIR/jailer" ]] || command -v jailer >/dev/null || warn "the Firecracker jailer is missing: VMs won't start while Settings → Security → Jailer is on"
[[ -f /sys/fs/cgroup/cgroup.controllers ]] || warn "cgroup v2 is not mounted: turn off 'Limit each jailed VM's CPU, memory and processes' in Settings → Security"
mkdir -p "$DATA_DIR"
if findmnt -no OPTIONS --target "$DATA_DIR" 2>/dev/null | tr ',' '\n' | grep -qx nodev; then
	warn "$DATA_DIR is on a nodev filesystem: the jailer creates /dev/kvm in each VM's chroot there and will fail"
fi
info "VMs run in Firecracker's jailer, one unprivileged uid each (from 900000)"

# ---------------- install record ----------------

if [[ -f "$REPO_DIR/go.mod" ]]; then
	mkdir -p "$(dirname "$CONF")"
	umask_old=$(umask); umask 022
	cat >"$CONF.new" <<EOF
# Written by deploy/install.sh: how FireStarter was installed. \`firestarter update\`
# pulls SOURCE_DIR and runs its deploy/install.sh --update; a plain rerun of
# install.sh takes its defaults from here.
SOURCE_DIR='$REPO_DIR'
REPO_URL='$REPO_URL'
DATA_DIR='$DATA_DIR'
BIN_DIR='$BIN_DIR'
LISTEN='$LISTEN'
DOMAIN='$DOMAIN'
EOF
	chown root:root "$CONF.new"
	mv -f "$CONF.new" "$CONF"
	umask "$umask_old"
	owner=$(stat -c %U "$REPO_DIR")
	info "updates come from $REPO_DIR ($CONF)"
	[[ $owner == root ]] || info "note: $REPO_DIR belongs to $owner, who decides what \`firestarter update\` installs"
fi

# ---------------- service ----------------

step "Installing the systemd service"
cat >"$UNIT" <<EOF
[Unit]
Description=FireStarter - Firecracker microVM & unikernel PaaS
After=network-online.target docker.service
Wants=network-online.target
# Keep retrying instead of giving up after a burst of failures.
StartLimitIntervalSec=0

[Service]
ExecStart=$BIN_DIR/firestarter -listen $LISTEN -data $DATA_DIR${DOMAIN:+ -domain $DOMAIN}
Restart=always
RestartSec=3
# VMs run in their own session and must survive restarts of FireStarter;
# it takes them over again on start.
KillMode=process
LimitNOFILE=1048576
Environment=PATH=$BIN_DIR:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable firestarter >/dev/null 2>&1
info "$UNIT (Restart=always, enabled at boot)"

if [[ $START -eq 1 ]]; then
	systemctl restart firestarter
	port=${LISTEN##*:}
	ok=0
	for _ in $(seq 1 30); do
		if curl -fsS -o /dev/null "http://127.0.0.1:$port/api/auth/state"; then ok=1; break; fi
		sleep 0.5
	done
	if [[ $ok -eq 1 ]]; then
		info "${G}running${N}"
	else
		warn "the service did not answer on port $port; see: journalctl -u firestarter -n 50"
	fi
fi

# ---------------- host firewall ----------------

if command -v ufw >/dev/null && [[ "$(ufw status 2>/dev/null || true)" == *"Status: active"* ]]; then
	grep -q '^DEFAULT_FORWARD_POLICY="ACCEPT"' /etc/default/ufw 2>/dev/null ||
		warn "ufw drops forwarded traffic by default, which blocks VM internet access: set DEFAULT_FORWARD_POLICY=\"ACCEPT\" in /etc/default/ufw, and allow ports 80 and 443"
fi
if command -v firewall-cmd >/dev/null && firewall-cmd --state >/dev/null 2>&1; then
	warn "firewalld is active: open ports 80 and 443, and make sure it doesn't drop forwarding for the VM bridge (e.g. add fsbr0 to the trusted zone)"
fi

# ---------------- done ----------------

host=$(hostname -I 2>/dev/null | awk '{print $1}')
if [[ -n $DOMAIN ]]; then
	dash="https://$DOMAIN"
elif [[ $LISTEN == 127.0.0.1:* || $LISTEN == localhost:* ]]; then
	dash="http://127.0.0.1:${LISTEN##*:} (through an SSH tunnel: ssh -L ${LISTEN##*:}:127.0.0.1:${LISTEN##*:} <this host>)"
else
	dash="http://${host:-<this host>}:${LISTEN##*:}"
	warn "the dashboard is served over plain HTTP on all interfaces: rerun with --domain NAME for HTTPS, or use --listen 127.0.0.1:8080 and an SSH tunnel"
fi
code=""
for _ in $(seq 1 20); do
	[[ -s "$DATA_DIR/setup-code" ]] && { code=$(tr -d '[:space:]' <"$DATA_DIR/setup-code"); break; }
	[[ $START -eq 1 ]] || break
	sleep 0.25
done
echo
echo "${G}${B}FireStarter is installed.${N}"
echo "  Dashboard:    $dash"
if [[ -n $code ]]; then
	echo "  Setup code:   ${B}$code${N}  (the first visit asks for it; again: sudo firestarter -data $DATA_DIR setup-code)"
fi
echo "  Data:         $DATA_DIR"
echo "  Firecracker:  $(fc_version)"
echo "  kraft:        $(kraft_version)"
echo "  Kernel:       $(readlink "$DATA_DIR/kernels/vmlinux")"
echo "  Docker:       $(docker --version 2>/dev/null || echo "not installed")"
echo "  Logs:         journalctl -u firestarter -f"
echo "  Password:     sudo firestarter -data $DATA_DIR reset-password"
echo "  Version:      $VERSION (update: sudo firestarter update)"
if [[ ${#WARNINGS[@]} -gt 0 ]]; then
	echo
	echo "${Y}Warnings:${N}"
	for w in "${WARNINGS[@]}"; do echo "  - $w"; done
fi
