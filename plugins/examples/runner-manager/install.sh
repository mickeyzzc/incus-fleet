#!/bin/sh
# Manual install/repair entry point. fleet creates the instance, injects
# /etc/fleet-plugin/config.env and probes /healthz; this script only enables
# the unit when someone installs the image by hand.
set -eu

[ -x /usr/local/bin/runner-manager ] || { echo "install: /usr/local/bin/runner-manager missing from the image" >&2; exit 1; }
[ -s /etc/fleet-plugin/config.env ] || { echo "install: /etc/fleet-plugin/config.env is empty; write it first" >&2; exit 1; }

systemctl daemon-reload
systemctl enable --now runner-manager.service

i=0
while [ "$i" -lt 60 ]; do
  if curl -fsS http://127.0.0.1:8090/healthz >/dev/null 2>&1; then
    echo "install: runner-manager healthy on :8090"
    exit 0
  fi
  i=$((i + 1))
  sleep 1
done

echo "install: /healthz did not become healthy within 60s" >&2
journalctl -u runner-manager -n 40 --no-pager >&2 || true
exit 1
