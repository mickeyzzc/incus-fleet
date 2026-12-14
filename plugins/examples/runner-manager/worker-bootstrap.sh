#!/usr/bin/env bash
# Worker bootstrap: claim a one-time registration token from the manager, then
# register an ephemeral runner. Runs inside the leased container; holds no
# fleet credential and no long-lived Gitea credential.
set -euo pipefail

log() { printf '\n==> %s\n' "$*"; }

: "${MANAGER_URL:?MANAGER_URL must be baked into the worker image}"
CLAIM_SECRET="${CLAIM_SECRET:-}"
INSTANCE="$(hostname)"
RUNNER_BIN="${RUNNER_BIN:-/usr/local/bin/gitea-runner}"
RUNNER_HOME="${RUNNER_HOME:-/var/lib/gitea-runner}"
RUNNER_USER="${RUNNER_USER:-runner}"

payload=""
for attempt in $(seq 1 60); do
  payload="$(curl -fsS -H "X-Claim-Secret: $CLAIM_SECRET" \
    "$MANAGER_URL/claim?instance=$INSTANCE" 2>/dev/null || true)"
  [ -n "$payload" ] && break
  log "waiting for the manager to hand out a claim ($attempt/60)"
  sleep 2
done
[ -n "$payload" ] || { log "no claim after 120s"; exit 1; }

read -r GITEA_URL TOKEN LABELS <<EOF
$(printf '%s' "$payload" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d["gitea_url"], d["token"], ",".join(d["labels"]))')
EOF
[ -n "$TOKEN" ] || { log "claim carried no token"; exit 1; }

mkdir -p "$RUNNER_HOME"
cat > "$RUNNER_HOME/config.yaml" <<CONFIG
log:
  level: info
runner:
  file: $RUNNER_HOME/.runner
  capacity: 1
  timeout: 3h
  fetch_timeout: 30s
  fetch_interval: 2s
cache:
  enabled: false
host:
  workdir_parent: $RUNNER_HOME
CONFIG
chown -R "$RUNNER_USER:$RUNNER_USER" "$RUNNER_HOME"
chmod 0600 "$RUNNER_HOME/config.yaml"

log "registering ephemeral runner $INSTANCE with $GITEA_URL (labels: $LABELS)"
su -s /bin/sh "$RUNNER_USER" -c "cd '$RUNNER_HOME' && '$RUNNER_BIN' register --no-interactive \
  --ephemeral --instance '$GITEA_URL' --token '$TOKEN' --name '$INSTANCE' \
  --labels '$LABELS' --config '$RUNNER_HOME/config.yaml'"

log "registration saved; the runner exits after one job"