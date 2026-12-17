# Gitea runner manager — incus-fleet plugin

Runs each Gitea Actions job in a **disposable fleet lease**: the manager stays
small and long-lived, and a worker exists only while a job needs it. Workers
scale to zero when the queue is empty, and an expired worker is deleted by fleet
even if the manager dies.

> Status: community plugin (`tier: community`). It uses two documented
> capabilities — deploy an instance and borrow leases — and changes no fleet
> core behavior.

## Why a manager instead of one long-lived runner

A permanent runner holds a credential that can accept any matching job, and it
keeps a full toolchain resident. A per-job lease gives:

- **Isolation**: the worker is created for one job, registers as an ephemeral
  runner, runs that job, and exits. Gitea revokes the registration credential as
  soon as the job is assigned.
- **Scale to zero**: no worker, no cost, when nothing is queued.
- **No credential sprawl**: the worker holds neither the fleet token nor the
  Gitea API token. It claims one single-use registration token from the manager.
- **Fleet-owned accounting**: budget, TTL, cleanup and audit live in fleet, so a
  buggy manager cannot leak workers silently.

## How it works

```text
Gitea ──workflow_job(queued)──▶ manager (plugin instance)
                                  │  mint repo registration token
                                  │  POST /api/v1/plugins/runner-manager/leases
                                  ▼
                               fleet ──creates──▶ worker (ephemeral lease)
                                  ▲                  │ claim token from manager
                                  │                  │ register --ephemeral
                                  └── deletes on ────┘ run one job, exit
                                      completion/TTL
```

The worker never talks to fleet. The manager never talks to Incus. Fleet never
sees the Gitea token.

## Build

On an Incus node:

```bash
# 1. Runner-manager image (this directory)
sudo ./build-image.sh

# 2. Worker image, derived from the gitea-runner image
sudo MANAGER_URL=http://<manager-bridge-address>:8090 \
     CLAIM_SECRET=<random> \
     ./build-image.sh
```

The worker image bakes `MANAGER_URL` and `CLAIM_SECRET` into
`/etc/fleet-plugin/worker.env`; the manager reads the same secret from its own
`config.env`. Rebuild the worker image when either value changes.

## Package and install

```bash
./build.sh                          # dist/runner-manager.fleetplugin
sudo mkdir -p /home/incus/data/plugins/runner-manager
sudo tar -xzf dist/runner-manager.fleetplugin -C /home/incus/data/plugins/runner-manager
```

Then install it from *Plugins → Catalog* and fill in the templates:

| Template | Value |
| --- | --- |
| `fleet_url` | fleet base URL reachable from the plugin instance |
| `fleet_token` | plugin API token with `read:leases`, `write:leases` |
| `gitea_url` | Gitea base URL |
| `gitea_token` | token allowed to read repo runner registration tokens |
| `gitea_repo` | `MiBeeStudio/mibeescout` |
| `runner_labels` | `scout-android` |
| `worker_image` | alias built above |
| `worker_cpu` | worker vCPU count (default `6`) |
| `worker_memory_mb` | worker memory in MiB (default `6144`) |
| `worker_disk_gb` | worker root disk in GiB (default `40`) |
| `claim_secret` | same value as the worker image |
| `webhook_secret` | shared secret configured on the Gitea webhook |

> The task-based installer does not return a one-time token
> (`docs/plugins.md` §11), so create the `fleet_token` by hand in
> *Users → API tokens*. Both `claim_secret` and `webhook_secret` must be
> random values; the manager refuses unsigned webhooks.

Each lease request carries the configured worker CPU, memory and root disk
(`worker_cpu`, `worker_memory_mb`, `worker_disk_gb`). Keep those values inside
the manifest's `capabilities.leases` budget; the shipped manifest permits one
6 vCPU / 6 GiB worker at a time so a single node is not oversubscribed.

## Gitea webhook

Add a repository webhook:

- URL: `http://<manager-bridge-address>:8090/webhook/gitea`
- Secret: the same `webhook_secret`
- Events: **Workflow jobs** (`workflow_job`), plus workflow runs if desired

The manager reacts to `queued` (create a lease) and `completed` (release it).
A missed `completed` event is not fatal: the lease TTL reaps the worker.

### Polling fallback (enabled by default)

Gitea refuses to deliver webhooks to private LAN addresses under its default
`[webhook] ALLOWED_HOST_LIST` setting, so the manager also polls:

- every `poll_interval` (default `15s`) it lists queued runs and their jobs
  through `/api/v1/repos/{repo}/actions/runs?status=queued` and
  `/actions/runs/{id}/jobs`, oldest job first, matching Gitea's assignment
  order;
- jobs matching `runner_labels` get a lease (the `job:<id>` idempotency key
  keeps webhook and poller from creating two workers); when the manifest
  quota is full the remaining queued jobs wait for a later poll;
- active leases are released once their annotated job reaches a terminal
  status, or after two consecutive polls find the worker gone from the repo
  runner list while no claim is pending (a worker may legally be handed a
  different queued job by Gitea, and ephemeral runners disappear on exit).

Set `poll_interval='0'` to disable polling when webhooks work.

## Verify

```bash
curl -fsS http://<manager>:8090/healthz
# queued job → one lease
curl -fsS http://<fleet>:8080/api/v1/leases -H "Authorization: Bearer <operator token>"
# worker exits after its job → lease released, instance deleted
```

The manager's status page (`/`) lists active leases and pending claims.

## Limits

- Host-mode workers have no Docker daemon, so `container:` jobs and Docker
  actions need a VM-based worker image.
- The claim endpoint is protected by a shared secret, not by mutual TLS. Anyone
  who can read the worker image can claim a token before the worker does; keep
  the image private and rotate the secret when it leaks.
- One manager serves one repository. Run one manager per repository (or extend
  `gitea_repo` to a list) before sharing it across teams.
- The manager uses `python3` in the worker to parse the claim response. The
  Debian-based worker image installs it during the build.
