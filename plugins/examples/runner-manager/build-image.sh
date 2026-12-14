#!/usr/bin/env bash
# Build the two images the runner-manager plugin needs:
#
#   runner-manager-<arch>   the long-lived manager (this repository's Go binary)
#   scout-runner-<arch>     the disposable worker (gitea runner, ephemeral mode)
#
# Run on an Incus node (root or incus-admin). The worker image is derived from
# the existing gitea-runner image so the runner binary and toolchains are not
# downloaded twice.
#
# Required for the worker image:
#   MANAGER_URL   address the worker can reach the manager at, for example
#                 http://10.0.0.10:8090 (the manager's bridge address)
#   CLAIM_SECRET  same value as the manager's claim_secret
#
# Optional:
#   IMAGE_ALIAS / WORKER_ALIAS / BASE_IMAGE / WORKER_BASE_IMAGE / PUBLISH / KEEP
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INCUS="${INCUS:-incus}"
BASE_IMAGE="${BASE_IMAGE:-debian/13}"
WORKER_BASE_IMAGE="${WORKER_BASE_IMAGE:-gitea-runner-amd64}"
IMAGE_ALIAS="${IMAGE_ALIAS:-runner-manager-amd64}"
WORKER_ALIAS="${WORKER_ALIAS:-scout-runner-amd64}"
MANAGER_URL="${MANAGER_URL:-}"
CLAIM_SECRET="${CLAIM_SECRET:-}"
PUBLISH="${PUBLISH:-1}"
KEEP="${KEEP:-0}"
BUILD_NAME="runner-manager-build-$$"
WORKER_BUILD_NAME="scout-runner-build-$$"

cleanup() {
  if [ "$KEEP" != "1" ]; then
    $INCUS delete --force "$BUILD_NAME" >/dev/null 2>&1 || true
    $INCUS delete --force "$WORKER_BUILD_NAME" >/dev/null 2>&1 || true
  else
    echo "build containers kept: $BUILD_NAME $WORKER_BUILD_NAME" >&2
  fi
}
trap cleanup EXIT

log() { printf '\n==> %s\n' "$*"; }

log "building the manager binary for linux/amd64"
BIN="$HERE/dist/runner-manager"
mkdir -p "$HERE/dist"
( cd "$HERE" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$BIN" . )

log "creating the manager container from $BASE_IMAGE"
$INCUS launch "$BASE_IMAGE" "$BUILD_NAME"

log "installing the manager into the image"
$INCUS file push "$BIN" "$BUILD_NAME/usr/local/bin/runner-manager"
$INCUS file push "$HERE/runner-manager.service" "$BUILD_NAME/etc/systemd/system/runner-manager.service"
$INCUS exec "$BUILD_NAME" -- bash -euc '
  id runner-manager >/dev/null 2>&1 || useradd --system --home /var/lib/runner-manager --shell /usr/sbin/nologin runner-manager
  install -d -o runner-manager -g runner-manager /var/lib/runner-manager /etc/fleet-plugin
  chmod 0755 /usr/local/bin/runner-manager
  systemctl enable runner-manager.service >/dev/null
'

if [ "$PUBLISH" = "1" ]; then
  log "publishing $IMAGE_ALIAS"
  $INCUS stop "$BUILD_NAME" --force >/dev/null 2>&1 || true
  $INCUS publish "$BUILD_NAME" --alias "$IMAGE_ALIAS" --reuse
fi

if [ -z "$MANAGER_URL" ] || [ -z "$CLAIM_SECRET" ]; then
  log "MANAGER_URL or CLAIM_SECRET is empty: skipping the worker image"
  log "re-run with MANAGER_URL=http://<manager-address>:8090 CLAIM_SECRET=<secret> to build $WORKER_ALIAS"
  exit 0
fi

log "deriving the worker image from $WORKER_BASE_IMAGE"
$INCUS copy "$WORKER_BASE_IMAGE" "$WORKER_BUILD_NAME"
$INCUS exec "$WORKER_BUILD_NAME" -- bash -euc '
  rm -f /etc/systemd/system/gitea-runner.service /etc/systemd/system/gitea-runner-status.service
  systemctl disable gitea-runner.service >/dev/null 2>&1 || true
  systemctl disable gitea-runner-status.service >/dev/null 2>&1 || true
  install -d /etc/fleet-plugin
'
$INCUS file push "$HERE/worker-bootstrap.sh" "$WORKER_BUILD_NAME/usr/local/bin/worker-bootstrap"
$INCUS file push "$HERE/worker-runner.service" "$WORKER_BUILD_NAME/etc/systemd/system/gitea-runner-worker.service"
$INCUS exec "$WORKER_BUILD_NAME" -- bash -euc "
  cat > /etc/fleet-plugin/worker.env <<ENV
MANAGER_URL=$MANAGER_URL
CLAIM_SECRET=$CLAIM_SECRET
ENV
  chmod 0600 /etc/fleet-plugin/worker.env
  chmod 0755 /usr/local/bin/worker-bootstrap
  systemctl enable gitea-runner-worker.service >/dev/null
  python3 -c 'import sys' >/dev/null 2>&1 || apt-get install -y --no-install-recommends python3 >/dev/null
"

if [ "$PUBLISH" = "1" ]; then
  log "publishing $WORKER_ALIAS"
  $INCUS stop "$WORKER_BUILD_NAME" --force >/dev/null 2>&1 || true
  $INCUS publish "$WORKER_BUILD_NAME" --alias "$WORKER_ALIAS" --reuse
fi

log "done: manager=$IMAGE_ALIAS worker=$WORKER_ALIAS"