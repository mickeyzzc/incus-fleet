#!/bin/sh
# Manual install/repair entry point. The fleet task installer does NOT run this
# script: it injects /etc/fleet-plugin/config.env and probes /healthz. The
# image's systemd unit already contains the bootstrap, so this script only
# enables and starts the units and waits for the status sidecar.
set -eu

RUNNER_BIN=/usr/local/bin/gitea-runner
STATUS_BIN=/usr/local/bin/gitea-runner-status
[ -x "$RUNNER_BIN" ] || { echo "install: $RUNNER_BIN missing from the plugin image" >&2; exit 1; }
[ -x "$STATUS_BIN" ] || { echo "install: $STATUS_BIN missing from the plugin image" >&2; exit 1; }
[ -s /etc/fleet-plugin/config.env ] || { echo "install: /etc/fleet-plugin/config.env is empty; install through fleet or write it first" >&2; exit 1; }

systemctl daemon-reload
systemctl enable --now gitea-runner.service gitea-runner-status.service

i=0
while [ "$i" -lt 60 ]; do
  if curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1; then
    echo "install: gitea-runner healthy on :8080"
    exit 0
  fi
  i=$((i + 1))
  sleep 1
done

echo "install: /healthz did not become healthy within 60s" >&2
systemctl status gitea-runner.service gitea-runner-status.service --no-pager >&2 || true
journalctl -u gitea-runner -n 40 --no-pager >&2 || true
exit 1