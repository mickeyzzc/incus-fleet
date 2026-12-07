# Gitea Actions Runner — incus-fleet plugin

Deploy a **Gitea Actions runner** as a fleet-managed service instance. The
plugin image contains the runner, a small status/health sidecar and the
Go/Rust/Node toolchains used by the studio's repositories. Installing the
plugin from the fleet catalog creates one Incus container, injects the
registration settings, registers the runner with Gitea and keeps it alive
under systemd.

> Status: community plugin (`tier: community`). It uses only the public plugin
> contract: deploy an instance, inject `templates`, proxy the UI, probe
> `/healthz`. It declares no fleet core wiring.

## Why host mode?

The plugin runs the runner with **host labels** (`linux-amd64:host`, or
`linux-arm64:host` on the native companion). Jobs execute directly inside the
service container, so the image can ship a stable toolchain and the runner
needs neither a Docker daemon nor a privileged container. This keeps the
plugin installable through the current plugin contract, which creates system
containers.

Host mode is a good fit for trusted internal CI: Go, Rust, Node and shell
jobs. It is **not** suitable for untrusted public pull requests. Workflows
that use `container:` or Docker actions need a Docker-capable runner (see
[Limitations](#limitations)).

## How it works

```text
fleet catalog ──install──▶ Incus container (plugin image)
                              │
                              ├─ /etc/fleet-plugin/config.env   (templates)
                              ├─ gitea-runner.service           (host runner)
                              │    └─ bootstrap: register + daemon
                              └─ gitea-runner-status.service    (:8080)
                                   ├─ /healthz  → fleet health probe
                                   ├─ /metrics  → runner Prometheus proxy
                                   └─ /          status page via /plugin-ui
```

1. `build-image.sh` bakes the runner, sidecar, systemd units and toolchains
   into a local Incus image alias.
2. The fleet installer creates a container from that alias, injects the
   manifest templates into `/etc/fleet-plugin/config.env`, then probes
   `/healthz`.
3. `gitea-runner-bootstrap` waits for the injected file, writes
   `config.yaml`, registers once (`.runner`), and the daemon starts as the
   unprivileged `runner` user.
4. The sidecar exposes the fleet health endpoint and a human-readable status
   page; fleet proxies it at `/plugin-ui/gitea-runner/`.

The fleet **task installer does not execute `install.sh`**: it creates the
instance, injects configuration and probes health. The image must therefore
self-configure on boot. `install.sh` is kept as the manual/repair entry point.

## Requirements

- Incus cluster reachable by fleet (the plugin image is a local alias, no OCI
  registry is used).
- Gitea with Actions enabled (runner v6 requires Gitea 1.26.2+; tested with
  Gitea 28.4).
- A Gitea runner **registration token**: *Admin → Actions → Runners → Create
  new runner*. It expires after one hour; install promptly.
- Outbound network from the runner container to the Gitea URL.
- An image built for the cluster architecture (`amd64` by default).

## Build the image

Run on an Incus node (root or `incus-admin`):

```bash
cd plugins/examples/gitea-runner
sudo RUNNER_VERSION=6.2.0 ./build-image.sh
# -> image alias gitea-runner-amd64 on the local cluster
```

If the target node has no `debian/13` alias, point the build at an existing
Debian image fingerprint: `sudo BASE_IMAGE=<fingerprint> ./build-image.sh`.

The script downloads the runner release, builds the sidecar with Go (or uses
`SIDECAR_BIN`), installs Debian packages, Go (latest stable), Rust (minimal
profile) and Node from the distribution, verifies the toolchains, then
publishes the alias. Use `PUBLISH=0 KEEP=1` for debugging.

### Mirrors and offline builds

Slow or blocked upstreams can be bypassed without editing the script:

| Variable | Effect |
| --- | --- |
| `APT_MIRROR` / `APT_SECURITY_MIRROR` | rewrite the container's Debian sources |
| `GO_TARBALL` | use a pre-downloaded Go linux tarball instead of go.dev |
| `RUSTUP_INIT` | use a pre-downloaded rustup-init instead of sh.rustup.rs |
| `RUSTUP_DIST_SERVER` / `RUSTUP_UPDATE_ROOT` | rustup toolchain/update mirrors |
| `NPM_REGISTRY` | npm registry for the Bun install |

Example for a network where go.dev is slow:

```bash
sudo APT_MIRROR=http://mirrors.example.net/debian \
     GO_TARBALL=/tmp/go1.27.4.linux-amd64.tar.gz \
     RUSTUP_INIT=/tmp/rustup-init-amd64 \
     RUSTUP_DIST_SERVER=https://mirrors.example.net/rust-static \
     ./build-image.sh
```

The image is intentionally **not** shipped in the `.fleetplugin` archive: the
archive is metadata plus the install script, while the image lives in the
Incus cluster (or is imported from another fleet cluster by alias).

## Package and install

```bash
./build.sh                       # -> dist/gitea-runner.fleetplugin
sudo mkdir -p /home/incus/data/plugins/gitea-runner
sudo tar -xzf dist/gitea-runner.fleetplugin -C /home/incus/data/plugins/gitea-runner
```

The catalog is read on every request; no fleet restart is needed. Open
**Plugins → Store → Gitea Actions Runner** and fill in:

| Template | Meaning |
| --- | --- |
| `gitea_url` | Gitea base URL reachable from the instance |
| `registration_token` | One-time runner registration token |
| `runner_name` | Name shown in Gitea |
| `runner_labels` | Comma-separated labels, e.g. `fleet-linux-amd64:host` |
| `runner_capacity` | Concurrent jobs (1, 2 or 4) |

Choose the target cluster/member, network `incusbr0`, CPU/memory/disk. The
manifest defaults are 2 vCPU, 4 GiB, 40 GiB.

## Health and status

- `GET /healthz` — `200` only when the runner is registered and its own
  `/readyz` is ready; otherwise `503` with a reason. This is what fleet probes.
- `GET /metrics` — proxy of the runner's Prometheus endpoint.
- `GET /api/status` — JSON snapshot used by the page.
- `GET /` — status page (fleet proxy: `/plugin-ui/gitea-runner/`).

The page reads the runner name/labels from `.runner` and the counters from the
runner's metrics; **it never exposes the registration token**.

## Labels and toolchains

The image ships:

| Tool | Notes |
| --- | --- |
| Git, curl, jq, build-essential, pkg-config, make, cmake, Python 3 | Debian trixie packages |
| Go | latest stable at image build time, `/usr/local/go` |
| Rust | rustup minimal profile, `/usr/local/rustup` + `/usr/local/cargo` |
| Node.js + npm | official 22 LTS tarball (no Debian npm package bloat) |
| Bun | 1.4.3, used by the Vue/Vitest jobs |
| protoc | Debian `protobuf-compiler`, for the Rust agent's `prost-build` |

Host jobs do not get sudo. Tool caches live under the runner home
(`/var/lib/gitea-runner`), which survives service restarts but is removed if
the instance is deleted.

Use explicit labels in workflows:

```yaml
jobs:
  test:
    runs-on: fleet-linux-amd64
    steps:
      - run: uname -m && go version && node --version
```

Do not claim `ubuntu-latest` for a host-mode runner: a workflow that expects a
container image or Docker actions would fail.

## Long-term operation

- systemd `Restart=always`; the runner reconnects after network or Gitea
  restarts.
- `.runner` is written under `/var/lib/gitea-runner`; a service restart does
  not re-register.
- Job logs: `journalctl -u gitea-runner` and
  `/var/lib/gitea-runner/logs/<time>-task-<id>.log` (7-day retention).
- Cache: `/var/lib/gitea-runner/cache` (`actions/cache`), Go module/build
  caches and Cargo caches under the runner home.
- Update: rebuild the image with a new `RUNNER_VERSION`, publish the alias,
  then reinstall/restart the plugin instance. Registration is preserved as
  long as the instance (and its `.runner`) is kept.
- Delete the instance (uninstall) after use; a reinstall needs a fresh
  registration token. The status page and Gitea admin page show the runner
  state.

> When changing a template value through the fleet API, send the full template
> map. The config endpoint fills omitted keys from the manifest defaults, which
> would reset values such as `gitea_url`.

## Native arm64 companion (Raspberry Pi)

`install-native-arm64.sh` installs the same runner directly on an aarch64
Debian host (for example a Raspberry Pi 400) without Incus or Docker. It uses
the same bootstrap, the same status sidecar and resource limits so a shared
host keeps headroom.

```bash
sudo GITEA_URL=http://gitea.example.com:3000 \
     REGISTRATION_TOKEN=... \
     RUNNER_NAME=fleet-runner-arm64 \
     ./install-native-arm64.sh
```

Defaults: label `fleet-linux-arm64:host`, capacity 1, status port 8081, CPU quota
300%, memory max 1800M. The installer also adds Node.js 22, Bun, protoc and the Rust
`rustfmt`/`clippy` components. The installer writes `/etc/gitea-runner/runner.env`
(0600) and enables both units. Re-running with an existing `.runner` does not
need a token.

## Security

- The runner daemon and all jobs run as the unprivileged `runner` (container)
  or `gitea-runner` (native) user; no sudo is installed or granted.
- The registration token is written to a root-only file and is only needed
  once; it expires in Gitea after one hour.
- The status sidecar reads `.runner` but never renders its token.
- A CI runner executes repository code: only enable it for repositories and
  contributors you trust. For public/untrusted PRs, use a VM-based or
  ephemeral runner with a disposable network and no access to the fleet/LAN
  control plane.

## Limitations

- Host mode only: no Docker daemon, no `container:` jobs, no Docker actions.
- The plugin installer currently creates system containers, not VMs. A
  VM-based Docker runner is a natural next step for untrusted workloads.
- The image alias must exist on the target cluster, or be importable from
  another online fleet cluster by alias.
- The image is rebuilt for toolchain updates; the plugin package itself is
  versioned independently.

## Uninstall

Fleet uninstall deletes the instance and revokes the plugin token. If the
runner was registered manually, remove it in *Admin → Actions → Runners*.
The native companion is removed with:

```bash
sudo systemctl disable --now gitea-runner.service gitea-runner-status.service
sudo rm -f /etc/systemd/system/gitea-runner.service /etc/systemd/system/gitea-runner-status.service
sudo rm -rf /etc/gitea-runner /var/lib/gitea-runner
```