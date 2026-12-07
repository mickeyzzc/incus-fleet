#!/usr/bin/env bash
# Install a native arm64 Gitea Actions runner on a Raspberry Pi (or any
# aarch64 Debian host) next to an incus-fleet cluster. This is the companion
# to the container plugin: same runner version, same labels, same status page,
# but no Incus container and no Docker.
#
# Usage (as root):
#   GITEA_URL=http://gitea.example.com:3000 \
#   REGISTRATION_TOKEN=... \
#   RUNNER_NAME=fleet-runner-arm64 \
#   ./install-native-arm64.sh
#
# The registration token is written to /etc/gitea-runner/runner.env (0600) and
# is only needed for the first registration. Re-running with an existing
# /var/lib/gitea-runner/.runner does not need a token.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RUNNER_VERSION="${RUNNER_VERSION:-6.2.0}"
GO_VERSION="${GO_VERSION:-}"
WITH_RUST="${WITH_RUST:-1}"
RUNNER_USER="${RUNNER_USER:-gitea-runner}"
RUNNER_HOME="${RUNNER_HOME:-/var/lib/gitea-runner}"
STATUS_PORT="${STATUS_PORT:-8081}"
RUNNER_NAME="${RUNNER_NAME:-fleet-runner-arm64}"
RUNNER_LABELS="${RUNNER_LABELS:-fleet-linux-arm64:host}"
RUNNER_CAPACITY="${RUNNER_CAPACITY:-1}"
GITEA_URL="${GITEA_URL:-}"
REGISTRATION_TOKEN="${REGISTRATION_TOKEN:-}"
SIDECAR_BIN="${SIDECAR_BIN:-}"
RUNNER_BIN="${RUNNER_BIN:-}"
GO_TARBALL="${GO_TARBALL:-}"
RUSTUP_INIT="${RUSTUP_INIT:-}"
RUSTUP_DIST_SERVER="${RUSTUP_DIST_SERVER:-}"
RUSTUP_UPDATE_ROOT="${RUSTUP_UPDATE_ROOT:-}"
NPM_REGISTRY="${NPM_REGISTRY:-https://registry.npmjs.org}"
NODE_VERSION="${NODE_VERSION:-22.20.0}"
NODE_MIRROR="${NODE_MIRROR:-https://nodejs.org/dist}"

log() { printf '\n==> %s\n' "$*"; }
die() { echo "error: $*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run as root"
[ "$(uname -m)" = "aarch64" ] || die "this installer is for aarch64 hosts (found $(uname -m))"

# Reuse the existing URL/token on upgrades unless the caller supplied new ones.
if [ -f /etc/gitea-runner/runner.env ]; then
  . /etc/gitea-runner/runner.env
  GITEA_URL="${GITEA_URL:-${gitea_url:-}}"
  REGISTRATION_TOKEN="${REGISTRATION_TOKEN:-${registration_token:-}}"
fi
[ -n "$GITEA_URL" ] || die "GITEA_URL is required"
if [ ! -s "$RUNNER_HOME/.runner" ] && [ -z "$REGISTRATION_TOKEN" ]; then
  die "REGISTRATION_TOKEN is required for the first registration (create it in Gitea: Admin > Actions > Runners)"
fi
case "$GITEA_URL" in http://*|https://*) ;; *) die "GITEA_URL must start with http:// or https://";; esac

log "installing base packages"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends \
  ca-certificates curl git jq unzip xz-utils build-essential pkg-config make python3 protobuf-compiler

log "installing Node.js ${NODE_VERSION}"
curl -fsSL "${NODE_MIRROR}/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-arm64.tar.xz" -o /tmp/node.tar.xz
rm -rf /usr/local/node
mkdir -p /usr/local/node
tar -C /usr/local/node --strip-components=1 -xJf /tmp/node.tar.xz
rm -f /tmp/node.tar.xz
ln -sf /usr/local/node/bin/node /usr/local/bin/node
ln -sf /usr/local/node/bin/npm /usr/local/bin/npm
ln -sf /usr/local/node/bin/npx /usr/local/bin/npx
node --version
NODE_MAJOR="$(node -p 'process.versions.node.split(".")[0]')"
[ "$NODE_MAJOR" -ge 22 ] || die "Node.js 22+ is required for runner actions (found $(node --version))"

if ! command -v bun >/dev/null 2>&1; then
  log "installing Bun"
  npm install -g bun@1.4.3 --registry="$NPM_REGISTRY"
  # The Node tarball's npm uses /usr/local/node as its global prefix, which is
  # not on the runner PATH; expose the binaries next to node/npm.
  for b in bun bunx; do
    [ -x "/usr/local/node/bin/$b" ] && ln -sf "/usr/local/node/bin/$b" "/usr/local/bin/$b"
  done
fi
bun --version
protoc --version

if ! id "$RUNNER_USER" >/dev/null 2>&1; then
  log "creating system user $RUNNER_USER"
  useradd --system --create-home --home-dir "$RUNNER_HOME" --shell /bin/bash "$RUNNER_USER"
fi
install -d -o "$RUNNER_USER" -g "$RUNNER_USER" -m 0755 \
  "$RUNNER_HOME" "$RUNNER_HOME/logs" "$RUNNER_HOME/cache" "$RUNNER_HOME/.cargo" "$RUNNER_HOME/go" "$RUNNER_HOME/go-build"

log "installing Go toolchain"
if [ -z "$GO_VERSION" ]; then
  GO_VERSION="$(curl -fsSL 'https://go.dev/VERSION?m=text' | head -n1 | sed 's/^go//')"
fi
if [ ! -x /usr/local/go/bin/go ]; then
  if [ -n "$GO_TARBALL" ] && [ -f "$GO_TARBALL" ]; then
    echo "using pre-downloaded Go tarball $GO_TARBALL"
    rm -rf /usr/local/go
    tar -C /usr/local -xzf "$GO_TARBALL"
  else
    tmp="$(mktemp -d)"
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-arm64.tar.gz" -o "$tmp/go.tgz"
    rm -rf /usr/local/go
    tar -C /usr/local -xzf "$tmp/go.tgz"
    rm -rf "$tmp"
  fi
fi
ln -sf /usr/local/go/bin/go /usr/local/bin/go
ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt

if [ "$WITH_RUST" = "1" ] && [ ! -x /usr/local/cargo/bin/cargo ]; then
  log "installing Rust toolchain (minimal profile)"
  export RUSTUP_HOME=/usr/local/rustup CARGO_HOME=/usr/local/cargo
  if [ -n "$RUSTUP_DIST_SERVER" ]; then export RUSTUP_DIST_SERVER; fi
  if [ -n "$RUSTUP_UPDATE_ROOT" ]; then export RUSTUP_UPDATE_ROOT; fi
  if [ -n "$RUSTUP_INIT" ] && [ -x "$RUSTUP_INIT" ]; then
    echo "using pre-downloaded rustup-init $RUSTUP_INIT"
    "$RUSTUP_INIT" -y --profile minimal --no-modify-path
  else
    curl -fsSL https://sh.rustup.rs -o /tmp/rustup.sh
    sh /tmp/rustup.sh -y --profile minimal --no-modify-path
    rm -f /tmp/rustup.sh
  fi
  ln -sf /usr/local/cargo/bin/cargo /usr/local/bin/cargo
  ln -sf /usr/local/cargo/bin/rustc /usr/local/bin/rustc
  ln -sf /usr/local/cargo/bin/rustup /usr/local/bin/rustup
fi

if [ "$WITH_RUST" = "1" ]; then
  export RUSTUP_HOME=/usr/local/rustup CARGO_HOME=/usr/local/cargo
  if [ -n "$RUSTUP_DIST_SERVER" ]; then export RUSTUP_DIST_SERVER; fi
  if [ -n "$RUSTUP_UPDATE_ROOT" ]; then export RUSTUP_UPDATE_ROOT; fi
  rustup component add rustfmt clippy
fi

log "installing gitea-runner ${RUNNER_VERSION}"
if [ -n "$RUNNER_BIN" ] && [ -x "$RUNNER_BIN" ]; then
  install -m 0755 "$RUNNER_BIN" /usr/local/bin/gitea-runner
else
  runner_tmp="$(mktemp)"
  curl -fsSL "https://gitea.com/gitea/runner/releases/download/v${RUNNER_VERSION}/gitea-runner-${RUNNER_VERSION}-linux-arm64" -o "$runner_tmp"
  install -m 0755 "$runner_tmp" /usr/local/bin/gitea-runner
  rm -f "$runner_tmp"
fi
install -m 0755 "$HERE/bootstrap.sh" /usr/local/bin/gitea-runner-bootstrap

if [ -z "$SIDECAR_BIN" ] && [ -d "$HERE/sidecar" ] && command -v go >/dev/null 2>&1; then
  log "building status sidecar from source"
  SIDECAR_BIN="$(mktemp)"
  ( cd "$HERE/sidecar" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o "$SIDECAR_BIN" . )
fi
[ -n "$SIDECAR_BIN" ] && [ -x "$SIDECAR_BIN" ] || die "SIDECAR_BIN is required (pass a pre-built arm64 gitea-runner-status binary or run from a checkout with Go)"
install -m 0755 "$SIDECAR_BIN" /usr/local/bin/gitea-runner-status

log "writing /etc/gitea-runner/runner.env"
install -d -m 0750 /etc/gitea-runner
umask 077
{
  printf "gitea_url='%s'\n" "$GITEA_URL"
  printf "registration_token='%s'\n" "$REGISTRATION_TOKEN"
  printf "runner_name='%s'\n" "$RUNNER_NAME"
  printf "runner_labels='%s'\n" "$RUNNER_LABELS"
  printf "runner_capacity='%s'\n" "$RUNNER_CAPACITY"
  printf "status_port='%s'\n" "$STATUS_PORT"
} > /etc/gitea-runner/runner.env
chmod 0600 /etc/gitea-runner/runner.env

log "writing systemd units"
cat > /etc/systemd/system/gitea-runner.service <<EOF
[Unit]
Description=Gitea Actions runner (arm64 host mode, incus-fleet companion)
Documentation=https://github.com/mickeyzzc/incus-fleet
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$RUNNER_USER
Group=$RUNNER_USER
Environment=HOME=$RUNNER_HOME
Environment=FLEET_CONFIG=/etc/gitea-runner/runner.env
Environment=RUNNER_HOME=$RUNNER_HOME
Environment=RUNNER_USER=$RUNNER_USER
Environment=RUNNER_BIN=/usr/local/bin/gitea-runner
ExecStartPre=+/usr/local/bin/gitea-runner-bootstrap
ExecStart=/usr/local/bin/gitea-runner -c $RUNNER_HOME/config.yaml daemon
Restart=always
RestartSec=5s
TimeoutStopSec=120s
Nice=5
CPUQuota=300%
MemoryHigh=1500M
MemoryMax=1800M
IOWeight=50
NoNewPrivileges=true
PrivateTmp=true
ProtectHome=read-only
ProtectKernelTunables=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
EOF

cat > /etc/systemd/system/gitea-runner-status.service <<EOF
[Unit]
Description=Gitea runner status page (arm64 companion)
After=gitea-runner.service
Wants=gitea-runner.service

[Service]
Type=simple
ExecStart=/usr/local/bin/gitea-runner-status
Environment=STATUS_ADDR=:$STATUS_PORT
Environment=RUNNER_HOME=$RUNNER_HOME
Environment=RUNNER_METRICS=http://127.0.0.1:9101
Environment=FLEET_CONFIG=/etc/gitea-runner/runner.env
Restart=always
RestartSec=5s
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
NoNewPrivileges=true
ReadOnlyPaths=/etc/gitea-runner
ReadWritePaths=$RUNNER_HOME

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable --now gitea-runner.service gitea-runner-status.service

log "waiting for the status page on :$STATUS_PORT"
i=0
while [ "$i" -lt 90 ]; do
  if curl -fsS "http://127.0.0.1:${STATUS_PORT}/healthz" >/dev/null 2>&1; then
    echo "gitea-runner is healthy"
    systemctl --no-pager --lines=0 status gitea-runner.service gitea-runner-status.service || true
    echo "status page: http://$(hostname -I | awk '{print $1}'):${STATUS_PORT}/"
    exit 0
  fi
  i=$((i + 1))
  sleep 1
done

echo "runner did not become healthy within 90s" >&2
journalctl -u gitea-runner -n 60 --no-pager >&2 || true
journalctl -u gitea-runner-status -n 30 --no-pager >&2 || true
exit 1