#!/usr/bin/env bash
# Build and publish the local Incus image used by the gitea-runner plugin.
#
# Run on an Incus cluster node (root or a member of incus-admin). The image is
# published as a local alias, so fleet resolves it without an OCI registry.
#
#   sudo ./build-image.sh
#   sudo RUNNER_VERSION=6.2.0 GO_VERSION=1.27.4 ./build-image.sh
#
# Optional environment/arguments:
#   IMAGE_ALIAS     published alias (default gitea-runner-amd64)
#   ARCH            amd64|arm64 (default amd64)
#   BASE_IMAGE      Incus image used to build (default debian/13)
#   RUNNER_BIN      pre-downloaded gitea-runner binary
#   SIDECAR_BIN     pre-built gitea-runner-status binary
#   RUNNER_VERSION  gitea runner release (default 6.2.0)
#   GO_VERSION      Go toolchain (default: latest stable from go.dev)
#   PUBLISH         1 to publish the alias, 0 to only build (default 1)
#   KEEP            1 to keep the build container on failure (default 0)
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INCUS="${INCUS:-incus}"
BASE_IMAGE="${BASE_IMAGE:-debian/13}"
APT_MIRROR="${APT_MIRROR:-}"
APT_SECURITY_MIRROR="${APT_SECURITY_MIRROR:-}"
GO_TARBALL="${GO_TARBALL:-}"
RUSTUP_INIT="${RUSTUP_INIT:-}"
RUSTUP_DIST_SERVER="${RUSTUP_DIST_SERVER:-}"
RUSTUP_UPDATE_ROOT="${RUSTUP_UPDATE_ROOT:-}"
NODE_VERSION="${NODE_VERSION:-22.20.0}"
NODE_MIRROR="${NODE_MIRROR:-https://nodejs.org/dist}"
NPM_REGISTRY="${NPM_REGISTRY:-https://registry.npmjs.org}"
IMAGE_ALIAS="${IMAGE_ALIAS:-gitea-runner-amd64}"
ARCH="${ARCH:-amd64}"
RUNNER_VERSION="${RUNNER_VERSION:-6.2.0}"
GO_VERSION="${GO_VERSION:-}"
RUNNER_BIN="${RUNNER_BIN:-}"
SIDECAR_BIN="${SIDECAR_BIN:-}"
PUBLISH="${PUBLISH:-1}"
KEEP="${KEEP:-0}"
BUILD_NAME="${BUILD_NAME:-gitea-runner-build-$$}"
WORKDIR="$(mktemp -d)"
cleanup() {
  if [ "$KEEP" = "1" ]; then
    echo "build container kept: $BUILD_NAME (inspect with: $INCUS exec $BUILD_NAME -- bash)" >&2
  else
    $INCUS delete --force "$BUILD_NAME" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORKDIR"
}
trap cleanup EXIT

log() { printf '\n==> %s\n' "$*"; }

case "$ARCH" in
  amd64|arm64) ;;
  *) echo "ARCH must be amd64 or arm64" >&2; exit 2 ;;
esac
[ "$(uname -m)" = "x86_64" ] && [ "$ARCH" = "arm64" ] && echo "warning: building an arm64 image on amd64 without emulation will not run" >&2

if [ -z "$RUNNER_BIN" ]; then
  RUNNER_BIN="$WORKDIR/gitea-runner"
  log "downloading gitea-runner ${RUNNER_VERSION} for linux/${ARCH}"
  curl -fsSL -o "$RUNNER_BIN" "https://gitea.com/gitea/runner/releases/download/v${RUNNER_VERSION}/gitea-runner-${RUNNER_VERSION}-linux-${ARCH}"
  chmod 0755 "$RUNNER_BIN"
fi
if [ ! -x "$RUNNER_BIN" ]; then echo "RUNNER_BIN is not executable: $RUNNER_BIN" >&2; exit 1; fi

if [ -z "$SIDECAR_BIN" ]; then
  command -v go >/dev/null 2>&1 || { echo "SIDECAR_BIN is not set and go is not installed" >&2; exit 1; }
  SIDECAR_BIN="$WORKDIR/gitea-runner-status"
  log "building status sidecar for linux/${ARCH}"
  ( cd "$HERE/sidecar" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -ldflags "-s -w" -o "$SIDECAR_BIN" . )
fi
[ -x "$SIDECAR_BIN" ] || { echo "SIDECAR_BIN is not executable: $SIDECAR_BIN" >&2; exit 1; }

log "creating build container $BUILD_NAME from $BASE_IMAGE"
$INCUS delete --force "$BUILD_NAME" >/dev/null 2>&1 || true
$INCUS launch "$BASE_IMAGE" "$BUILD_NAME"

log "waiting for network and apt"
for i in $(seq 1 60); do
  if $INCUS exec "$BUILD_NAME" -- sh -c 'getent hosts deb.debian.org >/dev/null 2>&1'; then break; fi
  [ "$i" -eq 60 ] && { echo "network did not come up" >&2; exit 1; }
  sleep 2
done

if [ -n "$APT_MIRROR" ]; then
  log "switching apt to $APT_MIRROR"
  [ -n "$APT_SECURITY_MIRROR" ] || APT_SECURITY_MIRROR="$APT_MIRROR"
  $INCUS exec "$BUILD_NAME" -- sh -c "
    sed -i 's|http://deb.debian.org/debian-security|$APT_SECURITY_MIRROR|g; s|http://deb.debian.org/debian|$APT_MIRROR|g' /etc/apt/sources.list /etc/apt/sources.list.d/*.sources 2>/dev/null || true
  "
fi

log "installing base packages"
$INCUS exec "$BUILD_NAME" -- env DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 update -qq
$INCUS exec "$BUILD_NAME" -- env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
  ca-certificates curl wget git jq unzip zip xz-utils build-essential pkg-config make cmake \
  python3 python3-venv protobuf-compiler openssh-client rsync file procps less vim-tiny tzdata

log "creating runner user and directories"
$INCUS exec "$BUILD_NAME" -- sh -c '
  id runner >/dev/null 2>&1 || useradd --system --create-home --home-dir /var/lib/gitea-runner --shell /bin/bash runner
  install -d -o runner -g runner -m 0755 /var/lib/gitea-runner/logs /var/lib/gitea-runner/cache /var/lib/gitea-runner/.cargo /var/lib/gitea-runner/go /var/lib/gitea-runner/go-build
  install -d -o runner -g runner -m 0755 /workspace
'

log "installing runner binaries and units"
$INCUS file push "$RUNNER_BIN" "$BUILD_NAME/usr/local/bin/gitea-runner"
$INCUS file push "$SIDECAR_BIN" "$BUILD_NAME/usr/local/bin/gitea-runner-status"
$INCUS file push "$HERE/bootstrap.sh" "$BUILD_NAME/usr/local/bin/gitea-runner-bootstrap"
$INCUS file push "$HERE/gitea-runner.service" "$BUILD_NAME/etc/systemd/system/gitea-runner.service"
$INCUS file push "$HERE/gitea-runner-status.service" "$BUILD_NAME/etc/systemd/system/gitea-runner-status.service"
$INCUS exec "$BUILD_NAME" -- sh -c 'chmod 0755 /usr/local/bin/gitea-runner /usr/local/bin/gitea-runner-status /usr/local/bin/gitea-runner-bootstrap'

log "installing Go toolchain"
if [ -n "$GO_TARBALL" ] && [ -f "$GO_TARBALL" ]; then
  echo "using pre-downloaded Go tarball: $GO_TARBALL"
  $INCUS file push "$GO_TARBALL" "$BUILD_NAME/tmp/go.tgz"
  $INCUS exec "$BUILD_NAME" -- sh -c '
    set -eu
    rm -rf /usr/local/go
    tar -C /usr/local -xzf /tmp/go.tgz
    rm -f /tmp/go.tgz
    ln -sf /usr/local/go/bin/go /usr/local/bin/go
    ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt
  '
else
  if [ -z "$GO_VERSION" ]; then
    GO_VERSION="$(curl -fsSL 'https://go.dev/VERSION?m=text' | head -n1 | sed 's/^go//')"
  fi
  echo "Go version: $GO_VERSION"
  $INCUS exec "$BUILD_NAME" -- sh -c "
    set -eu
    curl -fsSL 'https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz' -o /tmp/go.tgz
    tar -C /usr/local -xzf /tmp/go.tgz
    rm -f /tmp/go.tgz
    ln -sf /usr/local/go/bin/go /usr/local/bin/go
    ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt
  "
fi

log "installing Rust toolchain (minimal profile)"
if [ -n "$RUSTUP_INIT" ] && [ -f "$RUSTUP_INIT" ]; then
  $INCUS file push "$RUSTUP_INIT" "$BUILD_NAME/tmp/rustup-init"
fi
$INCUS exec "$BUILD_NAME" -- sh -c '
  set -eu
  export RUSTUP_HOME=/usr/local/rustup CARGO_HOME=/usr/local/cargo
  if [ -n "'"$RUSTUP_DIST_SERVER"'" ]; then export RUSTUP_DIST_SERVER="'"$RUSTUP_DIST_SERVER"'"; fi
  if [ -n "'"$RUSTUP_UPDATE_ROOT"'" ]; then export RUSTUP_UPDATE_ROOT="'"$RUSTUP_UPDATE_ROOT"'"; fi
  if [ -x /tmp/rustup-init ]; then
    /tmp/rustup-init -y --profile minimal --no-modify-path
  else
    curl -fsSL https://sh.rustup.rs -o /tmp/rustup.sh
    sh /tmp/rustup.sh -y --profile minimal --no-modify-path
  fi
  rm -f /tmp/rustup-init /tmp/rustup.sh
  ln -sf /usr/local/cargo/bin/cargo /usr/local/bin/cargo
  ln -sf /usr/local/cargo/bin/rustc /usr/local/bin/rustc
  ln -sf /usr/local/cargo/bin/rustup /usr/local/bin/rustup
'

log "adding Rust components"
$INCUS exec "$BUILD_NAME" -- sh -c '
  set -eu
  export RUSTUP_HOME=/usr/local/rustup CARGO_HOME=/usr/local/cargo
  if [ -n "'"$RUSTUP_DIST_SERVER"'" ]; then export RUSTUP_DIST_SERVER="'"$RUSTUP_DIST_SERVER"'"; fi
  if [ -n "'"$RUSTUP_UPDATE_ROOT"'" ]; then export RUSTUP_UPDATE_ROOT="'"$RUSTUP_UPDATE_ROOT"'"; fi
  rustup component add rustfmt clippy
  rustup component list --installed
'

log "installing Node.js ${NODE_VERSION}"
case "$ARCH" in
  amd64) NODE_ARCH=x64 ;;
  arm64) NODE_ARCH=arm64 ;;
esac
$INCUS exec "$BUILD_NAME" -- sh -c "
  set -eu
  curl -fsSL '${NODE_MIRROR}/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz' -o /tmp/node.tar.xz
  rm -rf /usr/local/node
  mkdir -p /usr/local/node
  tar -C /usr/local/node --strip-components=1 -xJf /tmp/node.tar.xz
  rm -f /tmp/node.tar.xz
  ln -sf /usr/local/node/bin/node /usr/local/bin/node
  ln -sf /usr/local/node/bin/npm /usr/local/bin/npm
  ln -sf /usr/local/node/bin/npx /usr/local/bin/npx
"

log "installing Bun"
$INCUS exec "$BUILD_NAME" -- sh -c "
  set -eu
  npm install -g bun@1.4.3 --registry='${NPM_REGISTRY}'
  ln -sf /usr/local/node/bin/bun /usr/local/bin/bun
  if [ -e /usr/local/node/bin/bunx ]; then ln -sf /usr/local/node/bin/bunx /usr/local/bin/bunx; fi
  /usr/local/bin/bun --version
"

log "writing toolchain profile and enabling units"
$INCUS exec "$BUILD_NAME" -- sh -c '
  cat > /etc/profile.d/runner-toolchains.sh <<"EOF"
export PATH=/usr/local/go/bin:$PATH
export RUSTUP_HOME=/usr/local/rustup
export CARGO_HOME=/usr/local/cargo
EOF
  systemctl daemon-reload
  systemctl enable gitea-runner.service gitea-runner-status.service >/dev/null
'

log "verifying toolchains"
$INCUS exec "$BUILD_NAME" -- sh -c '
  set -eu
  export RUSTUP_HOME=/usr/local/rustup CARGO_HOME=/usr/local/cargo
  export PATH="$(dirname "$(rustup which cargo)"):$PATH"
  gitea-runner --version
  go version
  cargo --version
  cargo fmt --version
  cargo clippy --version
  node --version
  npm --version
  test -x /usr/local/bin/gitea-runner-status
  test -x /usr/local/bin/gitea-runner-bootstrap
'

log "cleaning apt metadata"
$INCUS exec "$BUILD_NAME" -- sh -c 'apt-get clean; rm -rf /var/lib/apt/lists/*'

if [ "$PUBLISH" = "1" ]; then
  log "stopping and publishing $IMAGE_ALIAS"
  $INCUS stop "$BUILD_NAME"
  $INCUS image alias delete "$IMAGE_ALIAS" >/dev/null 2>&1 || true
  $INCUS publish "$BUILD_NAME" --alias "$IMAGE_ALIAS"
  $INCUS image list "$IMAGE_ALIAS" --format csv -c l,a,d,s
else
  log "PUBLISH=0: leaving build container $BUILD_NAME stopped; not publishing"
  KEEP=1
fi

log "done"