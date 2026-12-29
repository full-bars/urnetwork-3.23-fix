# 🐳 Docker Deployment

This page keeps the copy-paste Docker examples from the README in one place. Use either `docker run` or Docker Compose, depending on how you prefer to manage containers.

## Supported Architectures

The published Docker image (`ghcr.io/full-bars/urnetwork-3.23-fix`) supports `linux/amd64` and `linux/arm64` only.

- **`linux/arm/v6`** is not built because `.github/workflows/release.yml` ships no ARMv6 provider binary.
- **`linux/arm/v7` (arm32)** is not built as a Docker image. Although `.github/workflows/release.yml` publishes standalone `linux/arm` (`GOARM=7,softfloat`) provider and tool binaries (`urnetwork-provider-<tag>-linux-arm.tar.gz`, `urnet-tools-linux-arm`, and `urnet-docker-linux-arm`), `Dockerfile` does not map `TARGETVARIANT` to `GOARM` and the container runtime scripts (`provider_common.sh`, `pelican_panel.sh`, `urnet-tools.sh`, and `start_update.sh`) support `amd64` and `arm64` only. Operators on 32-bit ARMv7 Linux hosts should use the native Linux installer (`scripts/Provider_Install_Linux.sh`).

## 🛠️ Managing Containers with `urnet-docker`

> [!IMPORTANT]
> **Host-Side vs. In-Container Tooling:**
> - **`urnet-docker`** runs **on the Docker host** (outside the containers). It discovers provider containers, reads their in-container JWTs, and dispatches management tasks directly.
> - **`urnet-tools`** runs **inside the container** (accessible via `docker exec -it <container> urnet-tools <command>`).

Install `urnet-docker` once on the host (SHA-256 verified against the release API):

```sh
curl -fSsL https://dl.fullbars.xyz/urnet-docker.sh | sh
# installs /usr/local/bin/urnet-docker (or ~/.local/bin when not root)
# GitHub fallback: curl -fSsL https://raw.githubusercontent.com/full-bars/urnetwork-3.23-fix/refs/heads/main/scripts/install-urnet-docker.sh | sh
```

The installer also creates `urtop` and `urlogs` symlinks beside `urnet-docker` that dispatch to `urnet-docker top` and `urnet-docker logs`. If `urtop` or `urlogs` already exists and points elsewhere (for example to a systemd `urnet-tools` installation), the installer keeps the existing link and prints a short note. Running the installer with `--uninstall` removes `urnet-docker` and only the `urtop` and `urlogs` links that point to `urnet-docker`.

The tool is self-updating afterwards:

```sh
urnet-docker update                  # update the tool binary itself
urnet-docker update --unit urfix     # update a provider container in place (no recreate)
urnet-tools self-update              # same, for the process/systemd tool
```

`urnet-docker` forwards `direct`, `usage`, `rename`, `sn-status`, `top`, `show-ip`, `history`, `metrics`, `config`, `diag`, `proxy paste`, `proxy audit`, `proxy scan` and `proxy doctor` to the Go client inside the image. The shell wrapper still owns the commands it already implemented.

`urnet-docker` has its own `set`, `rename`, `fast-auth`, `session`, `self-heal` and `diag` commands. Each one runs the matching `urnet-tools` command in the container. `urnet-docker` has no `unset`, `get`, `extender` or `fleet` command. To run one of these, use `urnet-docker exec --unit <unit> -- urnet-tools <command>`.

Inside the container, `urnet-tools` routes these commands to the Go client:

- `status` and `top`
- `direct` (and its `on`, `off` and `status` actions)
- `usage`, `sn-status`, `rename`, `show-ip`, `history`, `metrics`, `config`, `diag`, `extender`, `wallet`, `baseline`, `autopilot` and `providers`
- `proxy paste`, `proxy audit`, `proxy scan`, `proxy doctor` and `proxy ids`
- `set`, `unset` and `get` (every runtime setting goes through the Go client to the running provider's control socket, so keys such as `log-level`, `dns-backup`, `send-window-growth` and `identity-self-heal` take effect; with no running provider the command fails instead of pretending to save the change)

`set`, `unset` and `rename` skip the interactive confirmation prompt in the single-provider container, so `docker exec <container> urnet-tools set log-level quiet` works without `-f`. Pass `-n` to preview a change.

Host-only commands that do not apply inside a container (`reinstall`, `uninstall`, `auto-start`, `auto-update`, `hotswap` and `ramlogs`) return a clear refusal in `urnet-docker` that names the Docker alternative to use instead.

Every other command the container supports runs through the shell wrapper. That includes `auth`, `choose-network`, `logs`, `session`, `update`, `idle-update`, `fast-auth`, `self-heal`, `optimize`, `version` and the proxy commands `add`, `clear`, `remove`, `remove-dead`, `refresh`, `trim`, `exclude`, `summary`, `add-source`, `remove-source`, `health` and `traffic`. `urnet-tools help` lists the commands the container serves. `urnet-tools help <command>` prints the Go client page for one command. A Go-only command with no `urnet-docker` subcommand of its own still runs through the host tool, for example `urnet-docker exec -- urnet-tools show-ip status`.

`urnet-tools` inside the container takes the Go client's target flags (`--unit`, `--user`, `--network`, `--network-id`, `--state-dir` and `--pid`) only on the commands the Go client runs. The container has one provider, so the wrapper commands refuse those flags instead of dropping them. The refusal is one line that names the flag.

`--interval` refreshes the Go live views (`status` and `top`). A wrapper command refuses it under that name. Give an option of a command after the command, for example `urnet-tools update --tag <tag>` or `urnet-tools idle-update --window 600`.

Common host-side commands:

```sh
urnet-docker providers                          # list provider containers
urnet-docker status --unit urfix                # status of one container
urnet-docker proxy add --unit urfix ~/p.txt     # add proxies from host (or URL)
urnet-docker proxy paste --unit urfix < p.txt   # stream raw proxies from stdin
urnet-docker proxy trim --unit urfix 500        # hold running proxies at cap (A-F worst first)
urnet-docker proxy scan --unit urfix            # scan proxies in the container
urnet-docker proxy refresh --unit urfix         # reload proxies without restart
urnet-docker restart --unit urfix               # restart a container
urnet-docker logs --unit urfix 100              # stream logs (RAMLOGS-aware)
```

`direct` and `sn-status` run inside the container, where the image puts `provider` on the PATH:

```sh
docker exec <container> provider direct status   # show direct IP providing state
docker exec <container> provider direct off     # toggle direct IP (proxies only); on to re-enable
docker exec <container> provider sn-status       # Subnet 25 status (add --json for JSON)
```

> [!NOTE]
> `urnet-docker update` with a target flag (such as `--unit`) updates a provider container in place. The container ID stays the same. Plain `urnet-docker update` with no target updates only the host tool binary. Containers can also be updated by pulling a new image and recreating the container (e.g. via Docker Compose or Watchtower).

The update inside the container checks the release digest and the staged file, then checks that the running provider is the installed file. It reports a failure when it cannot confirm this.

## 🗄️ Image Registries

Primary image:

```text
ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

Docker Hub mirror:

```text
3cape/urnetwork-3.23-fix:latest
```

Use the Docker Hub mirror if GHCR returns `denied` errors or rate-limiting.

## 🔑 Persistent State & Volume Mounting

The provider maintains identity keys, cryptographic signing states, and cached JWT tokens inside `/root/.urnetwork`.

> [!IMPORTANT]
> **Volume Persistence**:
> A persistent volume mounted at `/root/.urnetwork` is mandatory for production. Without a persistent volume, every container restart creates a NEW provider identity and wipes the cached JWT, forcing re-authentication using the original auth code (which is single-use and will fail).
>
> At startup, the container inspects `/root/.urnetwork`. If it is unmounted or empty, a warning is logged reminding you to attach a persistent volume.
>
> The provider also checks the mount table when it starts. It writes a framed warning to its log, with the commands that fix it, when `/root/.urnetwork` is in the container's own filesystem, on a tmpfs, or on an anonymous volume (the volume `docker run` makes when the image's `VOLUME` line has no `-v` behind it). A named volume or a bind mount passes the check.

## ⚠️ Migration Notes

> [!IMPORTANT]
> **Key updates in this release:**
> - **Authentication selector (`AUTH=userpass|authcode`)**: `AUTH` is the preferred selector. `AUTH=authcode` uses `AUTHCODE` (or a trailing argument). `AUTH=userpass` uses `USER_AUTH` and `PASSWORD`. The older `BUILD=stable|nightly|jwt` stays fully supported (see [Legacy Variables](#-legacy-variables)).
> - **vnStat retired**: the embedded vnStat traffic daemon, the CGI scripts and container port 8080 are removed. Provider containers open no inbound peer ports. They dial out only. The Prometheus metrics listener is on by default on ports 9100 to 9103, inside the container. For bandwidth and connection telemetry, use the built-in Prometheus metrics (`URNETWORK_METRICS`) with the Grafana stack.
> - **Volume mount path**: mount the state volume at `/root/.urnetwork` (for example `-v urnetwork_data:/root/.urnetwork`). If it is unmounted or empty, startup logs a warning that a new identity is generated each time the container is recreated.
> - **Payout wallet reminder**: To get paid on Bittensor SN25, sign one wallet consent from your own computer (`provider wallet sign <coldkey>`). Nothing changes in the container. See the [Bittensor Quick Start](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Quick-Start).

## 🏃 Quick Start (Docker Run)

The examples below use `urnetwork_data` as the named volume and `urfix` as the container name.

> If you already run a provider, keep using its existing volume name instead of `urnetwork_data`. A different name creates a new empty volume and a new provider identity.

### 🔐 Auth Code Login (`AUTH=authcode`)

```bash
docker run -d \
  --name=urfix \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  --log-driver=json-file \
  --log-opt max-size=10m \
  --log-opt max-file=3 \
  -e AUTH=authcode \
  -e AUTHCODE='YOUR_AUTH_CODE_HERE' \
  -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  -v /path/to/proxy.txt:/app/proxy.txt \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

Generate an authentication code at [ur.io](https://ur.io). Auth codes are single-use. On the first run, the code is exchanged for a JWT token and saved to `/root/.urnetwork/jwt` on the mounted volume. On later starts and updates, the token is reused after local validation.

Trailing argument syntax is also supported:
```bash
docker run -d \
  --name=urfix \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  -e AUTH=authcode \
  -v urnetwork_data:/root/.urnetwork \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest YOUR_AUTH_CODE_HERE
```

To label this server in webhook alerts and health logs, add:
```bash
-e URNETWORK_NODE_NAME=your-server-name
```

### ✉️ Email/Password Login (`AUTH=userpass`)

```bash
docker run -d \
  --name=urfix \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  --log-driver=json-file \
  --log-opt max-size=10m \
  --log-opt max-file=3 \
  -e AUTH=userpass \
  -e USER_AUTH='you@example.com' \
  -e PASSWORD='yourpassword' \
  -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  -v /path/to/proxy.txt:/app/proxy.txt \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

### Docker Hub Mirror

To pull from Docker Hub instead of GHCR, substitute `3cape/urnetwork-3.23-fix:latest` for the image name.

## 🐙 Docker Compose

### 🔐 Auth Code Login (`AUTH=authcode`)

```yaml
services:
  urnetwork:
    image: ghcr.io/full-bars/urnetwork-3.23-fix:latest
    container_name: urfix
    restart: unless-stopped
    pull_policy: always
    cap_add:
      - NET_ADMIN
      - NET_RAW
    sysctls:
      - net.ipv4.ip_forward=1
    environment:
      - AUTH=authcode
      - AUTHCODE=YOUR_AUTH_CODE_HERE
      - HOST_HOSTNAME=${HOSTNAME}
    volumes:
      - urnetwork_data:/root/.urnetwork
      - ./proxy.txt:/app/proxy.txt
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"

volumes:
  urnetwork_data:
```

### ✉️ Email/Password Login (`AUTH=userpass`)

```yaml
services:
  urnetwork:
    image: ghcr.io/full-bars/urnetwork-3.23-fix:latest
    container_name: urfix
    restart: unless-stopped
    pull_policy: always
    cap_add:
      - NET_ADMIN
      - NET_RAW
    sysctls:
      - net.ipv4.ip_forward=1
    environment:
      - AUTH=userpass
      - USER_AUTH=you@example.com
      - PASSWORD=yourpassword
      - HOST_HOSTNAME=${HOSTNAME}
    volumes:
      - urnetwork_data:/root/.urnetwork
      - ./proxy.txt:/app/proxy.txt
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"

volumes:
  urnetwork_data:
```


## 💾 RAM Logging

Setting `URNETWORK_RAMLOGS=1` redirects provider logs to `/dev/shm/urnetwork.log` inside the container, a RAM-backed filesystem, instead of stdout. This keeps log I/O entirely off disk.

> [!TIP]
> **Live Monitoring (RAMLOGS)**
> If you have `URNETWORK_RAMLOGS=1` enabled, your logs are stored in high-speed memory instead of standard output. Use this command to live-tail them:
> ```bash
> docker exec -it <container_name> tail -F /dev/shm/urnetwork.log
> ```

> [!NOTE]
> `URNETWORK_RAMLOGS=1` and Docker `--log-opt` are mutually exclusive. When RAM logging is active, nothing is written to stdout, so Docker's log driver has nothing to capture. Remove `--log-driver` and `--log-opt` if you enable this.

Example Docker Run:

```bash
docker run -d \
  --name=urfix \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  -e URNETWORK_RAMLOGS=1 \
  -e URNETWORK_NODE_NAME=urfix \
  -e AUTH=authcode \
  -e AUTHCODE='YOUR_AUTH_CODE' \
  -e HOST_HOSTNAME=$(hostname) \
  -e PROXY_URL='https://example.com/your-proxy-list.txt' \
  -v urnetwork_data:/root/.urnetwork \
  -v /path/to/proxy.txt:/app/proxy.txt \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

View logs live:

```bash
docker exec -it urfix tail -F /dev/shm/urnetwork.log
```

RAM logs are capped at 1MB with automatic rotation and are lost when the container restarts.

## 📊 Proxy Summary

View a single-pane fleet overview showing proxy counts by source (file vs URL), health breakdown, and URL cache status:

```sh
docker exec -it <container> provider proxy summary
```

## ♻️ Hot-Restart

Client JWTs are reused across restarts by default, and no environment variable is needed since v3.23.0-fix.26. The write path has been active since v25.15, so JWTs were already saved on every auth cycle. The read path now does the same. [Hot-Restart.md](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Hot-Restart) explains what is stored, how to inspect it and what mints a new identity.

**Disabling:**
```bash
docker run -d \
  --name=urfix \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  -e AUTH=authcode \
  -e AUTHCODE='YOUR_AUTH_CODE' \
  -e URNETWORK_HOT_RESTART=0 \
  -v urnetwork_data:/root/.urnetwork \
  -v /path/to/proxy.txt:/app/proxy.txt \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

**Status check:**
```bash
docker exec urfix sh -c 'echo ${URNETWORK_HOT_RESTART:-1}'
```

> [!NOTE]
> To opt out, set `-e URNETWORK_HOT_RESTART=0` at container creation. If you don't set anything, hot-restart is active by default.

## 💾 Session Save/Load

Export a provider's full identity state (client JWTs, account JWT, signing keys, proxy lists) as an encrypted, portable bundle for cross-machine transfer.

**Save** (two steps: save inside container, then copy out):
```bash
docker exec -it urfix urnet-tools session save /root/.urnetwork/nyc.urnsession
docker cp urfix:/root/.urnetwork/nyc.urnsession .
```

**Load** (two steps: copy in, then load inside container):
```bash
docker cp atlanta.urnsession urfix:/root/.urnetwork/
docker exec -it urfix urnet-tools session load /root/.urnetwork/atlanta.urnsession
```

The load prompts for the passphrase, checks the network_id against the current account, backs up the existing files and stages the new session. Then it asks "Restart now? (Y/n)". If you answer yes, it kills the provider process, and the crash loop in the container's start script picks it up with the new identity.

> [!IMPORTANT]
> Save and load require an interactive TTY (`docker exec -it`, not just `docker exec`). The script will fail with a clear error if `-it` is omitted.

## 🩺 Viewing Proxy Health

You can view the full list of never-up and dropped proxies, as well as a live event log of proxy state transitions. These files persist on the config volume and survive container restarts, even if RAM logging is active.

- Persistent (always): `docker exec -it <container> proxy-health`
- Live-tail RAMLOGS on: `docker exec -it <container> sh -c "tail -F /dev/shm/urnetwork.log | grep -E '\[health\]\[proxies\]|\[pulse\]'"`
- Live-tail RAMLOGS off: `docker logs -f <container> 2>&1 | grep -E '\[health\]\[proxies\]|\[pulse\]'`

## 🏎️ Auto-Tune Performance

The Auto-Tune feature (`URNETWORK_PROFILE=auto`) automatically optimizes the provider based on server hardware.

It detects total system RAM, assigns buffer sizes, enables Eco mode on very low-RAM machines, and benchmarks disk speed on startup. If storage is too slow, it can automatically enable RAM logging to prevent disk I/O from bottlenecking the network stack.

Example Docker Run:

```bash
docker run -d \
  --name=urfix \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  -e AUTH=authcode \
  -e AUTHCODE='YOUR_AUTH_CODE' \
  -e URNETWORK_PROFILE=auto \
  -e URNETWORK_NODE_NAME=urfix \
  -e HOST_HOSTNAME=$(hostname) \
  -e PROXY_URL='https://example.com/your-proxy-list.txt' \
  -v urnetwork_data:/root/.urnetwork \
  -v /path/to/proxy.txt:/app/proxy.txt \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

> [!NOTE]
> Because Auto-Tune may enable RAM logging if it detects a slow disk, omit `--log-driver` and `--log-opt` from this command to avoid conflicts.

## 🔄 Automatic Updates

[Watchtower](https://containrrr.dev/watchtower/) can automatically pull new image versions and restart your container when an update is published. Add it to your `docker-compose.yml` alongside the `urnetwork` service:

```yaml
  watchtower:
    image: containrrr/watchtower
    container_name: watchtower
    restart: unless-stopped
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
    command: --cleanup --interval 3600 urfix
```

> [!IMPORTANT]
> The `urnetwork_data` volume is required when using Watchtower. Without it, Watchtower will pull a new image, recreate the container, and the auth code will be consumed again, which fails because auth codes are single-use. With the volume mounted, the existing JWT is reused.
> 
> **JWT Smart Refresh**: As of `v3.23.0-fix.17`, the container includes "smart refresh" logic. If the JWT stored in your volume expires, the provider will automatically detect this, delete the stale file, and attempt to re-authenticate using the `USER_AUTH` and `PASSWORD` environment variables if provided. This ensures your nodes stay online even if a JWT is revoked or corrupted during an update.

> [!NOTE]
> **Release warning**: A container never updates itself. Two minutes after start and every six hours, the provider reads the release feed and writes a warning to its log when a newer release is out, with the commands that pull the new image. With Watchtower the warning goes away at the next update. Set `URNETWORK_NO_RELEASE_CHECK=1` to stop the provider from reading the feed.

> [!NOTE]
> **Pelican Panel deployments**: When the image runs under a [Pelican panel](#-pelican-panel) with `PELICAN=yes`, the self-update scripts are disabled. The panel manages updates by re-pulling the published image. Runtime fetches are blocked to prevent silently replacing the audited fork binary mid-flight.

## ⏳ Idle Update

As of `v3.23.0-fix.26.5`, `urnet-tools idle-update` applies a pending provider update without interrupting active client sessions. It waits for a quiet traffic window before it swaps the binary. It does not update at once and cut off what is in flight:

```sh
docker exec -it <container> urnet-tools idle-update
```

It polls `billable_rate` every 10 seconds and waits until traffic stays at or below a threshold for a sustained window. Then it double-checks with 1-second polling for 10 seconds before it applies the update. A brief lull does not trigger an update while traffic still fluctuates.

| Flag | Default | Meaning |
|---|---|---|
| `--threshold <bytes/sec>` | `5120` (5 KiB/s) | Traffic at or below this is considered "quiet". |
| `--window <seconds>` | `300` (5 min) | How long traffic must stay quiet before updating. |

```sh
# Wait for a 10-minute quiet window under 10 KiB/s
docker exec -it <container> urnet-tools idle-update --window 600 --threshold 10240

# Skip waiting entirely and update immediately
docker exec -it <container> urnet-tools idle-update --window 0
```

> [!NOTE]
> If `billable_rate` is not available yet (the provider predates this feature, or has not written its first sample), `idle-update` treats the node as **not idle** and keeps waiting. The container tool has no time limit and no `--timeout` option, so it waits until the rate file appears. `--window 0` still reads the rate and prints a message if it is missing, but it skips the threshold check and the quiet-period verification and updates at once.

## 📊 (Optional) Running with vnStat Bandwidth Monitor

vnStat is retired. It is no longer built into the container, and `ENABLE_VNSTAT=true` now only prints a warning. Nothing listens on port 8080, and there is no `/var/lib/vnstat` volume to mount.

For traffic telemetry, use the Prometheus `/metrics` endpoint. It is on by default.

- The listen mode is `auto`, which takes the first free port from 9100 to 9103.
- In a container, it normally binds `0.0.0.0` inside the container. No ports are published by default, but other containers or hosts with a route to the container can still reach it.
- If the container detects a public address on its network, auto mode falls back to loopback and Tailscale.
- With `--network host` and no public address, the wide bind includes the private IPv4 addresses of the host.
- Outside a container, auto mode binds loopback and Tailscale addresses.
- Set `URNETWORK_METRICS` to pin one address (for example `100.64.0.10:9100`).
- To turn the endpoint off, set `URNETWORK_METRICS=off` (`false`, `no`, `0` and `none` also work). Or run `urnet-tools metrics off` and remove `URNETWORK_METRICS`, because any other nonempty value starts the endpoint again on restart or HotSwap.

## ⚙️ Environment Variables

| Variable | Requirement | Description |
|---|---|---|
| `AUTH` | Optional | Authentication mode: `authcode` (auth code from ur.io) or `userpass` (email/password). Defaults to `userpass` when credentials are provided, or `authcode` when an auth code is present. |
| `AUTHCODE` | Required on first start for `AUTH=authcode`, unless the state volume already holds a session | Single-use authentication code from https://ur.io. Exchanged on first start and stored to `/root/.urnetwork/jwt` on the persistent volume. |
| `USER_AUTH` | Required for `AUTH=userpass` | Account email or username. |
| `PASSWORD` | Required for `AUTH=userpass` | Account password. |
| `HOST_HOSTNAME` | Optional | Host server name passed into the container for dashboard identification. |
| `URNETWORK_NODE_NAME` | Optional | Custom label for webhook alerts and dashboard identification. |
| `PROXY_URL` | Optional | Live proxy list URL, fetched and merged on interval (see [Proxy URL Sources](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Proxy-URL-Sources)). |
| `PROXY_FILE` | Optional | Path inside the container to a proxy file, one `ip:port:user:pass` per line, for example `/app/proxies.txt` on a mounted volume. `provide` reads it as the proxy source when no `--proxy_file` or `--file` flag is given. A file that is missing, empty or has no valid proxy stops startup. |
| `URNETWORK_RAMLOGS` | Optional | Set to `1` to redirect logs to in-memory `/dev/shm/urnetwork.log`. |
| `URNETWORK_PROFILE` | Optional | Hardware profile (`auto`, `lowmem`, `eco`, `turbo-v4`, `turbo-v8`). |
| `TURBO` | Optional | Shorthand for turbo mode (`v4` or `v8`). |
| `URNETWORK_METRICS` | Optional | Prometheus listen address (e.g. `:9100`). |
| `URNETWORK_LOG_LEVEL` | Optional | `normal` (default) or `quiet`. Read at start. A saved `log-level` setting wins. We do not recommend `quiet` while you are troubleshooting. It hides lines that can help find the problem. |
| `URNETWORK_PORT_MAPPING` | Optional | `0` turns off the router port mapping for the extender. It is on by default. Add `--no-port-mapping` to `PROVIDER_ARGS` to get the same result. |
| `URNETWORK_FLEET_AUTO_SIGN` | Optional | `0` stops this container from asking for or signing a Top 200 fleet binding. It is on by default. Add `--no-fleet-auto-sign` to `PROVIDER_ARGS` to get the same result. |
| `URNETWORK_NO_RELEASE_CHECK` | Optional | `1` stops the provider from reading the release feed. |
| `ALL_OPERATORS` | Optional | Set to `1` to run `provide --all-operators`: one child provider per operator in the published list. The single `USER_AUTH`/`PASSWORD` login is skipped because each operator signs in on its own. See [Multi-Operator](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Multi-Operator). |
| `AUTO_REGISTER` | Optional | With `ALL_OPERATORS=1`: add `--auto-register`, signing in to each operator with the hotkey. Requires `HOTKEY_SEED_FILE`. |
| `HOTKEY_SEED_FILE` | Optional | With `ALL_OPERATORS=1`: path to the 32-byte hotkey seed used by `--auto-register`. Mount the file read-only. |
| `ALLOW_CLIENT_REGISTRATION` | Optional | `auto`, `Y` or `N`. `Y` always adds `--allow-client-registration`; `N` never does; `auto` adds it only when `/root/.urnetwork` has neither `.provider.key` nor an `operators/` directory (a fresh identity). |
| `MAX_MEMORY` | Optional | Passed as `--max-memory=<mem>`, for example `2gib`. With `ALL_OPERATORS=1` the supervisor splits it across the operator children. |
| `PROVIDER_ARGS` | Optional | Extra `provide` arguments appended verbatim and split on whitespace, for v33 flags without a dedicated variable (for example `--operators-url=... --operators-refresh=30m`). |

### Crashes, restarts and sign-in

- After three provider crashes in a row, the container exits with code 1. It keeps your login. Docker starts the container again only when a restart policy is set, such as `--restart unless-stopped`. Keep that policy.
- A crash of any kind keeps the saved login. Only exit code 78 clears it.
- Keep your `/root/.urnetwork` volume. A container with no volume gets a new client key, and the provider warns about it at start.
- In the Pelican panel with `USER_AUTH` and `PASSWORD`, the start checks the token while the provider runs. It checks every 600 seconds (`TOKEN_WATCH_SECONDS`). It signs in again when the token has expired. The provider picks up the new token without a restart.
- Set these settings when you create the container, with `-e`. Use the variables in the table above.

### 🧩 Multi-Operator Flags

The v33 operator flags can be set from the container environment. `docker/scripts/provider_env.sh` translates them into `provider provide` arguments. With none of the variables set, the command line is exactly `provide`, so existing containers are unchanged.

| Environment variable | Flag added to `provider provide` |
|---|---|
| `ALL_OPERATORS=1` | `--all-operators` |
| `AUTO_REGISTER=1` | `--auto-register` (only with `ALL_OPERATORS=1`; needs `HOTKEY_SEED_FILE`) |
| `HOTKEY_SEED_FILE=/path` | `--hotkey_seed_file=/path` (only with `ALL_OPERATORS=1`) |
| `ALLOW_CLIENT_REGISTRATION=Y` | `--allow-client-registration` |
| `ALLOW_CLIENT_REGISTRATION=N` | nothing |
| `ALLOW_CLIENT_REGISTRATION=auto` | `--allow-client-registration` only when the state directory has no `.provider.key` and no `operators/` directory |
| `MAX_MEMORY=2gib` | `--max-memory=2gib` |
| `PROVIDER_ARGS="--operators-url=..."` | the arguments, split on whitespace, appended last |

The two boolean variables accept `1`, `true`, `yes` and `on`, in any letter case. The values `0`, `false`, `no` and `off` turn them off.

`AUTO_REGISTER` and `HOTKEY_SEED_FILE` are refused when `ALL_OPERATORS` is off, because those flags exist only in the `provide --all-operators` usage. `PROVIDER_ARGS` applies to `provide` only. It is split on whitespace, so you cannot pass an individual argument that contains spaces this way.

Leave `AUTH` unset with `ALL_OPERATORS=1`. `AUTH=userpass` still makes the entrypoint require `USER_AUTH` and `PASSWORD`, and those are not used by the operator supervisor, which signs in per operator.

Example:

```bash
docker run -d \
  --name=urnetwork-multi \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  -e ALL_OPERATORS=1 \
  -e AUTO_REGISTER=1 \
  -e HOTKEY_SEED_FILE=/run/secrets/hotkey.seed \
  -e ALLOW_CLIENT_REGISTRATION=auto \
  -e MAX_MEMORY=4gib \
  -v urnetwork_multi:/root/.urnetwork \
  -v /etc/urnetwork/hotkey.seed:/run/secrets/hotkey.seed:ro \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

The first run with a fresh volume adds `--allow-client-registration` because `ALLOW_CLIENT_REGISTRATION=auto` sees no `.provider.key` and no `operators/` directory. Later runs do not add it. To add a new operator to an existing `operators/` tree, set `ALLOW_CLIENT_REGISTRATION=Y`.

## 🧩 Shared Entrypoint Layout

**Shipped in v3.23.0-fix.34.0** (it landed in v3.23.0-fix.33.1). The v33.1 batch consolidates the three Docker start scripts into one shared implementation. Only the script layout changes. No environment variable, image port, binary name or startup command changes.

| File | Role |
| :--- | :--- |
| `docker/scripts/entrypoint.sh` | The image entrypoint. Resolves `BUILD` and `AUTH`, validates the selected auth mode, checks or removes a stale stored JWT, and execs one wrapper. |
| `docker/scripts/start_stable.sh` | Thin wrapper. Sets `PROVIDER_MODE=stable` and `PROVIDER_FLAVOR=stable`, sources `provider_common.sh`, calls `main`. |
| `docker/scripts/start_jwt.sh` | Thin wrapper for the auth-code path. Keeps the `AUTHCODE` to `URNETWORK_AUTH_CODE` alias, sets `PROVIDER_MODE=jwt`, sources `provider_common.sh`, calls `main`. |
| `docker/scripts/start_nightly.sh` | Thin wrapper for the nightly flavor. Sets `PROVIDER_MODE=nightly` and `PROVIDER_FLAVOR=nightly`, sources `provider_common.sh`, calls `main`. |
| `docker/scripts/provider_common.sh` | The shared bootstrap: directory and architecture checks, proxy setup, custom network selection, identity reporting, the IP checker, the vnStat retirement warning, and the login and supervision paths. |
| `docker/scripts/provider_env.sh` | The v33 operator environment mapper. Its output is appended to `provide` exactly as before. |
| `docker/scripts/jwt_verify.sh` | Local JWT `exp` and `nbf` validation, sourced before a stored token is reused. |
| `docker/scripts/update_verify.sh` | Release selection and digest verification, sourced by the nightly path and `urnet-tools`. |

### Compatibility

- `BUILD` and `AUTH` keep their precedence. An explicit `BUILD` wins and logs the conflict warning when `AUTH` disagrees. `AUTH=userpass` maps to `stable` and `AUTH=authcode` maps to `jwt`. With neither set, the entrypoint chooses `jwt` when an auth code or a positional argument is present, and `stable` otherwise.
- `AUTHCODE` and `URNETWORK_AUTH_CODE` remain interchangeable aliases.
- `USER_AUTH` and `PASSWORD` are still required for `AUTH=userpass` or the stable login path, and are still used for self-healing in auth-code mode.
- `TURBO`, `URNETWORK_PROFILE`, `PELICAN`, `ENABLE_VNSTAT` and the other documented variables keep their existing handling.
- `ALL_OPERATORS`, `AUTO_REGISTER`, `HOTKEY_SEED_FILE`, `ALLOW_CLIENT_REGISTRATION`, `MAX_MEMORY` and `PROVIDER_ARGS` still map through `provider_env.sh`. With all of them unset, the command line is exactly `provide`.
- The exit 75 planned-restart loop and the exit 78 auth loop keep their existing behavior.

An expired token no longer stops a running provider. Every 10 minutes the container checks the saved token. If it has expired and `USER_AUTH` and `PASSWORD` are set, the container signs in again while the provider keeps running. Set `TOKEN_WATCH_SECONDS` to change the interval.

The consolidation was checked with the Docker script suites and an old-versus-new offline equivalence matrix. The matrix covers `BUILD` and `AUTH` conflicts, credentials, the auth-code alias, a positional JWT, `TURBO`, `PELICAN` and both restart loops. Live Pelican and arm64 execution were not part of that check.

## 🧾 Startup Checks and Debug Output

**The saved proxy configuration survives a start without `proxy.txt`.** The start script no longer deletes `~/.urnetwork/proxy` before it looks for `/app/proxy.txt`. If you start a container without mounting the file, the proxies saved on the state volume are kept and the log says so:

```
[INFO] Checking proxy configuration
[INFO] No proxy.txt found; kept existing proxy configuration
```

When nothing was saved either, the second line reads `No proxy.txt found; none configured`.

When `/app/proxy.txt` is mounted, the script imports it into a staging directory first. If the import succeeds and produces valid servers, a malformed saved configuration is moved aside and the new configuration is installed. If the provider import fails or produces no valid servers, a malformed file stays at `~/.urnetwork/proxy`.

- A failed import keeps a usable saved configuration, and the container carries on with it (`[WARN] Proxy import failed; kept the existing configuration`).
- If there is no usable saved configuration, the container stops with `[ERROR] Proxy import failed and no configuration is saved; refusing to start without the mounted proxy`. This stops the container from sending traffic from its own address.

**`DEBUG=true` does not print your credentials.** With `DEBUG=true`, the password-login path prints the exit code and output of the auth command to help find a failed login. The account email and password are no longer echoed. You see whether each is set and how long it is. The auth output is replaced by `[redacted]` when it contains either value.

```
DEBUG: USER_AUTH set=yes length=18
DEBUG: PASSWORD set=yes length=12
DEBUG: AUTH_EXIT_CODE=1
DEBUG: AUTH_OUTPUT=[redacted]
```

This applies to the shared login loop and to the Pelican login. Read a debug log before you post it, but it no longer carries the credentials.

**The IP checker reports a failed download as a failure.** With `ENABLE_IP_CHECKER=true`, the script downloads the checker to a temporary file, checks that the download succeeded, and only then runs it. A failed download logs `[WARN] IP checker fetch failed` and nothing is run. A checker that runs and fails logs `[WARN] IP checker script failed`. A success logs `[INFO] IP checker script ran successfully`.

## 🏛️ Legacy Variables

The following variables are preserved for full backward compatibility:

| Variable | Status | Description |
|---|---|---|
| `BUILD` | Deprecated | Legacy auth selector: `stable` (maps to `AUTH=userpass`), `jwt` (maps to `AUTH=authcode`), or `nightly`. Explicit `BUILD` takes precedence over `AUTH`. When `BUILD` is set without `AUTH`, a deprecation warning is logged advising use of `AUTH=userpass\|authcode`. |
| `URNETWORK_AUTH_CODE` | Alias | Earlier variable name for `AUTHCODE`. Both `AUTHCODE` and `URNETWORK_AUTH_CODE` are accepted interchangeably. |
| `ENABLE_VNSTAT` | Retired | vnStat and the port 8080 HTTP server are removed. If you set it to `true`, a warning is logged that advises moving to Prometheus metrics (`URNETWORK_METRICS`). The container keeps running safely with no inbound peer ports. The metrics listener stays on its default (see the Optional section above). |
| `ENABLE_IP_CHECKER` | Diagnostic | Opt-in public IP diagnostic script. Defaults to `false`. |

## 🐦 Pelican Panel

As of `v3.23.0-fix.30.8`, the provider image is importable into the [Pelican game-server panel](https://github.com/pelican-dev/panel) as a one-click egg. The egg ships with the audit-preferred defaults pinned: vnStat off, IP checker off, and runtime self-update disabled.

### Importing the egg

1. Download the egg JSON from the repo: `pelican/egg-urnetwork-323fix.json`
2. In Pelican admin, go to **Nests**, select or create a nest, and use **Import Egg** to upload the JSON.
3. The egg pulls `ghcr.io/full-bars/urnetwork-3.23-fix:latest` (multi-arch amd64/arm64).

### Configuration variables

| Variable | Editable | Description |
|---|---|---|
| `BUILD` | Yes | `stable`, `nightly`, or `jwt` |
| `USER_AUTH` | Yes | Email/phone for password-based auth. Required for `stable`/`nightly`, ignored for `jwt` |
| `PASSWORD` | Admin-only | Password for password-based auth. Required for `stable`/`nightly` |
| `AUTHCODE` | Admin-only | One-time auth code from [ur.io](https://ur.io). Required for `jwt` |
| `PELICAN` | Hidden | Always `yes`: set by the egg, not editable |
| `ENABLE_VNSTAT` | Hidden | Always `false` in the egg |
| `ENABLE_IP_CHECKER` | Hidden | Always `false` in the egg |

### Authentication modes

- **`BUILD=jwt`**: uses `AUTHCODE` (the one-time auth code from [ur.io](https://ur.io)). `pelican_panel.sh` calls `auth-provide "$AUTHCODE" -f` once and does not retry on failure.
- **`BUILD=stable`** or **`BUILD=nightly`**: uses `USER_AUTH` and `PASSWORD` for password-based authentication. It retries on failure and re-authenticates the JWT automatically after 3 crashes.

> [!NOTE]
> Under Pelican, `BUILD=nightly` currently behaves identically to `BUILD=stable`: the panel always routes through `pelican_panel.sh`, which runs the stable provider binary regardless of `BUILD`. The nightly-vs-stable binary split only applies outside Pelican mode. Don't rely on `BUILD=nightly` to get nightly binary behavior when `PELICAN=yes`.

### Resource requirements

The provider needs raw packet access on the node running the egg:

- Container capability `NET_ADMIN` (and typically `NET_RAW`)
- IP forwarding enabled on the host
- Outbound UDP allowed, for WebRTC P2P transport

No inbound ports need to be forwarded: the provider dials out.

### Update behavior

Under Pelican (`PELICAN=yes`), the self-update checks in `start_nightly.sh` and `urnet-tools update` are **disabled**. The published image is the single source of truth; to update, re-pull the image via the panel (**Settings → Reinstall**) or `docker pull`.

### Testing

The egg ships with automated CI checks (`docker/scripts/test_pelican_gates.sh` for egg JSON structure, variable contracts, and PELICAN-gate behavior; `docker/scripts/test_pelican_smoke.sh` for a full boot smoke test against a fake provider binary). For a real-panel import walkthrough and log output to expect, see `pelican/README.md`.

## Letting the Thrash Watchdog Restart the Container's Provider

The swap-thrash watchdog ([details](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration#swap-thrash-watchdog)) restarts the provider by exiting with status 75. Inside a container, the watchdog counts the container as a supervisor, the same as systemd and OpenRC. The provider therefore restarts with no extra switch. Self-heal is the only switch.

```yaml
services:
  provider:
    image: ghcr.io/full-bars/urnetwork-3.23-fix:latest
    restart: unless-stopped
    environment:
      URNETWORK_SELF_HEAL: "1"
    volumes:
      - ur_config_1:/root/.urnetwork   # the thrash cap and its 24h ceiling live here
```

The start scripts (`start_stable.sh`, `start_nightly.sh`, `start_jwt.sh` and the provider loop of the Pelican egg) treat exit 75 as a planned restart. They wait 5 seconds, restart the provider and leave the JWT alone.

Without a writable, persistent `~/.urnetwork`, the watchdog logs `persist-failed` and never exits. On runtimes that do not create `/.dockerenv` (Podman and Kubernetes), also set `URNETWORK_CONTAINER=1`.

## IPv6

By default, Docker bridges only provide IPv4, so a container runs IPv4-only unless you use host networking, enable IPv6 on the default bridge, or attach a user-defined IPv6 network. That applies to any provider container, whether or not the extender role is enabled.

See the [Docker IPv6 setup and verification steps](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender#docker) in the Extender guide for host checks, `docker run` and Compose examples, container checks, and firewall notes.

With IPv6 on, the provider-local rule also learns the public IPv6 address of the container. A second lookup over IPv6 reports that address to the rule only. The startup script sets `URNETWORK_PUBLIC_IP` to the IPv4 address, and the dashboard keeps that IPv4 form. See [Configuration](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration) for the rule.
