# storage-monitor

A read-only storage dashboard for a home server: the RAID array, SMART for
every disk, capacity, and host health, on one page that works on a phone.
Built for a Raspberry Pi with USB-attached disks in an mdadm mirror, but
nothing in it is tied to one machine.

![The dashboard with a healthy mirror](docs/images/dashboard.png)

## What it shows

- **The array:** clean, rebuilding (with progress and time left) or degraded,
  and whether your data survives a drive failure *right now*.
- **Each mount:** used and free space, space held in `.trash`, and whether it
  is mirrored or on a single disk.
- **Each disk:** SMART pass or fail, the failure predictors (reallocated,
  pending and uncorrectable sectors), CRC errors, temperature with lifetime
  range, power-on hours, last self-test, and the USB link.
- **The host:** SoC temperature, throttling, USB resets in the last week,
  uptime, load and memory.

| Degraded | Rebuilding, on a phone |
|---|---|
| ![A degraded array with a failing disk](docs/images/degraded.png) | ![An array rebuilding](docs/images/phone-rebuilding.png) |

## How it fits together

```
  host (root, sandboxed)                      cluster (uid 65532, no privileges)
  ┌───────────────────────────────┐           ┌───────────────────────────────┐
  │ storage-monitor-collect       │  POST     │ storage-monitor (Go)          │
  │   smartctl, mdadm, sysfs,     │ ────────▶ │   :8081 ingest (bearer token) │
  │   statvfs, journal            │  every    │   keeps the latest report     │
  │   gathers every 5 min         │  30 s     │   :8080 dashboard ──▶ ingress │
  └───────────────────────────────┘           └───────────────────────────────┘
```

The app never runs `smartctl` and never touches a block device. SMART needs
raw device access, so a small collector runs as root on the host, under a
tight systemd sandbox, and posts a JSON report to the app. The pod needs no
host mounts, no devices and no network access of its own, so its namespace
runs Pod Security **restricted**.

The collector re-sends its latest report every 30 seconds, so a restarted pod
has data again almost at once. The report keeps the time it was *gathered*,
so if gathering stops, the page still goes stale.

## Layout

| Path | What |
|---|---|
| `cmd/storage-monitor/` | Server entry point |
| `internal/status/` | Report types, validation, the in-memory store |
| `internal/web/` | View model, handlers, template, static assets |
| `internal/demo/` | Made-up scenarios for demo mode |
| `host/` | The collector, its systemd unit, installer and tests |
| `deploy/k8s/base/` | Kustomize base: namespace, Deployment, Service, NetworkPolicies, Ingress |
| `deploy/k8s/demo/` | A self-contained demo deployment |

## Try it

```bash
docker compose up        # then open http://localhost:8080/
```

That is demo mode (`DEMO=1`): made-up data, with a banner to switch between
the healthy, rebuilding, degraded, stale and waiting states.

## Deploy (k3s)

On the node:

1. **The Secret.** Make a token and create `storage-monitor-secrets` as in
   `deploy/k8s/secrets.example.yaml`.
2. **An overlay** with your hostname, and the Service's ClusterIP pinned so
   the collector's URL never changes:
   ```yaml
   # my-overlay/kustomization.yaml
   resources: [../path/to/storage-monitor/deploy/k8s/base]
   patches:
     - target: { kind: Service, name: storage-monitor }
       patch: |
         - { op: add, path: /spec/clusterIP, value: 10.43.200.20 }
     - target: { kind: Ingress, name: storage-monitor }
       patch: |
         - { op: replace, path: /spec/rules/0/host, value: nas.example.lan }
   ```
3. **The app:** check out a release (`git checkout v1.0.0`), then
   `deploy/k8s-update.sh --version v1.0.0 --overlay my-overlay`
4. **The collector:** copy `host/collector.env.example`, set the URL and your
   mounts, then:
   ```bash
   printf '%s' "$TOKEN" | sudo host/install.sh my-collector.env
   journalctl -u storage-monitor-collect -n 5
   ```
   To see what it would send without sending anything:
   `sudo python3 -I host/storage-monitor-collect.py --print`

The NetworkPolicy admits ingest only from `10.42.0.1`, the k3s node's address
on the pod network. If your node differs, patch it in the overlay.

## Update

Each [release](https://github.com/shane-lockhoof07/storage-monitor/releases) comes as an image
for PCs and ARM boards. The footer shows the version that runs.

There is no sign-in, so there is no Update button. By hand:

- Docker Compose: `git pull`, set `STORAGE_VERSION` in `.env` (or leave it out for the newest),
  `docker compose pull && docker compose up -d`.
- Kubernetes:
  ```bash
  git fetch --tags && git checkout v1.1.0
  deploy/k8s-update.sh --version v1.1.0 --overlay path/to/overlay
  ```
  Without `--version` the script applies the manifests and keeps the version that runs. If the
  release changed `host/`, run `host/install.sh` again as well.

To be told about new releases, run an [app-updater](https://github.com/shane-lockhoof07/updater)
in the cluster, list the Deployment `storage-monitor` with
`no_backup`, and give this app Secret `storage-updater` with `STORAGE_UPDATER_URL` and
`STORAGE_UPDATER_TOKEN`, plus egress to it in your overlay. Set `STORAGE_UPDATE_COMMAND` to your own
command (`{version}` is filled in) and the notice shows it. The app only reads from the updater;
a Role with only `get` on the Deployment keeps it that way.

## Endpoints

| Path | Port | Purpose |
|---|---|---|
| `/` | 8080 | Dashboard (under `BASE_PATH`, e.g. `/storage/`) |
| `/api/status` | 8080 | The latest report plus its age, as JSON |
| `/healthz` | 8080 | 200 while the server answers |
| `POST /api/ingest` | 8081 | The collector's report (bearer token, 256 KB cap) |

`/healthz` deliberately ignores storage health: a degraded array is something
to **display**, not a reason to restart the pod.

## Configuration

App (environment): `ADDR` (`:8080`), `INGEST_ADDR` (`:8081`), `INGEST_TOKEN`
(32+ characters), `BASE_PATH`, `DEMO`, `TZ`, and `STORAGE_UPDATER_URL`,
`STORAGE_UPDATER_TOKEN`, `STORAGE_UPDATE_COMMAND` (see [Update](#update)).

Collector (`/etc/storage-monitor/collector.env`): `STORAGE_MONITOR_URL`,
`MOUNTS` (`/=Boot, /mnt/vault=Vault, ...`), `MD_DEVICE` (default: the first
`md*`), `GATHER_EVERY` (300), `SEND_EVERY` (30). The token is in
`/etc/storage-monitor/token`, root-only.

## Design notes

**Three RAID states, not two.** `clean, resyncing` is neither healthy nor
broken: the array serves reads, but the mirror is incomplete, so a second
drive failure during the window is fatal. The page says so in words.

**Mirrored or not is carried three ways:** border color, a text tag and a
`●●` glyph, so it survives colorblindness and a phone in daylight. It is
worked out from the device numbers (a mount on the md array is mirrored), not
configured, so it cannot be wrong.

**CRC errors are kept apart from failure predictors.** Attribute 199 points
at the cable or USB bridge, not the disk. Mixing them would have you replacing
a healthy drive.

**Stale data is never shown as healthy.** If the report is more than 12
minutes old, the whole page drops to a warning.

**"SMART unavailable" is not "failing".** Some USB enclosures do not pass
SMART through. That is shown as unknown, not as a fault.

**A slow boot drive is not flagged.** Only data drives that fall off a fast
USB link warn; a known-slow boot enclosure would otherwise train you to
ignore the page.

## Not here

Alerting stays with what you already have (mdadm's `MAILADDR`, a weekly
SMART mail). This page shows the same data on demand; it sends nothing.

There is no sign-in: run it on a private network (a LAN, a tailnet). The page
shows disk models and serials, mounts and the hostname.

## Development

```bash
go vet ./... && go test ./...
python3 -m unittest host/test_collect.py      # Linux
```

## License

MIT
