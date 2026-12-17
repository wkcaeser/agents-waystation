# Host monitoring

The Connector reports the resource state of the machine it runs on. Monitoring
is read-only and keeps **only the current snapshot**: there is no metric history,
no Prometheus server, no SSH credential and no inbound port on the controlled
machine. When the optional in-stack Connector profile of the production Docker
Compose file is enabled, it mounts the Docker socket into that Connector,
writable, because host removal needs to delete that same container; see
[Docker deployments](#docker-deployments).

## Data flow

1. The Connector samples the local machine every 5 seconds
   (`--metrics-interval`, `WAYSTATION_METRICS_INTERVAL`, clamped to 1s–1m) and
   sends a `host.metrics` frame over its authenticated WebSocket.
2. The Server validates the frame, stores the latest summary in
   `host_metrics_latest` (one row per Host, replaced in place) and attaches it
   to `GET /api/v1/hosts` and `GET /api/v1/hosts/metrics`.
3. When a client opens a Host, `GET /api/v1/hosts/{id}/details` asks the
   Connector over the same WebSocket for a full view (processes, accelerators,
   Docker). The Server caches that response for 5 seconds.

```text
Connector ── host.metrics ──▶ Server ── /api/v1/hosts ──▶ Host row
    ▲                             │
    └── host details request ◀────┘  (on demand, correlated by request id)
```

No inbound port is opened on the monitored machine. A stale summary is kept
until a newer one arrives; the client labels its age. The Connector advertises
`host.metrics.v1` and `host.metrics.details.v1`; optional detail sections are
advertised as `host.metrics.docker`, `host.metrics.gpu.nvidia`,
`host.metrics.gpu.ascend` and `host.metrics.gpu.dcu` and degrade to an empty
section when the tool or daemon is missing.

## Summary metrics

The summary is a versioned JSON document transported inside the metrics frame:

| Area | Fields |
| --- | --- |
| CPU | Usage, user, system and iowait percentages; cores; model; load 1/5/15 |
| Memory | Total, used, available, cached, buffers; swap total/used; used percentages |
| Disks | Mount, device, filesystem, total/used/free, used percentage, read/write bytes per second; first 20 mounts |
| Network | Receive/transmit bytes per second and per-interface rates |
| System | Hostname, OS, platform, kernel, architecture, uptime, boot time |
| Accelerators | NVIDIA GPU, Huawei Ascend NPU and Hygon DCU/AMD GPU: utilization, memory, temperature, power, power limit, compute capability, process count |
| Docker | Whether the daemon is reachable, plus container totals in the summary |

Linux collection uses the standard `/proc` and filesystem interfaces, with
`gopsutil` for cross-platform CPU, memory, disk, load and host information.
macOS and Windows use the same library. A missing GPU vendor CLI or Docker
daemon degrades to an empty section instead of failing the whole sample.

## On-demand details

The client opens a Host and requests `GET /api/v1/hosts/{id}/details`. The
Server sends a details request to that Host's Connector and waits up to 15
seconds. The response is:

```json
{"details": { "schemaVersion": 1, "sampledAtUnixMs": 0, "summary": {}, "processes": [], "accelerators": [], "acceleratorProcesses": [], "docker": {"available": false, "containers": [], "images": []} }, "sampledAt": "2026-01-01T00:00:00Z"}
```

- **processes**: up to 200 processes, ordered by CPU and then memory, with PID,
  parent PID, user, name, command line, CPU, RSS, memory percentage, state and
  start time.
- **accelerators** and **acceleratorProcesses**: vendor cards and the processes
  holding accelerator memory.
- **docker**: containers (state, CPU, memory, ports, PIDs) and images, or
  `available: false` with a reason when the daemon is not reachable. Collection
  uses read-only queries: `docker ps -a`, `docker stats --no-stream` and
  `docker images`.

The details payload is capped at 512 KiB and cached for 5 seconds; the summary
payload is capped at 128 KiB. Requests failed by an offline or old Connector
return `503 host_metrics_unavailable`, timeouts return
`504 host_metrics_timeout`, and other failures return `502 host_metrics_failed`.

## HTTP API

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/api/v1/hosts` | Host catalog plus the latest `metrics` summary |
| GET | `/api/v1/hosts/metrics` | `{metrics: {<hostId>: summary}}` for Hosts with a stored sample |
| GET | `/api/v1/hosts/{id}/details` | On-demand process, accelerator and Docker view |

Host details require the Connector capability `host.metrics.details.v1`.
`GET /api/v1/hosts` includes `metrics` only after the first sample arrives.

## UI

- Each Host row shows a compact line with CPU, memory, load, disk, network rates
  and the first accelerator when present.
- Opening a Host shows **Overview**, **Processes**, **GPU / Accelerators** (or
  **GPU / NPU** when an NPU is present), **Docker**, **Files** and **Host info**
  tabs. While the Host is online the panel refreshes every 5 seconds. The
  **Files** tab downloads an absolute Host path through `/api/file`; see
  [Host files](files.md).
- Threshold colors: at or above 70% is a warning, at or above 90% is an error. A
  stale sample is labelled with its age; an offline Host stays visible.

![Host overview](images/web-host.png)

*The Host monitor overview.*

![Host processes](images/web-host-processes.png)

*The process view of an on-demand details request.*

## Docker deployments

The optional in-stack Connector service in the production Compose file expects
these **Compose interpolation variables** in `/etc/waystation/docker.env`. They
configure mounts and the container user; they are not read by the Connector
process itself:

| Variable | Default | Effect |
| --- | --- | --- |
| `WAYSTATION_DOCKER_GID` | `988` | Supplementary group added to the Connector container so it can open the socket |
| `WAYSTATION_DOCKER_SOCKET` | `/var/run/docker.sock` | Host socket path mounted into the container |
| `WAYSTATION_DOCKER_CLI` | `/usr/bin/docker` | Host Docker CLI mounted read-only |
| `WAYSTATION_HOST_ROOT_MOUNT` | `/` | Host filesystem mounted read-only at `/host` |
| `WAYSTATION_HOST_PROC` | `/proc` | Host procfs mounted read-only at `/host/proc` |

The Connector reads one related environment variable, `WAYSTATION_HOST_ROOT`
(set to `/host` by the Compose service), so disk usage describes the host's
mounts rather than the container overlay.

The Docker socket is mounted **writable on purpose**: removing a Host from the
account asks the online Connector to uninstall itself, and in a container that
requires `docker rm -f` on its own container. A writable Docker socket is
root-equivalent on the host. Set `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` in the
Connector environment to refuse remote uninstall; monitoring still works. See
[Security](security.md).

## Security

- Metrics collection is read-only. There is no process kill, container mutation
  or arbitrary file access in this feature.
- The Server authenticates both sides: a Connector can write metrics only for
  its own Host, and a user sees only Hosts owned by their account.
- Command lines are truncated and environment variables are never collected.
- The Docker socket is exposed only to the Connector service, and only because
  self-uninstall needs it.

## Configuration

Connector flags:

```text
--metrics-interval 5s   # sample cadence (1s–1m; default 5s)
--metrics-disabled      # opt out of host monitoring
```

Environment equivalents are `WAYSTATION_METRICS_INTERVAL` and
`WAYSTATION_METRICS_DISABLED`. The migration that creates
`host_metrics_latest` applies automatically on Server startup; the latest row is
replaced in place and no cleanup job is required.
