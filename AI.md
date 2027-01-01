# AI Guide — URnetwork Provider

This file is designed for an AI agent to read so it can help users install, configure, and manage the provider. It references the project's existing documentation rather than duplicating it. Give this file to your AI alongside the linked docs below.

## Project Layout

See [PROJECT_STRUCTURE.md](PROJECT_STRUCTURE.md) for the full directory layout. Quick orientation:

- `provider/` — the traffic-relay binary that serves proxies and earns money
- `cmd/urnet-tools` + `cmd/urnet-docker` + `internal/urnettools/` — the provider-aware Go fleet-ops tool (v3.23.0-fix.27.0+; the shell installer `scripts/Provider_Install_Linux.sh` remains the installer but no longer doubles as the CLI)
- `docs/` — user-facing documentation (Installation, Configuration, Proxies, Monitoring, etc.)
- `Dockerfile` — provider Docker image

## Quick Start: Install the Provider

```bash
curl -fsSL https://dl.fullbars.xyz/install.sh | sh
```

The same script becomes the `urnet-tools` CLI after installation. Full install docs: [docs/Installation.md](docs/Installation.md).

### Authenticate

You need an **auth code** from the URnetwork website. The provider exchanges it for a JWT.

```bash
urnet-tools auth                    # interactive — paste auth code at prompt
urnet-tools auth <auth-code>        # non-interactive
urnet-tools auth <jwt>              # or paste a JWT directly
```

Docker deployments can use email/password instead (see [Docker Deployment](docs/Docker-Deployment.md)), which the container exchanges for a JWT internally.

### Add Proxies

```bash
urnet-tools proxy add proxies.txt           # one ip:port per line (file path, no "file" keyword)
urnet-tools proxy add-source https://...    # auto-refreshing URL source (separate subcommand)
urnet-tools start                           # a new Linux install does not start by itself
urnet-tools proxy summary                    # fleet-wide proxy overview
```

On macOS, FreeBSD and OpenBSD the installer already started the service, so run `urnet-tools restart` after the first login. A running provider loads added proxies within seconds. `urnet-tools proxy refresh` is only for a list the user edited by hand. It fails when the provider is stopped, and it needs `--force` in the first 8 hours after a start.

Full proxy docs: [docs/Proxy-Management.md](docs/Proxy-Management.md), [docs/Proxy-URL-Sources.md](docs/Proxy-URL-Sources.md).

## Docker Deployment

Full guide: [docs/Docker-Deployment.md](docs/Docker-Deployment.md).

```bash
docker pull ghcr.io/full-bars/urnetwork-3.23-fix:latest
docker run -d \
  -e USER_AUTH=email@example.com \
  -e PASSWORD=secret \
  -v /path/to/proxies.txt:/app/proxies.txt:ro \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

## Performance Tuning

Full guide: [docs/High-Volume-Performance-Tuning.md](docs/High-Volume-Performance-Tuning.md).

```bash
urnet-tools turbo v8          # high-throughput profile
urnet-tools auto on           # auto-tune based on detected RAM
urnet-tools eco on            # low-memory GC tuning
urnet-tools optimize          # apply OS kernel limits (ulimit, conntrack, etc.)
urnet-tools ramlogs on        # redirect logs to /dev/shm (RAM disk)
```

## Fleet Visibility

The Prometheus `/metrics` endpoint is the supported path for fleet-wide observability:

```bash
urnet-tools metrics on        # starts the metrics listener, prints the scrape address
```

The `monitoring/` bundle ships a ready-made Prometheus + Grafana stack. See [docs/Monitoring.md](docs/Monitoring.md). The standalone hub dashboard was removed in v3.23.0-fix.32.0.

## Reference: All urnet-tools Commands

```bash
# Auth & Setup
urnet-tools auth                    # interactive — paste auth code
urnet-tools auth <auth-code>        # non-interactive
urnet-tools update                  # update provider binary
urnet-tools reinstall              # full reinstall
urnet-tools choose_network <api_url> <connect_url>  # save a custom API/connect backend
urnet-tools choose_network --reset  # clear saved custom network, revert to main network

# Proxy Management
urnet-tools proxy add <path>     # bulk add from file (no "file" keyword)
urnet-tools proxy add-source <url>  # auto-refreshing URL source (separate subcommand)
urnet-tools proxy remove <addr>    # remove specific proxy
urnet-tools proxy remove --match <pattern>  # pattern-based removal
urnet-tools proxy remove-dead      # interactive dead proxy cleanup
urnet-tools proxy refresh          # hot-reload proxies (no restart)
urnet-tools proxy clear            # remove all proxies
urnet-tools proxy summary          # fleet-wide proxy overview
urnet-tools proxy health           # dead/degraded proxy list
urnet-tools proxy traffic          # real-time bandwidth & clients

# Performance
urnet-tools turbo v4|v8|off        # throughput profile
urnet-tools auto on|off            # auto-tune profile
urnet-tools eco on|off             # low-memory GC mode
urnet-tools lowmode on|off         # reduced buffer allocations
urnet-tools optimize               # apply Golden Fleet OS limits
urnet-tools ramlogs on|off         # RAM-disk logging

# Metrics
urnet-tools metrics on|off         # Prometheus /metrics listener

# Maintenance
urnet-tools start|stop|restart|status  # service management
urnet-tools logs [all|dump|-i]     # stream logs (-i = important only)
urnet-tools uninstall              # full removal
urnet-tools proxy doctor           # say why proxies are missing or earn nothing
urnet-tools diag [--share]         # capture evidence for support; --share writes a redacted copy
urnet-tools config                 # every setting and where its value came from

# Experimental
urnet-tools set hot-restart on|off # client JWT reuse (default on)
urnet-tools fast-auth on|off       # bypass auth rate limiter
urnet-tools set h3 off|direct|on|auto|N|max # which identities may use H3 (QUIC) and the DNS carriers; auto = memory-sized 0..64 (default: direct)
urnet-tools set h3-datagram on|off # offer QUIC DATAGRAM on the H3 connection (default on)
urnet-tools set ip-version dual|ipv4|ipv6|legacy # IP families for the direct identity (default dual)
urnet-tools set h1-plus on|off     # H1+ carrier upgrade on new H1 dials (default on)
urnet-tools set platform-auth default|on|off # post-quantum check of the platform's servers; on refuses a failed check (default: warn only)
urnet-tools set connection-region cn|ir|kz|ru|off # censored networks: look up platform names over DoH only (default off)
urnet-tools set connection-recovery on|off # allow sign-in and API requests through an extender relay (default off)
urnet-tools set dns-servers <list>|off     # your own DoH urls or plain DNS addresses
urnet-tools set dns-backup on|off          # backup DoH servers (default on)
urnet-tools set log-level quiet|normal     # quiet hides routine traffic lines
urnet-tools set identity-self-heal on|off  # replace a client the platform says is gone (default on)
urnet-tools set extender-camouflage on|off # camouflage role on the extender's tcp carrier, splice off (default on)
urnet-tools set extender-seed-mirrors <url[@ip]>,...|off # https mirrors of the signed extender seed (default none)
```

## Environment Variables

Full reference: [docs/Configuration.md](docs/Configuration.md).

Key variables:
| Variable | Purpose |
|----------|---------|
| `USER_AUTH` / `PASSWORD` | Email/password auth |
| `URNETWORK_AUTH_CODE` | JWT auth code (first-run) |
| `UR_API_URL` / `UR_CONNECT_URL` | Custom API/connect backend (must be set together, Docker only) |
| `URNETWORK_EXTENDER_WEBRTC` | `off` = do not serve or dial the extender's webrtc carrier (on by default). See [Extender](docs/Extender.md#webrtc-carrier) |
| `ENABLE_VNSTAT` | Accepted, removed: vnStat and port 8080 are gone, a `true` value logs a warning |
| `URNETWORK_PROFILE` | `auto` (tiers: low/balanced/perf/extreme), `lowmem`, `eco`, `turbo-v4`, `turbo-v8` |
| `PROXY_URL` | Live proxy URL feed (comma-separated) |
| `URNETWORK_HEALTH_INTERVAL` | Health heartbeat interval |
| `URNETWORK_RAMLOGS` | `1` = log to /dev/shm |
| `URNETWORK_SKIP_AUDIT` | `1` = skip startup system audit (ulimit, conntrack checks, disk benchmark) |
| `URNETWORK_DISK_BENCH` | startup disk benchmark (auto profile only): unset = bare metal/VM only, never in containers or on a busy disk; `1` = also in containers; `0` = never |
| `URNETWORK_HOT_RESTART` | Client login reuse across restarts. On by default, `0` turns it off |
| `URNETWORK_PLATFORM_AUTH` | Startup default for `platform-auth`: `default`, `on` or `off` |
| `URNETWORK_FLEET_AUTO_SIGN` | `0` = never sign a Top 200 fleet binding (same as `--no-fleet-auto-sign`). See [Head Tier](docs/Bittensor-Head-Tier.md#top-200-from-the-app). Commands: `provider fleet leave`, `provider fleet reset` |
| `URNETWORK_ALT` | `off` = do not use the platform's `alt.` host: the H3 and DNS carriers stay on `connect.`, and api requests lose their two routes through `alt.` (on by default) |
| `URNETWORK_H3` | `on` (or `1`, `true`, `yes`) = run H3 (QUIC) beside H1 for the direct identity; unset leaves the `direct` default (`on` for a direct-only node); the `h3` control key overrides it live |

## Release & Versioning

- **Provider releases** tagged `v3.23.0-fix.X.Y` — includes provider tarball + `urnet-tools` binary
- `urnet-tools update` and `urnet-tools self-update` resolve "latest" to the newest `v*` tag
- Release notes in `releases/` directory

## Key Files

| Path | Purpose |
|------|---------|
| `~/.local/share/urnetwork-provider/bin/urnetwork` | Provider binary |
| `~/.local/share/urnetwork-provider/bin/urnet-tools` | CLI tool |
| `~/.config/systemd/user/urnetwork.service` | Provider systemd unit |
| `~/.config/systemd/user/urnetwork.service.d/override.conf` | Provider env overrides |
| `/dev/shm/urnetwork.log` | Provider ramdisk log (when ramlogs enabled) |

## Troubleshooting

### Provider not connecting
1. Check status: `urnet-tools status`
2. Provider logs: `urnet-tools logs -i`
3. Check ramlog (if ramlogs enabled): `tail -100 /dev/shm/urnetwork.log`

### Extender carrier stopped
The provider binds a stopped carrier again by itself. Look for `ended and will be rebuilt` and then `is serving again` (`grep 🌉 ` in the logs). Act only if the lines repeat. See [Log Reference](LOG_REFERENCE.md).

### Provider cannot reach the platform on a censored network
`urnet-tools status` says what failed and which settings to try. Read [Troubleshooting](docs/Troubleshooting.md) before you turn on `connection-region` or `connection-recovery`. Each has a privacy cost, and `connection-region` has no plain DNS fallback.

### `platform-auth: ... FAILED` in status
With the default setting nothing is refused. With `on`, run `urnet-tools set platform-auth default` to accept connections again, and check the host clock.

### DNS over HTTPS
A DoH body counts only when it answers the question asked (`net_http_doh_answer.go`). Anything else is that server's failure. A truncated answer without a record of the asked type is a failure, not "no address". Of the dials that ended requests leave behind, two per server go on (`net_http_doh_left_dials.go`). One timer per cache drops expired answers (`net_http_doh_cache_prune.go`). Refresh-ahead (`DohSettings.RefreshAheadFraction`, `net_http_doh_refresh.go`) is off and nothing sets it. Do not set it for the shared process cache: it resolves proxy targets on the host, and refresh would add host lookups.


## Documentation Index

| Doc | Covers |
|-----|--------|
| [Installation](docs/Installation.md) | Bare-metal install, post-install setup |
| [Docker Deployment](docs/Docker-Deployment.md) | Docker run, Compose, Watchtower, scaling |
| [Configuration](docs/Configuration.md) | Complete env var reference, profiles |
| [Proxy Management](docs/Proxy-Management.md) | Hot-reload, stable slots, dead cleanup |
| [Proxy URL Sources](docs/Proxy-URL-Sources.md) | Live proxy feeds, dedup, cleanup |
| [Monitoring](docs/Monitoring.md) | Prometheus /metrics, Grafana bundle |
| [Performance Tuning](docs/High-Volume-Performance-Tuning.md) | Profiles, optimizer, parameters |
| [Extender](docs/Extender.md) | Extender role, carriers, private extenders |
| [Diagnostics](docs/Diagnostics.md) | `urnet-tools diag` captures and safe sharing |
| [Platform check](PLATFORM-AUTH.md) | How the platform server check works |
| [Troubleshooting](docs/Troubleshooting.md) | Exit codes, errors, resource issues |
| [Project Structure](PROJECT_STRUCTURE.md) | Directory layout, architecture |
| [Log Reference](LOG_REFERENCE.md) | Every log line documented |
| [Fork Changes](FORK_CHANGES.md) | All fork modifications from upstream |
