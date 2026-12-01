# piholesync

Keeps one or more **secondary** Pi-hole v6 servers in sync with a **primary**.
Make changes on the primary's web UI; piholesync copies them to the
secondaries within a minute.

Single static Go binary, no dependencies on the Pi-hole hosts — it only talks
to the Pi-hole REST API (`/api`), so it works the same whether Pi-hole runs in
Docker or not.

> Requires Pi-hole **v6** (FTL 6.x). v5 has no REST API.

## What gets synced

| What | How |
|---|---|
| Groups, adlists, allow/deny domains & regexes, clients (and their group assignments) | Teleporter export from the primary, imported on each secondary with only those tables selected |
| Settings from `pihole.toml` (default: the `dns` section — upstream servers, **Local DNS records**, **CNAME records**, etc.) | Read with `GET /api/config`, compared key by key, and only differing keys are sent with `PATCH /api/config` |

Things that are **not** synced on purpose: web interface password/port/TLS,
DHCP leases, query logs/statistics, and the host-specific keys listed under
`settings.exclude` (by default `dns.interface`, `dns.listeningMode`,
`dns.reply`). The Teleporter `config` part is never imported, so a secondary
never gets the primary's whole `pihole.toml`.

## How it works

Every `interval` (default 1m) piholesync reads the primary's groups, lists,
domains, clients and selected settings and hashes them. If a hash differs
from what was last pushed to a secondary, that part is synced:

- gravity tables changed → one Teleporter import;
- adlists changed and `run_gravity: true` → also runs *Update Gravity* on the secondary;
- settings changed → only the differing keys are patched.

Counters that change by themselves (adlist domain counts, last-update dates,
client hostnames) are ignored, so a weekly gravity run on the primary does not
cause a resync. Everything is pushed once at startup and again every
`full_sync_interval` (default 24h) to undo any edits made directly on a
secondary. A failed secondary is retried on the next interval.

## Install

Download the archive for your OS/CPU from the
[Releases](https://github.com/joshuapack/piholesync/releases) page and
extract it. For a Raspberry Pi use `linux_arm64` on a 64-bit OS,
`linux_armv7` on 32-bit Pi OS, or `linux_armv6` for a Pi Zero/1. Or build
from source with Go 1.24+: `go build -o piholesync .`

Releases are built by GitHub Actions whenever a `v*` tag is pushed:

```bash
git tag v0.1.0
```

```bash
git push origin v0.1.0
```

## Setup

1. Copy the example config and edit the URLs:

   ```bash
   cp config.example.yaml config.yaml
   ```

   Passwords can be written in the file or referenced as `${VAR}` and supplied
   as environment variables. You can use the web password or, better, an
   **app password** (Settings → Web interface / API → Configure app password).

2. Try it without changing anything:

   ```bash
   PRIMARY_PASSWORD=... SECONDARY_PASSWORD=... ./piholesync -config config.yaml -once -dry-run
   ```

3. Run it for real, either as a binary (`./piholesync -config config.yaml`)
   or with Docker as below.

### Flags

| Flag | Default | |
|---|---|---|
| `-config` | `$PIHOLESYNC_CONFIG` or `config.yaml` | config file path |
| `-once` | false | sync once and exit (for cron/systemd timers) |
| `-dry-run` | false | log what would change, change nothing |
| `-debug` | false | verbose logs |
| `-version` | | print version |

### Docker Compose

Add it next to the primary Pi-hole (or anywhere that can reach both):

```yaml
services:
  piholesync:
    build: https://github.com/joshuapack/piholesync.git
    container_name: piholesync
    restart: unless-stopped
    volumes:
      - ./piholesync/config.yaml:/config/config.yaml:ro
    environment:
      PRIMARY_PASSWORD: ${PRIMARY_PASSWORD}
      SECONDARY_PASSWORD: ${SECONDARY_PASSWORD}
```

If piholesync runs in the same compose project as the primary Pi-hole you can
use the service name, e.g. `url: http://pihole`.

## Docker-specific gotcha: `FTLCONF_` variables

Settings set with `FTLCONF_*` environment variables in a Pi-hole's
`docker-compose.yml` are read-only through the API. If such a key differs
between primary and secondary, the settings sync for that secondary fails
with an error naming it. Either set the same value in both compose files, or
add the key to `settings.exclude` (e.g. `FTLCONF_dns_upstreams` →
`dns.upstreams`).

## Development

```bash
go test ./...
```
