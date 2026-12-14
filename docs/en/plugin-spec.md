# Fleet service plugin specification

**English** | [中文](../zh/plugin-spec.md)

A plugin is a service instance Fleet creates and manages. One-click install:

1. picks the online member with the lowest `max(memory ratio, storage ratio)`;
2. creates a container from the declared image with CPU/memory/disk/NIC defaults;
3. waits for an IPv4 address;
4. runs the install script inside the instance;
5. records `http://<ip>:<port>` as the upstream, issues a plugin-scoped token and
   mounts the UI at `/plugin/<id>`;
6. deletes the instance if any step fails.

> `manifest.yaml` (`schema: fleet-plugin/v1`) is now the canonical format; the
> `plugin.json` format below remains supported for connect-only entries.
> `scripts/pack-plugin.sh` writes a `manifest.yaml.sig` HMAC sidecar when a
> signing key is configured. See [the plugin system](plugins.md) for the full
> schema, task API and current limits.

## Layout

```text
my-plugin/
├── plugin.json      # required manifest
└── install.sh       # required when the plugin deploys an instance
```

## Manifest

```json
{
  "id": "hello",
  "name": "Hello service",
  "description": "Minimal example on port 8080.",
  "ui_path": "/plugin/hello",
  "wiring": "example.hello_url",
  "image": "debian/13",
  "default_cpu": "1",
  "default_memory": "512MiB",
  "default_disk": "10GiB",
  "default_network": "incusbr0",
  "port": 8080,
  "health_path": "/",
  "install_script_file": "install.sh"
}
```

| Field | Required | Notes |
| --- | --- | --- |
| `id` | yes | lowercase DNS label, unique |
| `name` | yes | display name |
| `description` | no | catalog card text |
| `ui_path` | yes | must start with `/plugin/` |
| `wiring` | no | e.g. `metrics.query_url`, `logs.query_url` |
| `image` | deploy | existing cluster image alias |
| `default_cpu` / `default_memory` / `default_disk` | deploy | resource defaults |
| `default_network` | deploy | usually `incusbr0` |
| `port` | deploy | service port used to build the upstream |
| `health_path` | no | health endpoint |
| `install_script_file` | deploy | relative path, no `..` |
| `upstream_hint` | connect-only | http(s) URL for existing services |

Supplying `upstream` at install time skips deployment and connects an existing service.

## Leases capability

A plugin that needs to run work in a guest asks fleet for a **lease** instead of
holding an Incus credential. The manifest declares a budget; fleet enforces it.

```yaml
capabilities:
  leases:
    images: [worker-amd64]          # required: image aliases the plugin may run
    clone_from: [worker-template]   # optional: instances it may clone
    max_concurrent: 4               # 1-32
    max_cpu: 16                     # optional total vCPU
    max_memory_mb: 32768            # optional total memory
    max_ttl_seconds: 3600           # 60-86400, ceiling per lease
    name_prefix: job                # optional lowercase label fragment
```

A plugin **MUST** obtain compute through this capability and **MUST NOT** embed
an Incus credential. Fleet **MUST** enforce all of the following:

1. Every lease carries a TTL; the reaper deletes the instance even when the
   plugin is stopped or its token is revoked.
2. Fleet generates the instance name (`<prefix>-<plugin>-<id>`); the caller
   cannot choose one.
3. No credential is injected into a lease. The plugin token stays in the plugin
   container; the worker receives nothing from fleet.
4. `images` and `clone_from` are allowlists. The image alias is resolved to a
   fingerprint at admission, like an install.
5. A lease attaches only to `plugins.leases.network` (a managed bridge). Host
   devices, privileged mode, nesting, overlay joins and `raw.*` config are
   rejected.
6. Quota is checked in the same transaction as the insert; exceeding it returns
   `429 lease_quota_exceeded`, never a 500.
7. Each transition is audited (`plugin.lease.create|release|expire`) and
   published as `plugin.lease_created|released|expired`.
8. A request may lower the declared ceilings; it may never raise them. TTL is
   clamped to the fleet ceiling and the granted value is returned.

Endpoints and error codes are in [api.md](api.md#plugin-instance-leases).
## Install script

Runs as `root` via `sh -s` with a 10 minute timeout. Make the service survive a
restart (systemd when available, otherwise `nohup`). A non-zero exit fails the
install and Fleet deletes the instance. Never write Fleet tokens or passwords into
the script.

## Packaging

```bash
scripts/pack-plugin.sh plugins/examples/hello
# -> dist/hello.fleetplugin
```

The script validates required fields, the id/port, and the install script, then
creates a tar.gz. Extract it into `plugins.dir` (default `data/plugins`) to make it
appear in the catalog.

## Security

Each install receives a token with only `read:plugins`, bound to the plugin id.
Uninstall deletes the instance and revokes the token. The same-origin proxy never
forwards the Fleet session cookie, and plugins never receive host-level access.
