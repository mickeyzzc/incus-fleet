# Storage Guardrails and Unified Ingress

Status: design record, 2026-12-10. Issues #46-#51 are implemented; the unified
ingress (#52) remains the open program.

## Storage: what is enforced today

| Control | Enforced? | Notes |
|---|---|---|
| `limits.cpu`, `limits.memory` | yes | Incus cgroups |
| Root disk `size` | **only on pools that support quotas** | the `dir` driver has none; the UI now warns |
| Plugin disk cap / retention | yes for VictoriaLogs | written into `oci.entrypoint`, edited on the plugin page |
| Host path exposure | yes | absolute paths must sit under `storage.allowed_host_paths` |

`storage.allowed_host_paths` (default `/var/lib/incus`, env
`INCUS_FLEET_STORAGE_ALLOWED_HOST_PATHS`) is checked for storage-pool sources, disk
device sources and instance disk sources. Symlinks are resolved before the check.
Relative values remain volume names.

The same allowlist governs the storage source sent when a cluster member
joins: the join dialog offers only approved roots, and the legacy default
`/srv/incus` is accepted only when the operator adds it to the allowlist.

Remaining storage work:

- #49 capacity alerts at 80% / 90%;
- #50 pin OCI images by digest;
- #51 a real per-instance quota strategy (project quotas or LVM thin).

## Proxy devices: listen policy

A proxy device's `listen` address is a door on the host, so it is no longer
free text (#47):

- the host must be a concrete unicast IP; `0.0.0.0` and `::` are refused;
- the address must belong to the instance's cluster member (taken from the
  member API URL) or be listed in `instances.proxy_managed_vips`;
- ports in `instances.proxy_reserved_ports` (default SSH, DNS, DHCP, HTTP,
  HTTPS, fleet 8080/8443/8444, plus the live `server.listen` port) are refused;
- a proxy that claims a port already used by another proxy device on the same
  member is refused, and on the fleet host itself `/proc/net` is checked for
  existing listeners;
- the Web UI offers protocol + member address + port instead of a raw string.

Loopback listens stay allowed (they are not reachable from the LAN), and a
standalone, non-clustered Incus cannot be checked for ownership, so it keeps the
wildcard and reserved-port guards only.
## Storage capacity alerts

Every cluster's pools are re-read every five minutes and compared with
`storage.warn_percent` (default 80) and `storage.critical_percent` (default
90; env `INCUS_FLEET_STORAGE_WARN_PERCENT` / `..._CRITICAL_PERCENT`). Crossing a
level publishes one `storage.threshold` event per cluster/pool; dropping back
below the warning level publishes the recovery event. The state is remembered in
memory, so a steady 91% pool does not spam the sink.

The delivery path is the existing notification wiring: install the **bell**
plugin, or point `notifications.sink_url` at any webhook that accepts fleet
events. The same thresholds drive the colour of the storage bars in the cluster
overview, so the UI and the alerts never disagree.
## Per-instance quota decision (#51)

The existing pools stay on the `dir` driver. Enabling ext4 project quotas on the
1.7T volume needs a maintenance window (`tune2fs` + remount) and only turns the
recorded root size into a quota; it does not protect a guest that writes through
a bind mount or a second disk. For the test platform, the chosen trade-off is:

- keep `dir` and treat `size` as advisory;
- rely on the 80% / 90% capacity alerts and the VictoriaLogs app-level cap;
- when a future pool needs hard per-instance limits, create it as `lvm`
  (thin) or `zfs`, where Incus enforces `size`;
- the API reports `quota_supported` and `quota_reason` per pool, and the UI
  shows the same flag on the storage table and the instance form.

No online migration of the current pools is planned.

## Ingress: current model

Every externally shared service gets its own host `IP:port` proxy device, for
example `tcp:192.0.2.21:9428 -> tcp:127.0.0.1:9428`. The fleet UI itself proxies
`/plugin-ui/<id>/` behind a login session.

Problems:

- one host port per service; port planning grows with every plugin;
- the route is tied to one host and does not follow the instance;
- no TLS, no authentication, no hostname;
- bridge subnets are per member (`10.62.0.0/24` vs `10.63.0.0/24`), so a fleet
  node cannot reach the other member's containers; this is why the host proxy
  was needed for health checks and external sharing.

## Ingress: target

A Kubernetes-like split:

- **Service**: a stable name for one plugin backend, wherever it runs.
- **Ingress**: one entry point per host (or a VIP) that routes by hostname or
  path, terminates TLS and applies authentication.
- **Route table**: owned by fleet and rendered from installed plugins.

## Options

| Option | Pros | Cons |
|---|---|---|
| A. Fleet-managed L7 gateway (Caddy/Traefik) | hostname routing, TLS, auth, one port per host | needs a reachability design across members |
| B. Macvlan address per service | simple, direct | burns DHCP addresses, no TLS/auth, host isolation |
| C. OVN + load balancer | closest to Kubernetes | requires migrating `incusbr0` to OVN |
| D. Fleet UI proxy only | already authenticated | web console only, not log/metric/agent protocols |

Recommendation: **A**, with B as a local escape hatch.

## Phased plan (#52)

1. **Route table + one listener per host.** Plugins declare protocol and port;
   fleet allocates the host listener and renders the route.
2. **DNS and TLS.** Wildcard `*.fleet.example.com` (internal CA), URLs shown in
   the UI; no more IP:port in service descriptors.
3. **Backend addressing.** Same member: bridge IP. Cross member: peer ingress or
   a macvlan address; health checks use the same path as clients.
4. **Auth/ACL.** Per service class (ingest vs query) with fleet-issued tokens.
5. **Migration.** Existing proxy devices keep working while routes move.

## Acceptance for the ingress work

- A new plugin needs no host IP or port decision.
- The same URL works from any LAN client and survives instance migration.
- Health checks, the fleet UI proxy and external clients share one route.
- No service is exposed without an explicit auth policy.
