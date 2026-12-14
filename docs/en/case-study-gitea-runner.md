**English** | [中文](../zh/case-study-gitea-runner.md)

# Turn an Incus cluster into a CI fleet: incus-fleet × Gitea Actions

> A community case study for incus-fleet. Addresses, hostnames, organization
> names and credentials are examples (RFC 5737 documentation addresses and
> `example.com`); screenshots are redacted.

## In one sentence

Use the incus-fleet plugin system to deploy a Gitea Actions runner — with Go,
Rust and Node toolchains — as a managed service instance in an Incus cluster,
then add an arm64 runner on a Raspberry Pi 400 with the same bootstrap and
status page. Both architectures run CI on a self-hosted Gitea.

## Why

The studio hosts code on a self-hosted Gitea. CI needs two kinds of machines:

- **x86_64** for Go/Rust/Node builds, tests and packaging;
- **arm64** to verify cross-built artifacts on real ARM hardware.

The old runners were a container on an office Windows machine (offline when the
machine sleeps) and a hand-installed runner on a Raspberry Pi. We wanted runners
to be **managed services**: one-click deployment, health, visible in the fleet
UI, and self-healing after a reboot.

The incus-fleet plugin contract covers exactly that: deploy an instance, inject
configuration, probe `/healthz`, and proxy a UI. No fleet core changes are
needed.

## Architecture

```mermaid
flowchart LR
  subgraph Gitea["Gitea (example.com)"]
    Q[Job queue]
    R[Runner registry]
  end
  subgraph Fleet["incus-fleet"]
    C[Catalog / install task]
    H[Health probe]
    U[/plugin-ui/gitea-runner/]
  end
  subgraph C62["Incus cluster (amd64)"]
    A["gitea-runner container<br/>host mode · Go/Rust/Node"]
    S["status sidecar :8080"]
    A --- S
  end
  P["Raspberry Pi 400 (arm64)<br/>native runner + sidecar :8081"]
  C -->|create + inject| A
  H -->|GET /healthz| S
  H -->|GET /healthz| P
  A -->|register + poll| Gitea
  P -->|register + poll| Gitea
  U --> S
```

Design choices:

- **Runner and sidecar are separate.** The runner speaks the Gitea protocol; the
  sidecar owns the fleet health endpoint, the Prometheus proxy and a human
  status page.
- **Host mode.** Jobs run directly in the service instance, so the image can
  ship a stable toolchain and the runner needs no Docker daemon, privileged
  container or nested virtualization.
- **One-time registration.** The registration token is used once; `.runner`
  lives on the instance and survives service restarts.
- **Same contract on both architectures.** Same runner version, same bootstrap,
  same label convention.

## The plugin

### Image

`build-image.sh` builds a local Incus image:

| Layer | Contents |
| --- | --- |
| Base | Debian 13 system container |
| Tools | Git, curl, jq, build-essential, make, cmake, Python 3 |
| Languages | Go (latest stable at build time), Rust (rustup minimal + rustfmt/clippy) |
| Node | Official 22 LTS tarball (not the distribution's npm package tree) |
| Bun | 1.4.3, for the Vue/Vitest jobs |
| protoc | Debian `protobuf-compiler`, for the Rust agent's `prost-build` |
| Runner | `gitea-runner` v6.2.0 |
| Sidecar | ~9 MB static Go binary |
| Boot | `gitea-runner-bootstrap` + two enabled systemd units |

The image is published as a cluster-local alias (`gitea-runner-amd64`), not an
OCI registry image. Fleet resolves the alias and can copy it from another online
fleet cluster if it is missing.

### Install chain

Fleet installs the plugin as a checkpointed host task: validate → placement →
image → data_disk → format_mount → create_instance → inject_config → health →
activate_wiring → publish. This plugin uses no data disk and declares no fleet
core wiring.

- `inject_config` writes the manifest templates to
  `/etc/fleet-plugin/config.env`;
- the image bootstrap waits for that file, writes `config.yaml`, registers once,
  then starts the daemon as the unprivileged `runner` user;
- `health` probes the sidecar's `/healthz`; it returns 200 only when the runner
  is registered and its own `/readyz` is ready;
- `publish` records the plugin, issues a scoped `read:plugins` token and mounts
  the same-origin UI at `/plugin-ui/gitea-runner/`.

### The sidecar

The runner has `/readyz`, `/healthz` and Prometheus `/metrics`, but they listen
on loopback and the Prometheus text is not meant for humans. The sidecar:

1. polls `/readyz` and translates it into fleet's health contract;
2. reads name/labels/address from `.runner` — **never the token**;
3. renders a status page (state, capacity, job counters, uptime) and proxies
   `/metrics`.

## Deployment

### 1. Build the image

```bash
cd plugins/examples/gitea-runner
sudo RUNNER_VERSION=6.2.0 ./build-image.sh
# image alias: gitea-runner-amd64
```

The script verifies `gitea-runner --version`, `go version`, `cargo --version`
and `node --version`, then stops the build container and publishes the alias.

<!-- screenshot: 01-plugin-store -->
![The plugin in the fleet store](images/case-runner/01-plugin-store.png)

### 2. Install from fleet

Choose **Gitea Actions Runner** and fill in:

| Field | Example |
| --- | --- |
| Gitea URL | `http://gitea.example.com:3000` |
| Registration token | one-time token (valid for one hour) |
| Runner name | `fleet-runner-amd64` |
| Labels | `fleet-linux-amd64:host` |
| Capacity | `2` |

Pick the cluster, member and `incusbr0`; this run used 4 vCPU, 4 GiB RAM and a
40 GiB root disk. The status sidecar always listens on `:8080`, matching the
plugin's proxy port.

<!-- screenshot: 02-install-form -->
![Install wizard](images/case-runner/02-install-form.png)

```text
validate → placement → image → data_disk → format_mount
→ create_instance → inject_config → health → activate_wiring → publish
```

This install hit a cross-cluster alias conflict in the image step; creating the
alias manually and resuming the task completed the remaining steps.

### 3. Result

The plugin list shows the runner healthy; Gitea's *Admin → Actions → Runners*
shows it online.

<!-- screenshot: 03-installed-health -->
![Plugin health in the fleet list](images/case-runner/03-installed-health.png)

### 4. Status page and health probe

<!-- screenshot: 04-runner-status -->
![Runner status page](images/case-runner/04-runner-status.png)

Everything on the page comes from the local runner: `/readyz`, `/metrics` and
`.runner`. It never shows the registration token and needs no Gitea admin
credentials.

## arm64: Raspberry Pi 400

The Pi 400 (4 GB, Debian 13 aarch64) is a LAN E2E target for the Reach project,
so CI must not starve it. The native runner therefore:

- runs as a dedicated `gitea-runner` user with no sudo;
- is limited by systemd: `CPUQuota=300%`, `MemoryHigh=1500M`,
  `MemoryMax=1800M`, `Nice=5`;
- exposes the same status page on `:8081`.

`install-native-arm64.sh` installs Debian packages, Go, Rust (optional), the
runner and the sidecar, writes a 0600 `/etc/gitea-runner/runner.env`, and enables
both units. A registration token is only needed for the first registration.

<!-- screenshot: 05-gitea-runners -->
![Both runners in Gitea](images/case-runner/05-gitea-runners.png)

## Two-architecture smoke test

The demo repository has a single workflow with two jobs:

```yaml
name: runner-smoke
on: workflow_dispatch
jobs:
  fleet-linux-amd64:
    runs-on: fleet-linux-amd64
    steps:
      - run: |
          uname -a
          go version
          node --version
          rustc --version || true
          echo "SMOKE_OK amd64"
  fleet-linux-arm64:
    runs-on: fleet-linux-arm64
    steps:
      - run: |
          uname -a
          go version
          node --version
          rustc --version || true
          echo "SMOKE_OK arm64"
```

<!-- screenshot: 06-workflow-green -->
![Both jobs green](images/case-runner/06-workflow-green.png)

## Dogfooding: the fleet project's own CI

We then pushed incus-fleet itself to an internal Gitea mirror and ran a Gitea
Actions workflow on the `gitea-ci` branch. All five jobs ran on the fleet
runners:

| Job | Runner | Time |
| --- | --- | --- |
| Secret scan | `fleet-linux-amd64` | 20s |
| Go build, test, coverage | `fleet-linux-amd64` | 49s |
| Go build, test | `fleet-linux-arm64` (rpi400) | 1m53s |
| Vue lint, typecheck, test, build | `fleet-linux-amd64` | 2m10s (77 files / 787 tests) |
| Rust agent fmt, clippy, test | `fleet-linux-amd64` | 1m8s |

**Run #7: 5 jobs, 2 dependencies, 100% success in 4m20s.**

<!-- screenshot: 07-fleet-ci -->
![The fleet project's green Gitea CI](images/case-runner/07-fleet-ci.png)

Dogfooding surfaced three differences that only a real CI sees:

1. Gitea's `REQUIRE_SIGNIN_VIEW=true` means checkout must carry a run token
   (`secrets.GITHUB_TOKEN` / `GITEA_TOKEN`); anonymous clone fails.
2. Vitest 5 workers fail on Node 20.19 with
   `Cannot read properties of undefined (reading 'bind')`; Node 22 runs all
   77 files / 787 tests.
3. Go's `TestWriterCloseWithQueuedBatch` in `internal/remotewrite` exposed a
   real close race: if `run` selects `stop` before receiving the queued item,
   the spool entry is never flushed. Serializing the amd64 backend → frontend →
   agent jobs with `needs` worked around it; the writer now drains the queue on
   stop/cancel (PR #36).

Host-mode Go coverage is **89.5%**, 0.5 points below the GitHub CI's 90% gate:
a few privileged/environment-specific tests are skipped in the container. The
Gitea workflow uses an 89% floor for this environment; the GitHub CI stays at
90%.

## Long-term operation

- **Restart**: both units use `Restart=always`; the container starts with the
  host and fleet's health probe returns to healthy.
- **Upgrade the runner**: rebuild the image with a new `RUNNER_VERSION`,
  republish the alias, then reinstall/restart the plugin instance. `.runner`
  is preserved as long as the instance is kept.
- **Toolchains**: rebuild the image. Go/Rust/Cargo caches live in the runner
  home and survive service restarts.
- **Labels**: do not claim `ubuntu-latest` on a host runner. This case uses
  `fleet-linux-amd64` / `fleet-linux-arm64` so existing repository-level
  `linux-amd64` runners and workflows are not captured by accident.
- **Logs**: `journalctl -u gitea-runner`; per-job copies are kept for seven
  days under `/var/lib/gitea-runner/logs/`.
- **Metrics**: `/metrics` exposes the runner's own counters; the sidecar's
  `/healthz` is a ready-made probe.

## Limitations and next steps

- **Host mode has no Docker**: `container:` jobs and Docker actions need a
  VM-based or nested-Docker runner.
- **Trust boundary**: a CI runner executes repository code. Use it for trusted
  internal repositories; public pull requests need an ephemeral, isolated runner
  with no fleet/LAN credentials.
- **Image distribution**: the current image is a cluster-local alias; installing
  on another cluster relies on fleet's alias import.
- **Next**: extend the plugin contract to VMs (or nested containers) for a
  Docker-capable / ephemeral runner, with the same labels and status page.

## Reproduce

1. Build the image on an Incus node: `build-image.sh`.
2. Pack and place the plugin: `build.sh` → extract the archive into
   `plugins.dir/gitea-runner/`.
3. Create a Gitea runner registration token.
4. Install from the fleet store with URL/token/name/labels/capacity.
5. Run `install-native-arm64.sh` on the arm64 host.
6. Dispatch `runner-smoke` and confirm each job lands on the expected
   architecture.

## Ephemeral variant: runner manager

The long-lived runner above is the right shape for a trusted internal queue. For
untrusted work, or to scale to zero, install the runner-manager plugin instead:
it keeps one manager instance and leases one worker per queued job. The worker
registers with `--ephemeral`, runs exactly one job and exits; fleet deletes it.
See [the plugin README](../plugins/examples/runner-manager/README.md) and
[instance leases](plugins.md#12-instance-leases).
