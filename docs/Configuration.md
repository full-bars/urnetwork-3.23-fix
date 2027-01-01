# ⚙️ Configuration Reference

> [!IMPORTANT]
> **As of v3.23.0-fix.31.0, systemd and native installs configure the provider
> through the control socket, not by hand-editing `override.conf`.**
> `URNETWORK_PROFILE`, `URNETWORK_RAMLOGS`, `GOMEMLIMIT` and `GOGC` are now held
> in the provider's runtime state and set with `urnet-tools`:
>
> ```bash
> urnet-tools turbo v8          # profile
> urnet-tools ramlogs on        # ramlogs
> urnet-tools set gogc 200      # any runtime tuning key
> ```
>
> The environment variables below still work and remain the configuration
> surface for **Docker**, where they are passed to the container. On systemd,
> prefer `urnet-tools`: it is the single source of truth that `urnet-tools set`
> and `urnet-tools status` both read, and a hand-edited drop-in can silently
> disagree with it. See [Control Socket & Runtime Settings](#-control-socket--runtime-settings).

## 🌍 Environment Variables

Quick jump:
- [Authentication & Identity](#-authentication--identity)
- [Performance & Hardware Profiles](#-performance--hardware-profiles)
- [Proxy Feeds & Reaping](#-proxy-feeds--reaping)
- [Self-Healing & Resource Pressure](#-self-healing--resource-pressure)
- [Monitoring & Telemetry](#-monitoring--telemetry)

### 🔑 Authentication & Identity

| Variable | Default | Description |
| :--- | :--- | :--- |
| `AUTH` | - | Authentication mode for Docker: `authcode` (auth code from ur.io) or `userpass` (email/password). Preferred over `BUILD`. |
| `AUTHCODE` | - | One-time authentication code for `AUTH=authcode`. Exchanged on first start and saved to `/root/.urnetwork/jwt`. Alias for `URNETWORK_AUTH_CODE`. |
| `BUILD` | `stable` | Legacy Docker selector (`stable`, `jwt`, `nightly`). Deprecated for auth selection: use `AUTH=userpass\|authcode`. |
| `USER_AUTH` | - | Your email. Required if `AUTH=userpass` (or `BUILD=stable`). Also used for **self-healing** in authcode mode to refresh expired tokens. |
| `PASSWORD` | - | Your password. Required if `AUTH=userpass` (or `BUILD=stable`). Also used for **self-healing** in authcode mode to refresh expired tokens. |
| `URNETWORK_AUTH_CODE` | - | Legacy alias for `AUTHCODE`. Single-use auth code for first run. Ignored once a JWT exists in the volume. |
| `URNETWORK_WALLET_ALLOW_ODD_INTERVAL` | - | Set to `1` to allow an explicit consent interval that would leave epochs unpaid: a from-epoch far ahead of the current epoch, or a window that does not cover the full 65,536-epoch span. Without it, `provider wallet challenge` and `provider wallet set` refuse with the reason. See [Wallet consent](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Operations). |
| `UR_API_URL` | `https://api.bringyour.com` | Custom API URL, for operators running their own backend. Must be set together with `UR_CONNECT_URL`. Applied once at startup via `provider choose_network` and persisted to `~/.urnetwork/network.json`, so it survives restarts if that directory is on a volume, same as the JWT. |
| `UR_CONNECT_URL` | `wss://connect.bringyour.com` | Custom connect (WebSocket signaling) URL, for operators running their own backend. Must be set together with `UR_API_URL`. See `UR_API_URL`. |
| `URNETWORK_LOG_LEVEL` | `normal` | `quiet` hides high volume log lines. A saved `log-level` setting wins. We do not recommend `quiet` while you are troubleshooting. It hides lines that can help find the problem. |
| `URNETWORK_NODE_NAME` | hostname / redacted IP | Friendly label for dashboard identity and webhook alerts. |
| `URNET_NO_AUTOINSTALL` | - | Installer only, not read by the provider. Set to `1` to stop the Linux installer from installing a missing downloader (`curl` or `wget`) or JSON parser (`jq` or `python3`) through the package manager; it stops with a message instead. See [Installation](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Installation). |
| `HOST_HOSTNAME` | - | Pass the host server name into the container. Use `-e HOST_HOSTNAME=$(hostname)` with `docker run` or `HOST_HOSTNAME=${HOSTNAME}` in Compose. |

### ⚡ Performance & Hardware Profiles

| Variable | Default | Description |
| :--- | :--- | :--- |
| `URNETWORK_PROFILE` | - | Advanced provider profile: `auto`, `lowmem`, `eco`, `turbo-v4`, or `turbo-v8`. For turbo, prefer `TURBO`. On systemd/native, set this with `urnet-tools turbo/eco/lowmode/auto` rather than a drop-in (v31+). |
| `URNETWORK_RETAINED_ACK_TIMEOUT` | `240` | Seconds a provider send sequence holding retained returns (TCP and prepared datagram) may go with nothing acknowledged before it gives up and fails those returns. Any acknowledgement restarts the clock. `0` turns the bound off, leaving retained items to their 10x ack-timeout backstop. The shipped value is a first guess and has not been validated against fleet ack-silence data. An empty, negative or unparseable value keeps `240`. |
| `URNETWORK_GOVERN` | `enforce` | Backend-outage protection for the platform transport, **on by default**. Leave it unset. `shadow` observes and logs `[govern]` lines but never delays a connect, and `off` does nothing; both are emergency overrides for rollback or debugging, and an unrecognised value counts as `enforce`. See [Backend outage protection](#backend-outage-protection). |
| `TURBO` | - | Set to `v4` or `v8` to enable turbo mode. Prefer this variable for Docker turbo mode. |
| `URNETWORK_RAMLOGS` | `0` | Set to `1` to redirect provider logs to RAM instead of stdout. Cannot be used with Docker `--log-opt`. On systemd/native, set this with `urnet-tools ramlogs on\|off` (v31+). |
| `URNETWORK_MESSAGE_POOL_SHARD_COUNT` | `16` | Number of internal mutex shards per message-pool size class. Higher values reduce lock contention at high packet rates. Must be a power of two, 1–256. Set to `1` to disable sharding (pre-v24.35 behavior). Sane values: `8` (moderate), `16` (default), `32` (high-pps tier3+). |
| `URNETWORK_ALT` | on | Use the platform's `alt.` host (for example `alt.bringyour.com`). H3, H3 over DNS and the DNS pump connect to it instead of the `connect.` host. Api requests get two more routes through it: HTTP/3 on UDP 443 and HTTP/3 in DNS packets on UDP 53 and 4053. An api route that has not worked yet starts after 3 seconds without an answer, or when the other routes fail. A proxy identity never uses the api routes. Set `off` (or `0`, `false`, `no`) to turn both off. A carrier does not fall back by itself when the alt host is unreachable. H1 always uses the `connect.` host. With `platform_auth on`, requests to a checked host do not use the api routes through `alt.`. |
| `URNETWORK_METRICS` | - | Controls the Prometheus `/metrics` endpoint. Set an exact bind address, for example `100.64.0.10:9100`. Set `off` (or `0`, `false`, `no` or `none`) to disable the endpoint. Set `auto` for the default bind. At a restart or HotSwap, this variable overrides `urnet-tools metrics listen` and the saved `metrics off` setting. To keep metrics off, remove this variable as well as running `urnet-tools metrics off`. If the variable is unset, `urnet-tools metrics on` binds loopback plus Tailscale on bare metal. In a container it binds all IPv4 interfaces, unless the container's network has a public address. Then it falls back to loopback plus Tailscale. Never bind a public interface. See [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring). |
| `URNETWORK_NO_RELEASE_CHECK` | - | Set to `1` (any value except `0`, `false` or `no`) to stop the provider from reading the release feed. By default it asks the feed two minutes after start and every six hours, and writes a warning to its log when a newer release is out and nothing installs it. It never installs anything. A container is told to pull the new image. Any other install is told to run `urnet-tools update`, or its package manager's command, once the release is more than eight days old. |
| `URNETWORK_SKIP_AUDIT` | `0` | Set to `1` to skip the whole startup system audit (ulimit and conntrack checks, and the disk benchmark). |
| `URNETWORK_DISK_BENCH` | unset | Controls only the startup disk write benchmark. The benchmark runs only under `URNETWORK_PROFILE=auto`, and it decides whether to switch to RAM logs. Unset: it runs on bare metal and VMs, never inside a container, and never while the host disk is busy. `1`: it also runs in a container (still skipped when the disk is busy). `0`: it never runs. It writes at most 256 MiB or one sixty-fourth of the free space, whichever is smaller, and stops after 3 s. It writes only inside the state dir and caches its result (see `urnet_disk_write_mbps` and `urnet_disk_slow` in `/metrics`). |
| `GOTRACEBACK` | - | Set to `crash` to produce full goroutine stack traces on Go runtime crashes. Add `Environment="GOTRACEBACK=crash"` to the systemd override.conf. |

### 🌐 Proxy Feeds & Reaping

| Variable | Default | Description |
| :--- | :--- | :--- |
| `PROXY_URL` | - | Live proxy list URL, fetched and merged on an interval. Comma-separate for multiple sources. See [Proxy URL Sources](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Proxy-URL-Sources). |
| `PROXY_URL_REFRESH` | `1h` | How often `PROXY_URL` is re-fetched to add new entries. |
| `PROXY_URL_MAX` | `500` | Caps total proxies sourced from `PROXY_URL`. `0` = unlimited. |
| `PROXY_DEAD_CLEANUP_SCOPE` | `url` | `none`, `url`, or `all`: which proxies the automatic dead-proxy cleanup may touch. Default `url` means only URL-sourced dead proxies are cleaned up automatically. |
| `PROXY_DEAD_CLEANUP_INTERVAL` | `6h` | Base cadence of the automatic cleanup job, when scope is not `none` (shrinks under pressure when self-heal is on). The reaper runs this often to sweep dead proxies from the allowed sources. |
| `URNETWORK_PROXY_TARGET_FAMILY` | `v4` | Startup default for the `proxy_target_family` control key: which resolver picks the address family of a proxied dial's destination. `v4` resolves the target here with an A-only query and hands the proxy an IPv4 literal, which is the behaviour every release before this setting had. `proxy` passes the destination hostname to the SOCKS5 proxy untouched, so the proxy's own A and AAAA answers decide the family. The control key overrides this value and is re-applied at startup; see the `proxy_target_family` row under [Control Socket & Runtime Settings](#-control-socket--runtime-settings). |
| `URNETWORK_PROXY_IPV6_PROBE` | `on` | Startup default for the `proxy_ipv6_probe` control key. Whether the background sweep probes proxies for IPv6 capability. Set to `off` (or `0`, `false`, `no`) to start with IPv6 capability probing disabled. The `proxy_ipv6_probe` control key overrides this value and is re-applied at startup. |

### 🌐 Extender Serving Role

> The extender is on by default and needs no variable. The variables below only tune it. Turn it on or off at runtime with `urnet-tools extender on|off`. Discovery has its own switch, `urnet-tools set extender-discovery off|on|feed-only`. It defaults to `on` when the extender role runs, and saved `off` and `feed-only` choices are respected. See [Extender](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender).

| Variable | Default | Description |
| :--- | :--- | :--- |
| `URNETWORK_EXTENDER` | on | The extender role is on by default on the provider's direct (unproxied) slot. It listens on tcp 443, quic 443 and dns 4053, and it asks the platform to list the host so censored clients are sent to it. Set `off` to start with it off. The saved control setting wins over this variable: `urnet-tools extender disable` turns it off across restarts, `urnet-tools extender enable` turns it back on, and `urnet-tools extender status` shows whether it works. An unrecognised value is ignored and logged. The role keeps its identity in `~/.urnetwork/.provider.extender.key` (mode 0600, created on first use). Never copy that file to another box. The dns carrier on udp 4053 also answers ordinary DNS queries. It resolves them over DoH and rate limits each source. Firewall that port like any resolver you expose if you do not want this. TCP 443 must be reachable from the internet so the platform can list the host. Binding 443 needs `CAP_NET_BIND_SERVICE` or root. See [Extender](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender). |
| `URNETWORK_EXTENDER_ALLOWED_HOSTS` | - | Extra hosts the extender may forward to, exact hosts or `*.domain` wildcards, comma-separated. They are added to the platform's own hosts (for `api.bringyour.com`: `bringyour.com` and `*.bringyour.com`), which are always allowed because the platform's activation proof forwards to its own API through the extender. |
| `URNETWORK_EXTENDER_WEBRTC` | `on` | The extender serves and dials the webrtc carrier, which reaches a host with no public inbound address by ICE hole punching. It uses short-lived UDP ports and public STUN servers, and it can offer a host whose TCP 443 is held. Set `off` (or `0`, `false`, `no`) to turn it off. |
| `URNETWORK_PORT_MAPPING` | `on` | While the extender runs behind a router, ask the router (PCP, NAT-PMP or UPnP) to forward TCP 443, UDP 443 and UDP 4053 to this host. Set to `0` (or `false`, `off`, `no`) to turn it off. `provider provide --no-port-mapping` does the same for one run. |
| `URNETWORK_EXTENDER_TCP443` | `on` | Startup default for the TCP 443 TLS carrier (`extender_tcp443`). Set `off` to stop listening on TCP 443. Saved `urnet-tools set extender-tcp443 on\|off` wins over this variable. Note: the platform verifies extenders over TCP 443, so disabling it keeps the host from being newly listed. |
| `URNETWORK_EXTENDER_UDP443` | `on` | Startup default for the UDP 443 QUIC carrier (`extender_udp443`). Set `off` to stop listening on UDP 443. Saved `urnet-tools set extender-udp443 on\|off` wins over this variable. |
| `URNETWORK_EXTENDER_UDP4053` | `on` | Startup default for the UDP 4053 DNS carrier (`extender_udp4053`). Set `off` to stop listening on UDP 4053. Saved `urnet-tools set extender-udp4053 on\|off` wins over this variable. |
| `URNETWORK_EXTENDER_UDP53` | `on` | Startup default for the UDP 53 DNS carrier (`extender_udp53`). Set `off` to stop listening on UDP 53. Saved `urnet-tools set extender-udp53 on\|off` wins over this variable. |
| `URNETWORK_EXTENDER_DNS53` | `on` | Legacy startup switch for UDP 53 (needs the same privilege as 443; a failed bind only logs a warning). Set `off` to skip port 53 when neither `extender_udp53` nor `URNETWORK_EXTENDER_UDP53` is set. |
| `URNETWORK_EXTENDER_SECRETS` | - | Shared secrets that make this host a private extender, comma or newline separated. A private extender accepts only signed requests, skips public activation, discovery and gossip, and does not appear in the platform listing. Ordinary DNS still answers on UDP 4053 and 53 without a secret. Prefer `urnet-tools extender secrets set` (state file, mode 0600) or `URNETWORK_EXTENDER_SECRETS_FILE`. See [Extender](Extender#private-extenders). |
| `URNETWORK_EXTENDER_SECRETS_FILE` | - | File of one shared secret per line for private extender mode. The state file from `urnet-tools extender secrets set` wins over this variable. A configured source that cannot be read stops the extender role from starting. See [Extender](Extender#private-extenders). |
| `URNETWORK_PRIVATE_EXTENDER_FILE` | - | File of `<ip> <secret>` or `<ip>=<secret>` lines naming the private extender(s) the direct slot must use. The state file from `urnet-tools extender private set` wins over this variable. See [Extender](Extender#private-extenders). |
| `URNETWORK_PRIVATE_EXTENDER_ADDRESS` | - | Address of one private extender for the direct slot. Must be set with `URNETWORK_PRIVATE_EXTENDER_SECRET`. See [Extender](Extender#private-extenders). |
| `URNETWORK_PRIVATE_EXTENDER_SECRET` | - | Shared secret for `URNETWORK_PRIVATE_EXTENDER_ADDRESS`. Never printed in logs, status or metrics. See [Extender](Extender#private-extenders). |
| `URNETWORK_PRIVATE_EXTENDERS` | - | Comma or newline separated `<ip> <secret>` or `<ip>=<secret>` entries for the direct slot's private extender override. Precedence: state file, `URNETWORK_PRIVATE_EXTENDER_FILE`, address plus secret, then this list. See [Extender](Extender#private-extenders). |

### 🩹 Self-Healing & Resource Pressure

| Variable | Default | Description |
| :--- | :--- | :--- |
| `URNETWORK_SELF_HEAL` | `0` (off) | Set to `1` to enable the pressure-based self-heal system: proportional URL-fetch pacing, probe concurrency scaling, pressure-scaled cleanup/reaper cadence, and AIMD proxy-pool sizing. Off by default: with self-heal off, every actuator behaves exactly as it did before this system existed. Toggle at runtime with `urnet-tools self-heal on`, `urnet-tools self-heal off`, or `urnet-tools self-heal status` (no restart required; the monitor starts sensing within ~30s). |
| `URNETWORK_FLEET_AUTO_SIGN` | `on` | Set to `0` (or `false`, `off`, `no`) so this provider never asks for or signs a Top 200 fleet binding. The same as `provide --no-fleet-auto-sign`. For a system service, set it in the service environment. See [Top 200 from the app](Bittensor-Head-Tier#top-200-from-the-app). |
| `URNETWORK_H3` | unset | Beta (v3.23.0-fix.32.9). Set to `on` (or `1`, `true`, `yes`) to run an H3 (QUIC) transport beside H1 for the **direct** identity only. That is the identity that reaches the platform from the host's own address. This variable alone does not give H3 to a proxied identity. The `h3` control key can (see below). When it is unset, the `h3` mode is `direct`: H3 and the DNS carriers wait as fallbacks behind H1. A node with no proxy source (direct-only) defaults to `on` once the proxy reload settles, because it has a single identity and the extra socket is the whole cost. It returns to the normal default when proxies are added. A default never turns H3 `off`, and an `h3` value you set always wins. H1 stays the health signal. If H3 cannot connect (for example UDP is filtered), it backs off quietly for up to 10 minutes. This is not counted as a backend or proxy failure, and you see one `[t]h3 unavailable, staying on h1` line. H3 costs one extra platform connection per box, and its socket bytes count into the identity's total traffic, not billable. No platform-side gain is proven. This is only the startup default. The `h3` control key overrides it and switches H3 on or off live (see below). |
| `URNETWORK_PLATFORM_AUTH` | `default` | Startup default for the `platform_auth` control key: `default`, `on` or `off`. The key overrides this value, and clearing the key hands the decision back to it. Another value counts as unset. See the `platform_auth` row under [Control Socket & Runtime Settings](#-control-socket--runtime-settings). |
| `URNETWORK_TLS_HELLO` | `chrome` | Startup default for the `tls_hello` control key. `chrome` (also `on`, `1`, `true`, `yes`) presents the current Chrome TLS ClientHello on new connections of the normal and resilient dialers. `go` (also `off`, `0`, `false`, `no`) presents Go's own hello instead. The key overrides this value in both directions (a persisted `go` beats `chrome` here), is re-applied at startup, and clearing the key hands the decision back to this variable. Only new connections are affected: open ones keep the handshake they made. See the `tls_hello` row under [Control Socket & Runtime Settings](#-control-socket--runtime-settings). |
| `URNETWORK_PROXY_AUDIT` | `0` (off) | Set to `1` to enable automated [proxy audit](#proxy-audit) and quality enforcement: parks paid and file proxies that grade as proven junk. Off by default (observe mode). Toggle at runtime with `urnet-tools proxy audit on\|off\|status\|release` without restarting or dropping sessions. |
| `URNETWORK_OOM_CAP` | `shadow` | OOM-aware start cap. `shadow` (default) decides and logs what it would do after a kernel OOM kill since the previous start; `on` enforces the automatic cap (the tighter of it and your `proxy trim` cap applies); `off` disables it and forgets any standing automatic cap, so a cap set days earlier does not resume when you switch back on. Runtime switch: `urnet-tools set oom-cap on\|off\|shadow`; any source saying `off` wins. Decisions are recorded in `~/.urnetwork/autopilot.jsonl`. See the [capacity control log lines](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md). |
| `baseline` (control key) | `on` | Whether the provider records its own behaviour in `~/.urnetwork/baseline.jsonl`. On by default, because a free upgrade baseline is the point: you should not have to configure anything to be able to judge the next upgrade. `urnet-tools set baseline off` stops recording at once, without a restart, and keeps the existing file: it is the only record of this box's behaviour before an upgrade. Clearing the key restores `on`. Read with `urnet-tools baseline show` and compared with `urnet-tools baseline compare`. |
| `URNETWORK_BASELINE_INTERVAL` | `15m` | How often the baseline recorder samples itself, for a faster canary or a shorter soak. The first sample is 5 minutes after start rather than immediately, because a sample at t=0 measures a pool that has not launched yet. Values below one minute are clamped up to one minute. Changing it does not affect samples already recorded. |
| `URNETWORK_ADAPTIVE_GC` | on | Consolidated adaptive GC governor in the pressure monitor. On by default for every profile. It tightens GOGC below the profile baseline under memory pressure: the tighter of process heap fraction and host available RAM wins. Set to `0`, `false`, `off`, or `no` to disable it. If the operator sets `GOGC` directly, the governor backs off entirely and never touches the knob. |

### 📊 Monitoring & Telemetry

| Variable | Default | Description |
| :--- | :--- | :--- |
| `ENABLE_VNSTAT` | - | Retired. vnStat and port 8080 HTTP server have been removed. Accepted for backward compatibility (starts no server and logs a warning). |
| `ENABLE_IP_CHECKER` | `false` | Diagnostic only. Prints your full public IP to container logs on startup via an external script. Distinct from dashboard identity reporting, which sends only a redacted IP. |
| `/metrics` endpoint | `on` | Prometheus `/metrics` is on by default, and the listener starts at provider boot. It binds the first free port from `9100` to `9103`, normally `9100`. Read the real address from `urnet-tools metrics status`. No `URNETWORK_METRICS` variable is required, because the setting is saved and re-applied at startup. The default bind is loopback plus this machine's Tailscale addresses on bare metal. A container binds all IPv4 interfaces unless its network has a public address, and then it falls back to loopback plus Tailscale. Scrape `http://<host>:9100/metrics` with Prometheus or any compatible collector. Turn it off with `urnet-tools metrics off`. To keep it off across restarts and HotSwap, also remove `URNETWORK_METRICS`, because an address value starts the listener again. `URNETWORK_METRICS=off` (or `0`, `false`, `no` or `none`) disables the endpoint, and `auto` restores the default bind. |
| `URNETWORK_PUBLIC_IP` | `<auto-detected>` | Override the public IP shown in the dashboard identity label and reported to the provider-local security guard. Does not change the actual egress IP. Remote client traffic outside same-network (`Network`) mode targeting this address is refused with `provider-local`. Auto-detected via `ip.me` on native/systemd installs, and auto-set by Docker startup scripts. The autodetect also looks up the public IPv6 address over IPv6 and reports it to the guard only, so the guard covers an IPv6 egress; the dashboard label stays IPv4. Create `~/.urnetwork/disable_ip_autodetect` or run `urnet-tools ip-detect off` to prevent autodetection. Setting this variable skips the IPv4 lookup only. The IPv6 lookup for the guard still runs. See [Node-Identity.md](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Node-Identity). |
| `URNETWORK_HEALTH_INTERVAL` | `5m` | How often to emit a `[health]` heartbeat log line. Includes uptime, RAM stats, and active connection count. Accepts Go duration strings such as `10m` or `1h`. Minimum `1m`. |
| `URNETWORK_PPROF` | - | An explicit override of the diagnostics address, for example `127.0.0.1:6060`. Loopback diagnostics are on by default at `127.0.0.1:6060` through the `pprof` setting (`urnet-tools set pprof off` turns them off, `urnet-tools set pprof 127.0.0.1:7000` moves them). When this variable is set it decides the address and the `pprof` setting waits. Serves `/debug/pprof/*`, `/metrics/pool` and `/metrics/errors`; only literal loopback IPs are accepted. |
| `URNETWORK_PROXY_BENCHMARK` | - | Set to `true` to enable per-proxy latency monitoring. Off by default. Probes: TCP connect every 5 min (raw RTT to proxy port), SOCKS5 CONNECT every 15 min (end-to-end through proxy). Staggered startup jitter prevents thundering herd. ~104 GB/month at 10k proxies. |
| `URNETWORK_PROXY_BENCHMARK_ENDPOINT` | `connect.bringyour.com:443` | Target for the SOCKS5 CONNECT latency probe. Measured end-to-end through each proxy. |
| `URNETWORK_AUTH_UNLIMITED` | `false` | Bypass the auth rate limiter; every auth attempt fires immediately. Equivalent to creating `~/.urnetwork/fast_auth`. Only for trusted or benchmark environments. |
| `URNETWORK_SHM_LOG` | `/dev/shm/urnetwork.log` | Path for the RAM log. |
| `URNETWORK_PROXY_HEALTH_DIR` | `<home>/.urnetwork` | Directory for persistent `proxy_health.state` and `proxy_traffic.state` files (Docker: `/root/.urnetwork`). |
| `URNETWORK_CONTAINER` | unset | Set to `1` to mark the process as containerized when `/.dockerenv` is absent (Podman, Kubernetes and other runtimes). A container counts as a restart supervisor for the thrash watchdog's exit 75. |
| `URNETWORK_CONTAINER_NAME` | `<container-id>` | Container name used in copy-paste `docker exec <name> tail -F` hints for RAM logs. |
| `WARP_HOST` | `<hostname>` | Override the host string reported by the warp status endpoint. Diagnostic only. |

## 📄 `proxy_probe.json` (Stage-1 Gate)

Location: `~/.urnetwork/proxy_probe.json`. Controls the stage-1 table-probe
quality gate for URL-source proxy admission (see
[Proxy URL Sources](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Proxy-URL-Sources#-stage-1-quality-gate)). All
fields are optional; omitted fields keep their default. The file is
re-read on a short cache (a few seconds), so changes take effect without
a restart.

| Field | Type | Default | Meaning |
|---|---|---|---|
| `enabled` | bool | `true` | Kill switch. `false` disables stage-1 entirely; proxies are admitted on stage-0 alone. |
| `sample_width` | int | `12` | Intended sample base width, in destination-table hosts. |
| `min_sample_width` | int | `0` | The small width a probe starts at. The paid grader forces 6. A clean verdict settles here and spends almost no probe bandwidth. |
| `max_sample_width` | int | `36` | Upper bound adaptive sample growth may reach for a borderline proxy. |
| `timeout_ms` | int | `4000` | Per-target dial timeout, in milliseconds. |
| `pass_bar` | float | `0.6` | Minimum score (fraction of successful dials) required for admission to the auth queue. |
| `preferred_bar` | float | `0.9` | Score threshold above which a proxy is marked preferred tier. |
| `borderline_band` | float | `0.15` | Half-width around the pass bar that counts a proxy as borderline. A borderline score grows the sample toward `max_sample_width`; a score farther away is a decisive verdict and stops at the base width. |
| `use_spread_order` | bool | `true` | Draw each sample block from a fixed, content-keyed spread of the destination table instead of consecutive rows. The table is grouped by theme, and a failure inside a theme is correlated, so a consecutive block could fail as a group and condemn a proxy whose capability never changed. `false` restores the consecutive-row sampler. |
| `min_confirm_dials` | int | `0` | The fewest dials a below-bar pass must attempt before it may convict a proxy. The floor gates both the early abort and the final verdict, so a pass that runs out of block below the floor keeps its previous grade. The paid grader forces 6; the URL admission path and the reaper keep 0. `-1` forces the floor off on the paid path. |
| `max_paid_probes_per_tick` | int | `200` | Cap on how many paid/file proxies one 5-minute scoring sweep probes. |
| `stage0_liveness` | bool | `false` | One-dial SOCKS5 and API reachability gate before a sample block. The paid grader forces true. |

Example, disabling the gate entirely:

```json
{"enabled": false}
```

## 📝 Critical Event Log

Since v3.23.0-fix.25.14, the provider writes a per-process event log to `~/.urnetwork/events.log`. The log is on disk, so it survives restarts. It records STARTUP, SIGNAL, PROVIDER EXIT, PANIC and FATAL events. It is capped at 1 MiB and rotates automatically.

```bash
cat ~/.urnetwork/events.log
```

## 🔌 Control Socket & Runtime Settings

*(v3.23.0-fix.31.0+, systemd and native installs)*

| Path | Purpose |
| :--- | :--- |
| `~/.urnetwork/provider.sock` | Unix domain socket, owner-only `0600`. The live control plane `urnet-tools` talks to. |
| `~/.urnetwork/provider_state.json` | Persisted runtime state. The provider is its single writer (atomic temp file + rename). |
| `~/.urnetwork/pending_overrides.json` | Queue for changes made while the provider is stopped. Flock-guarded (the provider takes the same lock when it consumes the queue, so a change written during the merge cannot be lost). At the next start the provider renames it to `pending_overrides.claimed.<seq>.<id>`, applies it once, records a receipt in `provider_state.json` and deletes the claimed file. The claim takes a sequence one past every source that can hold one, including the superseded-key records. A queued value is checked by the same rules and 4 KiB limit as a socket `set`. A kill at any point cannot apply it twice or lose it. The guarantee covers a process crash and does not cover a power loss. After a power loss that undoes the removal of a claimed file, the file can come back without its receipt. The provider replays nothing from it and stops applying queued changes at that file, and the log names it. Remove that file to continue. A socket `set` or `clear` is refused when the provider cannot list the claimed files, with an error that names this queue file and the state directory. |
| `~/.urnetwork/pending_overrides.rejected.json` | Queued changes the provider refused when it read the queue, including a value the socket's own rules reject: a plain JSON list of `op`, `key`, `value`, `reason` and `at`, newest 50 kept. If this file cannot be written, the provider keeps the claimed queue file and retries later, and `status` cannot report that refusal until then. The reason is the provider's own message, cut at 200 bytes on a character boundary so the file stays readable. It is never deleted automatically. Fix the value, run the command again, then remove the file. `urnet-tools status` shows a warning row while it holds entries. |

```bash
urnet-tools set                     # list current overrides
urnet-tools set proxy-url-refresh 5m # change one, live, no restart
urnet-tools set proxy-url-refresh off # clear it
```

**Capacity and dialer settings (v3.23.0-fix.32.8, v3.23.0-fix.32.9).** Five settings are control keys. `smart_dialer` has its own command; the rest are set with `urnet-tools set`. All are persisted and re-applied at startup; all but `smart_dialer` take effect live.

| Key | Values | Default | Command | What it does |
| :--- | :--- | :--- | :--- | :--- |
| `oom_cap` | `on`, `off`, `shadow` | `shadow` | `urnet-tools set oom-cap on\|off\|shadow` (or `URNETWORK_OOM_CAP` in the unit) | OOM-aware start cap. After a kernel OOM kill of the provider's own cgroup subtree the next start runs 80% of the peak running proxies, never below the larger of 50 and desired/4, at most 3 reductions per 24h, relaxing 10% at a start that comes a full clean day after the last change. `shadow` decides and logs and enforces nothing; `on` enforces; `off` disables it and forgets a standing cap. Any source saying `off` wins, even against `URNETWORK_OOM_CAP=on`. The effective cap is the tighter of this and your `proxy trim` cap. |
| `mem_shed` | `on`, `off`, `shadow` | `shadow` | `urnet-tools set mem-shed on\|off\|shadow` | Memory shed. When the live heap plus stacks stays at its memory limit and the host is short of memory for ten minutes, it lowers a running-proxy cap by about 5 percent (rounded up) every 5 minutes, never below 50 proxies and never more than 30 percent of the starting pool in a day. It stops for an hour when a step frees too little, waits during a thrash escalation, lets the pool regrow slowly to 90 percent of the starting level when the host is calm, and the cap expires a day after the last step. `shadow` (default) only logs `[proxy][memshed]` lines. The cap sheds the lowest ranked proxies first, so a newly added proxy with no earnings history can go before an old idle one. Keep `shadow` until you have compared its log with your own trims. |
| `smart_dialer` | `on`, `off` | `off` | `urnet-tools smart-dialer [status\|on\|off]` | Transport choice from measured connect cost. With it on, weights come from success ratio and error streak, scaled by cost relative to the fastest transport that works here, and serial attempts try measured-faster transports first. It never removes a transport, a blocked transport still loses to a slow working one, and a client with one working transport is unaffected. There is no environment variable. With it off, scoring is exactly what it was. **Restart required:** the probe loop that measures connect costs is created per identity when it starts, so a change takes effect at the provider's next start, and `urnet-tools smart-dialer on` says so. |
| `h3` | `off`, `direct`, `on`, `auto`, `<N>`, `max` (`all` still works) | `direct`; `on` for a node with no proxy source configured (see below), or when `URNETWORK_H3` is on | `urnet-tools set h3 off\|direct\|on\|auto\|N\|all` | Which identities may use H3 (QUIC), H3 over DNS and the DNS pump when H1 is not enough. `direct` runs them as idle fallbacks on the direct identity. `on` also runs H3 beside H1. `N` adds up to N ranked proxies, `all` fills the memory-based ceiling and `auto` grows and sheds the set with memory pressure. `off` is H1 only. The mode, cost and metrics are described in [Transports beyond H1](#-transports-beyond-h1-and-the-order-they-are-tried). |
| `h3_datagram` | `on`, `off` | `on` (as upstream; `off` turns it off) | `urnet-tools set h3-datagram on\|off` | With it on, the H3 connection of the direct identity offers QUIC DATAGRAM (RFC 9221) when it dials. A server that accepts then sends its small frames to this provider as datagrams instead of on the reliable stream, so a lost packet no longer holds up the frames behind it. Everything this provider sends still goes on the stream unless `h3_datagram_send` is also on. A server that does not understand the offer echoes it back and the connection runs on the plain stream as before, which `[health]` shows as `h3_dg=0/N`. Changing it closes the live H3 connection and reconnects with the new setting, and that is not counted as a drop. It does nothing while `h3` is off. There is no environment variable. It defaults on, as upstream, and `urnet-tools set h3-datagram off` is the kill switch. Accepting changes how the server paces its sends to this provider, so enable it on one box first and watch `[health]` (`h3_dg=accepted/offered`, `dg_rx`, `dg_rx_drop`) and `/metrics` (`urnet_h3_datagram_*`). |
| `ip_version` | `dual`, `ipv4`, `ipv6`, `legacy` | `dual` | `urnet-tools set ip-version dual\|ipv4\|ipv6\|legacy` | Live, no restart. Which address families the **direct** identity connects to the platform on. `dual` (default): one connection pinned to IPv4 and one pinned to IPv6 (`connect-v4` / `connect-v6`) plus a family-agnostic fallback that dials only if neither connects, on hosts with a usable global IPv6 address. `ipv4`: only the IPv4 connection, never any IPv6, no fallback. `ipv6`: only the IPv6 connection, never any IPv4, no fallback, so a host without working IPv6 stays disconnected (whether the platform accepts an IPv6-only provider is unproven). `legacy`: the behavior before dual stack, one family-agnostic connection where the OS picks the family and no family is declared to the platform. Proxied identities are never affected. On a host that does not qualify for the group (no usable global IPv6, custom connect URL) the value is stored and applies when the group exists. See [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring#metrics-and-log-lines-for-dual-stack-platform-transports). |
| `h1_plus` | `on`, `off` | `on` | `urnet-tools set h1-plus on\|off` | Live. Whether each new H1 dial first tries the authenticated custom carrier upgrade (H1+) before a plain websocket. `off` makes new dials skip the upgrade; live connections keep their carrier until they reconnect. Clearing it restores `on`. A 429 or 5xx on the upgrade does not fall back to a plain websocket. Counters: `urnet_h1plus_enabled`, `urnet_h1plus_attempts_total`, `urnet_h1plus_accepted_total`, `urnet_h1plus_websocket_selected_total`. |
| `log_level` | `normal`, `quiet` | `normal` (`URNETWORK_LOG_LEVEL` changes the startup default) | `urnet-tools set log-level quiet\|normal` | Live, no restart. `quiet` hides the request, contract, pool and per-proxy traffic lines and writes a `[health][backend]` summary every 5 minutes. A `[health][backend]` warning when a proxy stops reaching the backend shows at both levels, coalesced to at most one warning and one recovery line every 5 minutes at `normal`. Errors and state changes stay. We do not recommend `quiet` while you are troubleshooting. It hides lines that can help find the problem. See the [log reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md). |
| `identity_self_heal` | `on`, `off` | `on` | `urnet-tools set identity-self-heal on\|off` | Live, no restart. Replaces the client identity of a slot when the platform confirms that the client is missing. `off` stops new replacement attempts. The environment variable `URNETWORK_IDENTITY_SELF_HEAL=0` also turns it off at start. See [Automatic client identity recovery](#automatic-client-identity-recovery). |
| `extender_camouflage` | `on`, `off` | `on` | `urnet-tools set extender-camouflage on\|off` | Runs the camouflage role on the extender's TCP carrier, with the splice off. A change replaces the running extender role. See [Extender](Extender). |
| `extender_seed_mirrors` | HTTPS URLs, comma separated, or `off` | none | `urnet-tools set extender-seed-mirrors <urls>\|off` | Live, no restart. HTTPS mirrors of the signed extender seed, each `url` or `url@ip[:port]`. At most 16 mirrors. If the platform does not answer, the provider can ask a mirror when no relay is usable, even with recovery off. With recovery on, three consecutive failed requests through known relays also qualify. The mirror sees your public address and request. A bundle counts only when it verifies. `off` clears the list. See [Extender](Extender). |
| `platform_auth` | `default`, `on`, `off` | `default` (`URNETWORK_PLATFORM_AUTH` changes the startup default) | `urnet-tools set platform-auth default\|on\|off` | Live, no restart. A post-quantum check of the platform's own servers, beside the normal certificate check. `default`: check, count and warn about a failure, never refuse. `on`: refuse a connection that fails the check. While the check fails, for example behind a server front that ends TLS itself, or with a clock that is wrong by more than 10 minutes, the provider cannot reach the platform. `off`: nothing is checked or asked. The checked hosts are the api and connect hosts under `bringyour.com` and `ur.network`, on the direct slot and on proxy slots. Custom urls are never checked. Turning `on` live closes the connections that did not pass the check and dials them again, and replaces the pooled API connections. A claim daemon reads the setting at start, so restart it. Other values apply to new connections only. While `on`, a redirect from a checked host to an unchecked one is refused. `urnet-tools sn status` and `proxy doctor` also refuse under `on`: they read the stored value, or `URNETWORK_PLATFORM_AUTH` from their own shell, and do not see a value set only in the provider service. With the check on, requests to the platform also carry a count of the check results. `urnet-tools unset platform-auth` returns to the startup default. |
| `tls_hello` | `chrome`, `go` (`on` and `off` also work: `on` is `chrome`, `off` is `go`) | `chrome` (`URNETWORK_TLS_HELLO` changes the startup default) | `urnet-tools set tls-hello chrome\|go` (or `URNETWORK_TLS_HELLO` in the unit) | Live, no restart, and no session is dropped. Which TLS ClientHello the normal and resilient dialers present on **new** connections. `chrome` (default): the current stable Chrome hello through uTLS, with Chrome's cipher suites, groups and extensions, per-connection grease and extension shuffling, and the X25519MLKEM768 post-quantum key share. Server name, certificate verification, application protocols and timeouts stay as the dial path sets them. The resilient dialers still fragment or reorder the larger hello. In fragment mode they split it across several TLS records. `go`: Go's own crypto/tls hello. Go's hello is kept when the Chrome hello cannot carry the configuration exactly. That happens with a client certificate, an ECH configuration, a restriction of cipher suites, groups or versions, or an h2 offer on a net/http older than Go 1.27. The hello is chosen when a connection is dialed, so open sessions keep their handshake and follow the setting the next time they dial. Clearing the key hands the decision back to `URNETWORK_TLS_HELLO`. So `set tls-hello go` is the kill switch on any box, and a clear returns the box to following its unit. The extender, VLESS, alt and DoH dialers keep their own hellos. Each change logs one `⚙️ [control] applied tls_hello=<v> (was <old>)` line. The `urnet_tls_hello_info{hello,chrome_version}` gauge reports it (see [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring)). |
| `dns_servers` | comma separated `https://` DoH urls and ip addresses, or `off` | `off` | `urnet-tools set dns-servers <list>\|off` | Live. Your own DNS servers. A DoH url (RFC 8484) is asked before the default DoH servers, which stay in use. An ip address is a plain DNS server on port 53 that replaces the built-in plain DNS servers (`9.9.9.10`, `1.1.1.1`, `1.0.0.1`, `185.222.222.222`, `45.11.45.11`) for the lookups DoH cannot answer. A DoH url verifies against public certificate authorities, and its host name is looked up with the host's resolver. These servers are not used by HTTP/3 over a SOCKS5 proxy or by the names the extender looks up for others, and they do not change the host's own resolver. Each server asked learns the names. With a `connection_region` set, plain addresses and DoH urls with a host name are ignored for the platform's names, and the log says so. Use a DoH url with an address, such as `https://<ip>/dns-query`. |
| `connection_region` | `cn`, `ir`, `kz`, `ru`, or `off` | `off` | `urnet-tools set connection-region <code>\|off` | Live. The country this machine connects from. Stored only on this machine and never sent. With a region, the provider looks up the platform's names (the network domains of the API and connect URLs, so the extender names too) over DNS over HTTPS only. China (AliDNS, DNSPod) and Russia (Yandex) DoH servers are asked before the default servers. Iran and Kazakhstan have no DoH server of their own, so they use the defaults. **There is no plain DNS fallback.** Without a usable address, the direct connection may stay offline. Turning the region off can expose names to your network. A SOCKS5 proxy can resolve a name itself. An unencrypted proxy connection may expose it on the way. Plain addresses in `dns_servers` are ignored for these names. **It does not hide the provider:** the local network still sees the platform's address, and the name in the TLS handshake unless ECH is used. Proxies keep their own path. A proxy that gets a platform name looks it up on its own network. The setting does not cover other names, such as STUN servers, update downloads, chain RPC servers and your own proxy addresses. `dns_backup off` does not remove the country's DoH servers. The DNS transport shows a platform name in its packets. A region on the base install of `--all-operators` also covers every operator that has none of its own. If the stored value cannot be read, the provider still starts, uses encrypted DNS only and logs it. Set the key again to end that. **Iran (`ir`):** In tests from Iran in December 2026, the built-in encrypted DNS servers did not answer. With this region set, the provider may not find URnetwork. Leave the region off unless you have an encrypted DNS server that works from Iran. To add one, use its IP address, for example: urnet-tools set dns-servers https://192.0.2.10/dns-query (put your server's address in place of 192.0.2.10; its certificate must cover that address). With the region off, the provider can fall back to plain DNS, which your network can read. |
| `connection_recovery` | `on` or `off` | `off` | `urnet-tools set connection-recovery on\|off` | Live. Permission to send sign-in and other API requests through an extender relay when the direct connection fails. Direct and relay attempts can overlap. **A relay learns this machine's public address and that it contacts the platform.** It cannot read or change the request, because TLS ends at the platform. The connection that carries traffic, the extender role and the proxies never use a relay, so earning still needs the direct connection. A region does not turn it on. `off` ends such requests at once. It helps only when a relay is known. One-shot commands such as `auth` do not use it. With `--all-operators`, set it for each operator, because the value of the base install does not reach them. |
| `dns_backup` | `on`, `off` | `on` | `urnet-tools set dns-backup on\|off` | Live. Ask the backup DoH servers when the default servers do not answer (AliDNS, DNSPod, Yandex, DNS4EU and AdGuard; all but DNSPod also over IPv6). Default: `on`. `off` turns them off without a restart. Each server asked learns the names. If the saved setting cannot be read, `urnet-tools` warns and uses `on`. |
| `proxy_target_family` | `v4`, `proxy` | `v4` | `urnet-tools set proxy-target-family v4\|proxy` (or `URNETWORK_PROXY_TARGET_FAMILY` in the unit) | Live, no restart, and no session is dropped in either direction. Which resolver picks the address family of a proxied identity's destination. `v4` (default): the provider resolves the target itself with an A-only query and hands the SOCKS5 proxy an IPv4 literal. Every proxied dial is then IPv4, whatever the destination's AAAA records say. This is how every release before this key worked. `proxy`: the hostname goes to the proxy unresolved, so the proxy's own A and AAAA answers decide the family. Know two consequences before a canary. First, the proxy's resolver becomes the authority, so a proxy with broken DNS now fails a dial that local IPv4 resolution used to save. Second, the provider can no longer name the address it reached. Per-target address health and its DNS cache are bypassed in this mode, and a stall after the proxy connected cannot be blamed on a target address. In either mode, a dial failure through a proxy is never counted as an address-family strike. Since rc2, a proxied TLS-handshake failure is not retried on another family either, because the family of the hop to the proxy says nothing about the destination. SOCKS5 does not report the family it used upstream. This key makes the proxy choose. It does not prove that a proxy carries IPv6. Run `urnet-tools proxy scan` to measure that. Clearing the key restores `v4`. Canary one box and watch unreachable and auth rates. |
| `proxy_ipv6_probe` | `on`, `off` | `on` (URNETWORK_PROXY_IPV6_PROBE changes the startup default) | `urnet-tools set proxy-ipv6-probe on\|off` (or `URNETWORK_PROXY_IPV6_PROBE` in the unit) | Live, no restart. Whether the background proxy sweep checks proxies for IPv6 capability alongside the UDP check. `off`: stops scheduling new IPv6 capability probes; existing cached results remain until invalidated. `on` (default): schedules IPv6 capability probes for online proxies when due. The effect shows in `[control]` logs and in the proxy IPv6 metrics. |
| `proxy_udp_ipv6` | `on`, `off` | `on` | `urnet-tools set proxy-udp-ipv6 on\|off` | Live, no restart. Whether the provider relays client UDP to IPv6 destinations through proxies measured to carry IPv6 for both TCP and UDP with matching exit addresses. `off` refuses every IPv6 destination at once. `on` (default) relays through measured proxies only, and only while the measurement is a fresh yes. `off` is a stored value, so it survives a restart and the key must be set back to `on`. Shows in `[control]` logs and in `urnet-tools status` and `urnet-tools top`. |
| `proxy_dualstack` | `on`, `off` | `on` | `urnet-tools set proxy-dualstack on\|off` | Live, no restart. Emergency switch for the extra IPv6 platform connection of proxies measured to carry IPv6. `off` stops every extra connection and keeps them off. `on` (default) lets a qualifying proxy connect the platform over IPv6 through the same proxy. `off` is a stored value, so it survives a restart and the key must be set back to `on`. Shows in `[control]` logs and in the `urnet_proxy_ipv6_transports` metric. |
| `h3_datagram_send` | `on`, `off` | `on` (as upstream; `off` turns it off) | `urnet-tools set h3-datagram-send on\|off` | Lets this provider also SEND small frames as datagrams on an H3 connection where the server accepted DATAGRAM (`h3_datagram`); larger frames and everything else stay on the stream. It is read per message, so it takes effect at once with no reconnect. Datagrams are only used while H1 is up, because H1 is the authoritative path and the transfer layer resends whatever a lossy lane drops. A blackhole guard watches for datagrams going out and none coming back while the stream is alive, and when it fires the stream carries everything for the rest of that connection and `dg_blackhole` counts it. Stream-lane frames go through a queue bounded by count and by retained bytes. There is no environment variable. It defaults on, as upstream, and `urnet-tools set h3-datagram-send off` is the kill switch. Watch `[health]` (`dg_tx`, `dg_tx_stream`, `dg_tx_err`, `dg_blackhole`) and `/metrics` (`urnet_h3_datagram_tx_*`, `urnet_h3_datagram_blackholes_total`). |
| `p2p_source_binding` | `off`, `count`, `drop` | `drop` | `urnet-tools set p2p-source-binding off\|count\|drop` | Live, no restart. What to do with a frame that arrives on a peer-to-peer lane bound to one peer while it names a different source. `drop` (default) discards the frame before decode and counts it, as upstream does. Production streams are direct, so the bound peer is the stream's other end and legitimate traffic always names it. Without `drop`, a peer on a lane can make this node hold a receive sequence for every other source it names. `count` delivers the frame and counts it, for a node that must accept multihop streams. `off` counts nothing and delivers everything. `drop` breaks a multihop stream that ends at this node over a P2P leg, because the endpoint's lane is bound to the adjacent hop while every frame names the stream's origin. This is a known limit. Multihop over P2P needs upstream origin authentication before it can run under `drop`, and the platform builds no multihop streams today. Relaying is not affected, because a transit hop forwards on a separate path that this rule never sees. The count records one outcome per frame. `decoded` is an accepted frame. `rejected` is a frame that failed to parse or decrypt, was discarded by the receive buffer (such as an older sequence), or was thrown away because this client requires encryption for that source. `dropped` is a frame that a policy discarded. Frames for another destination record no outcome. Under `count`, zero `decoded` over an observation period means only that no mismatched frame ending at this node was counted as decoded in that time. It does not prove that no multihop stream ended here, because such a frame can also count as `rejected`. Under `drop`, a steady rise in `dropped` means that a peer is naming other sources, or that multihop streams have started to arrive. The kill switch `p2p-forged-source-drop off` does not change this rule. With `drop` set, a frame whose named source is not the bound peer is still dropped. To restore delivery on a bound lane, use `p2p-source-binding off` or `count`. There is no environment variable. |
| `p2p_forged_source_drop` | `on`, `off` | `on` | `urnet-tools set p2p-forged-source-drop on\|off` | Live, no restart. Whether a frame on a direct peer-to-peer lane that names the platform id or this client's own id is dropped before decode. A relayed frame can never legitimately name either, so this is on by default and `off` is the kill switch. Drops are counted per kind in `urnet_p2p_forged_source_drops_total{kind="platform"\|"self"}`. It applies to direct peer-to-peer lanes only and does not affect the bound lane rule above. There is no environment variable. |
| `send_window_growth` | `on`, `off` | `off` | `urnet-tools set send-window-growth on\|off` | Live, no restart. Beta. Lets a send sequence keep more than its configured window outstanding on a long fast path: twice the delivered rate times the minimum round trip, never more than the peer advertises. All sequences share 32 MiB of growth, one sequence takes at most 8 MiB. It never grows a window under 4 MiB, on a host under 3000 MiB, or while a memory target below 64 MiB is set. There is no pacing |
| `send_window_peer_limit` | `on`, `off` | `on` | `urnet-tools set send-window-peer-limit on\|off` | Live, no restart. Whether a send sequence stays within the receive window its peer advertises after the peer reports holding data out of order. The limit holds for up to 30 seconds after the peer last reported holding something, and is never less than one byte. `off` lets the sequence use its configured window (plus any grown window) whatever the peer advertises. There is no environment variable. |
| `metrics_proxy_series` | `all`, `0` to integer | `200` | `urnet-tools set metrics-proxy-series <count\|all>` | Live, applies at the next `/metrics` scrape. Selects the top recent earners for per-proxy Prometheus series. Proxies selected earlier can keep theirs, so more than this number can have series (`0` exports none, `all` exports every proxy). Totals still count every proxy. See [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring#per-proxy-series-limit). |
| `metrics_cache_seconds` | `0` to `3600` | `15` | `urnet-tools set metrics-cache-seconds <0-3600>` | Live, applies at the next `/metrics` scrape. Reuses a rendered `/metrics` response for this many seconds (`0` turns the cache off). See [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring#per-proxy-series-limit). |

> [!NOTE]
> The smart dialer is off by default in this release. The plan is to turn it on by default in a later release once it has had more testing, so enabling it on a few nodes now is what gets it there.

> [!NOTE]
> The Chrome TLS ClientHello is the default: a box that never sets `tls_hello` presents it. A box goes back to Go's hello without a restart: `urnet-tools set tls-hello go` persists a value that beats `URNETWORK_TLS_HELLO=chrome`. Because `go` and `off` are real values for this key, as `off` is for `h3`, `baseline`, `oom_cap` and `mem_shed`, `off` cannot mean "not set". Use `urnet-tools unset tls-hello` for that: it drops the key so the box follows its unit's variable and the code default again, live when the provider runs and queued when it does not.

Read every capacity decision with `urnet-tools autopilot log [limit]`. The log lines these settings produce are described in the [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md) and the [smart dialer section](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md#-smart-dialer-and-give-up-lines).

**Confirming a change landed.** The provider logs every accepted and rejected
change, which is the authoritative signal rather than the CLI's exit code:

```text
⚙️ [control] set proxy-url-refresh=5m (was unset)
⚙️ [control] applied 2 queued override(s) from pending_overrides.claimed.00000000000000000001.4f1c0a9e7d2b4c6f8a0e2d4b6c8a0e2d: profile=v8, cleared gogc
❌ [control] set gogc=abc rejected: ...
```

`profile` and `ramlogs` still require the restart that `urnet-tools` performs
for you: buffer and worker sizing is baked into objects allocated once at
startup, and ramlogs is a live stdout redirect. The value is set through the
socket either way, so `urnet-tools set` and `status` stay the single source of
truth.

> [!TIP]
> `urnet-tools status` reports whether the socket is actually bound. A running
> PID with no reachable socket can mean that the provider is still starting,
> that another process holds the socket, that the socket stopped answering, or
> that the bind failed. While another process holds the socket, the provider
> tries again every second. It checks a bound socket every 30 seconds and binds
> it again if it does not answer. A first bind that fails for any other reason is
> not retried. The provider log names the cause (see the control socket bind lines in
> [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Log-Message-Reference)).

## 🪜 Transports beyond H1, and the order they are tried

Beyond the H1 transport, a node can reach the platform over **H3 (QUIC)**, then **H3 over DNS**, then the **DNS pump**. They are tried in that order, and each is only attempted while the one before it is not working:

```
H1  ->  H3  ->  H3 over DNS  ->  DNS pump
```

Plain H3 needs QUIC over UDP. H3 over DNS and the DNS pump carry QUIC datagrams in DNS messages. The fallback carriers wait behind a healthy H1 connection and drain after H1 recovers. With `urnet-tools set h3 on`, the direct identity runs plain H3 beside H1.

Which identities may use them is the `h3` control key, and it is the only setting that changes this:

```
urnet-tools set h3 off         H1 only
urnet-tools set h3 direct      the direct identity runs them as fallbacks (the default)
urnet-tools set h3 on          as direct, plus H3 running beside H1 rather than only as a fallback
urnet-tools set h3 auto        as direct, plus a memory-sized number of proxies (0 to 64)
urnet-tools set h3 N           as direct, plus up to N ranked proxies within the ceiling
urnet-tools set h3 max         as direct, plus ranked proxies up to the memory-based ceiling
```

The three proxy modes use the same memory ceiling and ranking. They give the direct identity the `direct` policy. See [H3 Auto](https://github.com/full-bars/urnetwork-3.23-fix/wiki/H3-Auto).

**Details by mode**

- `off` means H1 only. It beats `URNETWORK_H3`.
- `direct` runs H3, H3 over DNS and the DNS pump as automatic fallbacks on the direct identity. They are tried in that order and only while nothing better is connected. While H1 works they are idle and cost no socket.
- `on` is `direct`, plus H3 running beside H1 on the direct identity. This is what `on` always meant.
- `<N>` is `direct`, plus up to N proxies within the memory ceiling. Graded proxies come before ungraded ones, then the order is grade score and then decayed earnings. The set is sticky, so grade drift does not reconnect a working identity.
- `all` is `direct`, plus as many ranked proxies as the memory ceiling allows.
- `auto` is `direct`, plus a number of proxies chosen from memory pressure, from none up to 64. Capacity comes from the effective memory limit, which is cgroup aware. It allows one proxy per 64 MiB and none below a 2 GiB limit. The set widens by 4 proxies per 30 s pressure sample while memory is calm, holds in a hysteresis band, and sheds to 16 or to direct-only as memory pressure rises. It never turns on the beside-H1 auxiliary.

**Proxy requirements.** A selected proxy needs a SOCKS5 UDP relay with verdict `ok`. This verifies that its UDP and TCP exits match. Carrier names resolve by HTTPS over SOCKS CONNECT through the same proxy. The resolver dials preset IP addresses for its DoH servers. An IP-literal carrier needs no DNS query. The host may resolve the proxy address itself when configured as a hostname. Use an IP literal for the proxy address to avoid that lookup.

**Memory cost.** The effective memory limit allows one proxy slot per 64 MiB, up to 64. Limits below 2 GiB give zero proxy slots. Each admitted H3 transport claims a base budget with a 3 MiB floor when a memory target is set. DNS translation adds a 144 KiB reservation. Proxy H3 uses the slot's primary transport. The optional IPv6-pinned companion uses H1 only. Candidate races can need additional memory. The budget describes admission. Actual RSS depends on the active carrier and traffic. The DoH cache is created on the first name lookup and closes with the transport.

**When a change takes effect.** A revoked UDP verdict, pressure shed, `h3 direct` or `h3 off` closes the affected proxy H3 endpoints immediately. A newly selected proxy that needs a wider transport set relaunches when it has no clients. Relaunches are spaced by 300 ms and busy proxies are retried every minute. The key is saved and applied at startup. Clearing it returns to `URNETWORK_H3` and the startup default.

**Where it shows.** `[health]` shows `h3_up`, `h3_tx_share`, `h3_drops` and `h3_conn_fail`. They appear once H3 has been attempted. The `[proxy][udp]` lines show one line per proxy per change of answer. `/metrics` has `urnet_transport_frames_total{mode,dir}`, `urnet_transport_payload_bytes_total{mode,dir}`, `urnet_h3_up`, `urnet_h3_connect_attempts_total`, `urnet_h3_connects_total`, `urnet_h3_connect_failures_total` and `urnet_h3_drops_total`. `urnet_h3_proxy_refusals_total{reason}` counts `not_ok`, `no_factory` and `resolver_failed`. The `[h3]` mode log gives the selected and ready proxy counts. Socket bytes of a relayed proxy count into that identity's total traffic.

---

## 🎛️ Profile Selection

| Profile | Docker Value | Best For | RAM |
| :--- | :--- | :--- | :--- |
| Auto | `URNETWORK_PROFILE=auto` | Recommended zero-config mode (auto-selects Low/Balanced/Perf/Extreme by RAM) | Any |
| Turbo V8 | `TURBO=v8` or `URNETWORK_PROFILE=turbo-v8` | Maximum throughput, dedicated servers | 16 GiB+ |
| Turbo V4 | `TURBO=v4` or `URNETWORK_PROFILE=turbo-v4` | High throughput, well-provisioned VPS | 4-16 GiB |
| Default | unset | General use | 2-4 GiB |
| Eco | `URNETWORK_PROFILE=eco` | RAM-constrained, full throughput | 1-2 GiB |
| Lowmem | `URNETWORK_PROFILE=lowmem` | Minimum RAM, reduced throughput | < 1 GiB |

See [High-Volume Performance Tuning](https://github.com/full-bars/urnetwork-3.23-fix/wiki/High-Volume-Performance-Tuning) for the detailed profile behavior and parameter tables.

## 🔎 Proxy capability scan

`urnet-tools proxy scan` refreshes UDP relay and IPv6 capability for every online proxy on one provider. It also checks the box's own native egress. Press `S` in `urnet-tools top`, or use the Capability scan row in the `m` menu, to start the same command on the selected provider.

The scan forces due checks without changing stored result times. It uses its own sixteen socket slots, so the normal sweep and its limits stay as they are. If the box is under pressure, the scan pauses for up to ten minutes before it stops with a deferred note. The deadline starts from the pool size and observed check speed, and never exceeds six hours.

A partial scan keeps its start stamp in `~/.urnetwork/proxy_udp_state.json`. Each enabled stage is recorded for an identity as it completes, so the next `proxy scan` measures only the stages that are still missing. A completed scan clears the stamp, so the next command starts a fresh pass.

Results write to the same state file the background sweep uses. Status and top show scan progress and the direct UDP and IPv6 result. The direct result is display only and never affects routing, grade, trim or admission. The scan does not run the API reachability probe or the destination table probe. The `udp_probe` and `proxy_ipv6_probe` switches gate their own halves of the scan, and a restart cancels a running scan.

## 🩺 Viewing proxy health

You can view the full list of dead and degraded proxies, as well as a live event log of proxy state transitions:

*   **Host**: Run `urnet-tools proxy health`.
*   **Docker**: See [Docker Deployment](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Docker-Deployment) for the `proxy-health` command.

> [!NOTE]
> The proxy health files are stored in `URNETWORK_PROXY_HEALTH_DIR` (defaults to `<home>/.urnetwork` or `/root/.urnetwork` in Docker). Heartbeat intervals are tied to `URNETWORK_HEALTH_INTERVAL` (defaults to 5m).

> [!NOTE]
> The status server (served on the provider's `--port`) sets `ReadHeaderTimeout: 10s` and `IdleTimeout: 120s` to prevent dribbled-header (Slowloris-style) clients from holding connections open indefinitely; `WriteTimeout` is deliberately unset so live streams are not killed.

## 🩹 Pressure system (self-heal)

`URNETWORK_SELF_HEAL=1` (or `urnet-tools self-heal on` at runtime) turns on a resource-pressure monitor that scales several actuators proportionally instead of gating them on/off. It's off by default.

**Sensors** (sampled every 30s, worst-of-N combined, then smoothed with an asymmetric EWMA that reacts fast and relaxes slowly):
- `/proc/pressure/memory` and `/proc/pressure/cpu` (PSI `some avg60`), where available
- `MemAvailable / MemTotal` from `/proc/meminfo`
- `loadavg1` per core (fallback where PSI is unavailable)
- Self-signals: goroutine count and heap fraction of the configured `max-memory` soft limit

These combine into a single smoothed pressure score in `[0, 1]`. A self-inflicted blowout (heap ≥90% of the soft limit, or ≥25,000 goroutines) pins the score to `1.0` immediately, bypassing smoothing.

**Actuators**, all driven off that one score:
- URL-fetch pacing stretches from 1× to 8× the configured interval as pressure rises (replaces the old binary skip-at-threshold gate)
- Proxy probe concurrency scales down toward a floor of 1 worker
- The dead-proxy cleanup job and the reaper's stale re-probe window both run *more* often under pressure (6h → 1h and 3h → 1h respectively). Cleanup and the reaper shed load, so pressure is when they should run harder
- An AIMD pool controller adjusts a persisted `TargetPoolSize` (stored in `proxy_url.json`) every 5 minutes: +25 proxies when calm, ×0.7 after two consecutive high-pressure samples (floor 50, capped by `PROXY_URL_MAX`). Shrinks evict the worst URL-sourced proxies first (dead, then degraded tiers, then healthy ones by ascending persisted earnings, then ascending lifetime traffic) with a 1h re-admission backoff. This learned target only caps admission while self-heal is enabled.

### systemd watchdog (stalled provider)

Everything above runs inside the provider. When the process is alive but too starved to run its own loops (a heap far over its limit on a small box leaves the garbage collector using most of the CPU), nothing in-process can rescue it, and systemd sees a running unit. The provider can hand that judgement to systemd: it sends `WATCHDOG=1` only while its pressure monitor keeps ticking, and systemd restarts a unit that goes quiet. It is off until the unit sets `WatchdogSec=`, which needs the notify unit that `urnet-tools update` migrates to (`Type=notify`, `NotifyAccess=all`). A drop-in is enough:

```ini
# ~/.config/systemd/user/urnetwork.service.d/watchdog.conf  (system units: /etc/systemd/system/urnetwork.service.d/)
[Service]
WatchdogSec=1200
```

Then reload and restart. For a user unit, run `systemctl --user daemon-reload && systemctl --user restart urnetwork.service`. For a system unit, run `sudo systemctl daemon-reload && sudo systemctl restart urnetwork.service`.

The provider withholds the ping after 10 minutes without a tick, so systemd restarts a stalled provider between 10 and 30 minutes after the stall starts. The feed starts as soon as the provider reports ready. Until the pressure monitor has ticked once (it starts after the proxy list is loaded), startup gets a 30 minute grace, so a big list is not mistaken for a stall. This is slow on purpose, because a long garbage collection pause or a briefly loaded box must never cost a restart.

Before systemd acts, the provider records a lean start cap, exactly as a thrash restart does. The cap is about 60% of the proxies that were running, counted in the same ring of 3 per 24 hours. The next start then does not walk back into the same spiral. A cap already in force is kept and not cut again, so repeated stalls cannot compound down to one proxy. The same ring and backoff as a thrash restart apply. Once the day's restarts are spent, or inside the re-arm wait after one, the provider keeps feeding the watchdog and logs that the budget is spent. A recurring stall therefore cannot restart the node for ever. If the stall resolves itself before systemd acts, the lean start cap it wrote is taken back out, together with the restart ring entry.

The switch is the self-heal switch, like everything else here. With self-heal off, the provider keeps feeding the watchdog and only logs that it would have withheld the ping, because off means off for automatic restarts.

Keep `WatchdogSec` well above how long the provider takes to come up. The 20 minutes above does that. The unit also needs `NotifyAccess=main` or `all`, which the notify unit has. The provider says so in `events.log` if `WatchdogSec=` is set without it. Do not set `WatchdogSec=` on a unit whose binary predates this change. That binary never pings, and systemd would restart it every interval.

Where there is no watchdog to starve, the same detection runs with a different action. OpenRC's `supervise-daemon` and a container's start script both restart the provider on exit 75, but neither has an sd_notify watchdog. So after 10 minutes without a tick, the provider exits with status 75 itself and its supervisor restarts it. It leaves the same lean start cap and counts against the same ring of 3 per 24 hours. The switch, the 30 minute startup grace and the resolution handling are the same as on the systemd path. With self-heal off, it logs what it would have done and keeps running. In a container the exit is refused when the state directory that holds `thrash_cap.json` is not writable. A mounted volume that does not survive the restart would reset the throttle on every restart.

### Incident capture (evidence before a stall)

A provider heading into a memory spiral stops answering within minutes: pprof times out, the log ring floods, the status files freeze, and by the time anyone looks the evidence of what piled up is gone. So the provider watches two cheap numbers every 10 seconds, its goroutine count and its heap against the soft limit, and when either shows the build-up it writes profiles to disk while it can still run:

| Trigger | When |
|---|---|
| `goroutine-growth` | at least 20,000 goroutines and 1.5 times the lowest count of the last 30 minutes (needs 10 minutes of history, and is not judged during the first 45 minutes after a start, while the proxies are still authenticating and the count climbs on its own) |
| `heap-near-limit` | heap at 90% of its soft limit |
| `heap-over-limit` | heap at 120% of its soft limit (heap profile and numbers only: the goroutine profile allocates a record per goroutine and is left out once the heap is past its limit) |

Each capture is a directory under `~/.urnetwork/incidents/<UTC time>-<trigger>/` with `summary.txt` (the 15 biggest goroutine stacks and how many goroutines share each, which is usually the whole answer to "what piled up"), `goroutines.txt` (the full grouped profile), `heap.pb.gz` (open it with `go tool pprof`) and `meta.txt`. A trigger repeats at most once per 30 minutes, captures are at least a minute apart, there are at most 6 a day, and the newest 8 directories are kept. It writes to disk only, never to the ramlog, and the profiles briefly pause the program while they are read (the heap profile and the numbers are cheap; the goroutine profile costs more the more goroutines there are). `URNETWORK_INCIDENT_CAPTURE=0` turns it off. The line `[incident] <trigger>: ...` in `~/.urnetwork/events.log` says when one was taken.

### Swap-thrash watchdog

Memory pressure alone does not mean the box is thrashing. The watchdog watches for the signs that it is: PSI memory `full` (tasks stalled on memory), swap activity (`pswpout`/`pswpin` rates), page refaults, and direct reclaim. It keeps one state, `calm -> under-pressure -> thrashing -> critical`, and acts in steps:

- **Freeze growth** first: no new pool admissions while the condition holds. Nothing is lost yet.
- If the condition persists, the watchdog **restarts the provider** in a supervised way: the process exits with status 75 and the service manager restarts it. This is the only automatic restart the watchdog performs. It is capped at 3 restarts per 24 hours with a growing backoff (30m, then 2h, and a third step is reserved in case the daily ceiling ever rises), skipped while a hot-swap is draining, and it refuses to act when the swap belongs to another process on the box.
- A restart leaves a **thrash cap** (`~/.urnetwork/thrash_cap.json`): the next start begins with a smaller pool so it fits in RAM — about 60% of what was running before the restart, at least one proxy — and the cap expires 24 hours after the last restart. Nothing running before the restart sets no new cap (there is nothing to protect).

The supervised restart needs a service unit that restarts on exit status 75. The shipped units use `Restart=on-failure`, which covers it. If you override the unit with a drop-in, use `Restart=on-failure` or `Restart=always`, keep 75 (or its name `TEMPFAIL`) out of `RestartPreventExitStatus`, and do not mark 75 a success in `SuccessExitStatus`. Under `Restart=on-failure`, systemd would then treat the watchdog exit as a clean stop. The installer warns when a drop-in weakens any of this.

**In a container** the watchdog counts the container as a supervisor, the same as systemd and OpenRC, with no extra switch beyond self-heal. A container is recognised by `/.dockerenv`, or by `URNETWORK_CONTAINER=1` on runtimes without that file (Podman, Kubernetes). Use a restart policy that restarts on exit (`restart: unless-stopped` or `always`, or the shipped start scripts, which restart on exit 75 after 5 seconds). Before exiting, the watchdog proves that `~/.urnetwork` can be written and read back within a short timeout. If it cannot, it logs a `persist-failed` alert and does not restart, because a self-exit without its throttle record could loop. Keep `~/.urnetwork` on a persistent volume so the 3 restarts per 24 hours ceiling survives the restart.

**A heap running away.** PSI can still read calm in the minutes before a spiral: the runtime pins a core on garbage collection, part of the heap swaps out, and soon the process is too starved to run any responder. So a heap at least 1.4 times its soft limit on a box with little free RAM (under a tenth of the box, never under 256 MiB) counts as severe on its own clock, 90 seconds, whatever PSI says. It needs both readings; a box that cannot say how much RAM is free is never judged on the heap alone.

All of this rides the existing self-heal switch (`URNETWORK_SELF_HEAL=1` or `urnet-tools self-heal on`). Off means off for actions: with self-heal off, the watchdog still senses and logs, so you can watch it work, but it never restarts anything.

Where to look:
- `urnet-tools status`'s live block prints the current reading as one sentence (the `summary` field the provider persists to `~/.urnetwork/pressure_status`).
- `~/.urnetwork/thrash_status` carries the machine-readable state for tooling.
- Log lines start with `[proxy][thrash]`.

### Proxy audit

The paid and file proxies you supply are graded A to F by a probe from this box. With proxy audit **on**, the audit engine uses that grade to rest proxies that are proven junk, so their slots are not wasted. With proxy audit **off** it only watches and logs what it would have done, so you can see its judgement before you let it act. It also stays in observe mode when hot restart is off, because every relaunch would then mint a new client identity.

A proxy is **parked** (stopped, and not relaunched until its backoff ends) only when all of these hold:

- Its last two grades, from separate probe passes taken after the provider started, both scored 0.4 or lower. Tier F is anything under 0.6, but only 0.4 or lower counts as proven junk, and any grade above 0.4 in between resets the count.
- It is running, has no active clients, and has not earned recently. **Idle alone never parks a proxy.** A well-graded idle proxy is simply not being assigned traffic and is left alone; idle and earnings can only protect a proxy, never condemn it.
- The pass can be trusted: at least half of your proxies could be graded from this box, and there was no sudden mass failure (more than 40% of fresh grades bad at once, or twice the recent norm), which points at the box or its network rather than at the proxies.

Limits: at most 3 parks per 5-minute pass, at most 15% of your paid set per 24 hours (rounded up, so always at least 1), and proxy audit never parks a box down to fewer than `max(10, half)` running paid proxies. **A box with 10 or fewer running paid proxies therefore never parks anything.**

Backoff grows each time the same proxy is parked again: 6h, 12h, 24h, 48h, then 7 days, each varied by up to 25% so a batch does not return at once. A parked proxy returns early when it regrades to 0.6 or better after at least an hour. Turning proxy audit off returns everything it parked: it is released within one 5-minute pass, and the proxy is relaunched by the next reload, within about an hour (a reload is forced hourly). A regrade-based restore has the same lag. Parks are held in memory, so a provider restart returns them all and the evidence starts again.

A parked proxy is marked `parked` in `proxy.state`. It stays in your proxy file. Dead-proxy cleanup and `proxy remove-dead` never collect it in any category (dead, inactive, degraded or auth-failing, including the auth-failure check that `--degraded` turns on by default).

`urnet-tools proxy audit status` shows whether audit is observing or acting (and, when observing, whether proxy audit or hot restart is the switch that is off), what is parked and for how long, and why a pass parked nothing. On Linux, `urnet-tools status` shows the count in the unit's status line (`3 parked by proxy audit`); parked proxies do not make it read `partial`.

Proxy audit **pauses** when your paid proxy list cannot be read or is empty, since that list is what proves a proxy is yours to park. That is usually one skipped 5-minute pass while the file is being edited, but a missing or unreadable file keeps it paused until fixed. It logs `[proxy][audit] paused` and `resumed`, shows `proxy audit: PAUSED` in `proxy audit status`, and adds `proxy audit paused` to the unit's status line. Turning proxy audit off still releases parks while paused. The same is exported as `urnet_proxy_audit_*` gauges (see [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring)). Log lines start with `[proxy][audit]`.

Toggle or inspect at runtime:
```sh
urnet-tools proxy audit on
urnet-tools proxy audit off
urnet-tools proxy audit status
urnet-tools proxy audit release <addr>
urnet-tools proxy audit release --all
```

> [!NOTE]
> The ramp anchors (PSI 10%/60%, MemAvailable 25%/5%, load 1.0/3.0 per core, etc.) are properties of what each metric means — e.g. "a box stalled on memory 60% of the time is exhausted" holds regardless of core count or RAM size. They are not per-server capacity tuning knobs.

## Apps' speed test

The URnetwork apps run a speed test through your provider. This is on by default.

- The provider answers the test addresses, 198.18.0.0/15 and 2001:2::/48 over TCP, from memory. It never dials them.
- `HEAD /ping` gets headers and no body. `GET /download/0` gets no body. A chunked upload gets its answer at the last chunk, with the decoded size.
- The bytes of this test are made in memory. They do not count in the proxy bandwidth totals.
- If your host holds a test address under its own provider-local rule, that flow is dropped.

## Backend outage protection

When the URnetwork backend is up but slow (the API answers, the auth step times out or answers `HTTP 200` instead of upgrading), every proxy used to retry the platform transport on its own. With thousands of proxies that is a flood of control traffic with nothing billable behind it. The governor watches every connect attempt and, in `enforce` mode, keeps that flood bounded.

What it does while the backend is failing:

- **Shared attempt budget.** Platform connects are admitted under one rate: 200/s when healthy (effectively open), cut 4x every 5 s to a floor of 2/s while recent attempts mostly fail, then doubled back to open as attempts connect. Waiting proxies hold no socket and are shown as connecting, not dead. The direct path never waits and proxies that are already connected are never touched.
- **Best proxies first.** While the budget is throttled, two of every three released slots go to the proxy with the best record (earnings history, with file-listed and operator-configured proxies ahead of URL-scraped ones) and every third goes to a random waiter.
- **One dial round.** A failed platform dial gives up after one pass over the dialers instead of retrying them until the 15 s deadline.
- **Byte breaker.** If failed attempts burn more than 256 KiB/s (the rate that would be about 22 GB/day) and most attempts in the window are failing, the budget is cut whatever the verdict says. It cuts the connect rate; it does not cap the bytes.
- **Flap guard.** A session that dies in under 60 s makes that proxy wait (5 s doubling to 60 s, jittered) before it reconnects.
- **Saved identities.** The provider checks a refused login with the platform. It no longer evicts a login after five failures. The old `URNETWORK_EVICT_REVOKED_IDENTITIES` switch has no effect. The degraded-proxy reaper still waits during an outage and for 30 minutes after.
- **Speed tests are echoed in full, and counted.** The platform speed-tests every new transport (512 KiB, twice, echoed straight back; the score feeds provider ranking), so each connect costs about 2 MiB each way on the proxy. The `urnet_speedtest_*` metrics show the cost. Do not try to ration it: a test that never comes back is retried by the server, and a provider that dropped its echoes got ten times the tests. The connect budget bounds the cost by bounding connects.
- **Automatic proxy removal waits for the backend.** While the backend is degraded, none of the automatic removal paths act: the URL proxy reaper does not demote or blacklist a proxy on a failed API probe (every proxy fails that stage in an outage), authentication failures do not count toward a give-up eviction, and the URL cleanup pass removes nothing. A proxy that is still connecting or parked waiting its turn under the budget is never judged by a probe. A `[proxy][outage]` line says when a pass held off.
- **What counts as the backend failing.** Only attempts that reached the platform count: a timeout after it answered, a rejected upgrade, and a connect whose session died within 60 s. A proxy's early death counts as hard evidence only if that proxy has held a stable session earlier in the same run, so a poor proxy list cannot read as an outage. A SOCKS handshake failure is always the proxy's. An explicit 401/403 or a client-limit close is the platform enforcing a rule (class `refused`) and carries no weight. The judgement is relative to what is normal for the host: its usual share of good attempts is learned from healthy windows (kept in `~/.urnetwork/govern_baseline` across restarts), and a window is degraded when it falls below 40% of that and below 20%, never under 8%. The budget reopens at the host's own normal rather than a fixed 50%.
- **A start is never throttled.** For the first 90 seconds of the process (a cold start, a hot swap or a restart) the verdict is not trusted and the budget does not cut: thousands of proxies dial at once and most attempts fail on the host's own congestion for a while, which is not the backend failing. A restart that finds a fresh outage marker is not affected: it starts throttled on purpose. The `[govern]` line says `startup_grace=yes` while it applies.
- **H3.** The H3 loop has the same flap guard as H1, and a sole H3 transport's connects feed the same governor. H3 is UDP. A direct identity uses the host socket. A proxied identity relays H3 through the SOCKS5 UDP relay of its proxy, and it never falls back to a host socket. The attempt budget exempts H3 as direct.
- **Memory pressure.** If the host has under 7% of its memory available, or the Go heap is within 8% of its soft limit, the budget sheds reconnects whatever the backend verdict says and does not reopen until the pressure is gone.
- **Restart during an outage.** A throttled budget keeps a marker file at `~/.urnetwork/govern_outage`. A restart that finds one under 10 minutes old starts at the floor and ramps on evidence; a healthy restart or hot swap pays nothing.

What to look at:

- `[govern]` lines (also in the important log) every minute while degraded and every 5 minutes as a heartbeat: attempts per second, connected, `died_young`, the failure classes, dials and KB per attempt, `would_hold`, and the mode, budget rate and number of proxies waiting.
- `[health][govern]` in the heartbeat and the `urnet_govern_*` metrics (`mode`, `degraded`, `budget_rate`, `waiting`, `attempts`, `died_young`, `flap_backoffs_total`).

The protection is on by default and needs no setup. As an emergency override only, `URNETWORK_GOVERN=shadow` keeps the logs and metrics but never delays a connect, and `URNETWORK_GOVERN=off` disables it; both need a restart.

## Per-peer session and receive limits

The provider bounds per-peer handshake buffers, live per-peer encryption sessions, and live ordinary receive sequences automatically. None of these values (`MaxSessionCount`, `MaxPeerSequenceCount`, or the 512 KiB handshake inbox bound) are exposed through `urnet-tools` or environment variables; the values are automatic.

- **Handshake inbox bound:** each peer handshake inbox is bounded at 512 KiB in every encryption mode.
- **Automatic slot limit:** `MaxSessionCount` (live per-peer sessions) and `MaxPeerSequenceCount` (live ordinary receive sequences) default to 1 slot per MiB of RAM, clamped to a floor of 4096 and a ceiling of 32768. Inside a Docker or cgroup container, RAM comes from the cgroup limit (v2 then v1); on other platforms it comes from the host total. If neither the cgroup limit nor the host total can be read, the 4096 floor applies. When `SetMemoryBudget` is `32 MiB` or lower (low-memory tier), `MaxSessionCount` scales down to 32, `MaxPeerSequenceCount` to 40, `MaxStreamSequenceCount` to 16 (from 1024), and `DmcaSecurityPolicySettings.MaxFlows` to 4096 (from 65536). Between 32 and 64 MiB they scale linearly between those low-tier values and the RAM-scaled defaults; defaults at 64 MiB and above are unchanged.
- **Encryption modes:** `DefaultEncryptionSettings` sets `EncryptionModeOff` by default, so `MaxSessionCount` applies only when the session layer is on (the provider enables `EncryptionModeOpportunistic`). At the session cap, the provider retires the least recently active idle, unreferenced, non-establishing session so a new peer can connect; new peers are refused in Opportunistic and Required mode with no plaintext fallback only if no idle session can be retired. `MaxPeerSequenceCount` and the 512 KiB handshake bound apply in every mode.
- **Exclusions and accounting:** control sources never count toward the limits and bypass them. A live peer that retries or replaces its own sequence is not refused at the limit, up to twice the limit while retiring workers exit. A retiring worker counts until it exits, and refused peers release their queue budget.
- **Scope:** The limits apply to each client, because every client owns its own receive buffer and session manager. A process that runs several clients applies them to each client separately, so the memory rule bounds one client and not the whole process.
- **Memory cost:** a benchmark measured about 1.8 KB of heap per session and about 9 KB per receive sequence.

## Required post-quantum encryption mode

Window clients enable required post-quantum encryption when `PerformanceProfile.PostQuantumEncryption` is true or `EncryptionSettings.Mode` is `EncryptionModeRequired`. This is a consumer (app or SDK) setting. The provider binary always runs opportunistic encryption, and no provider option turns required mode on.

- **TLS 1.3 and post-quantum groups only.** Required sessions allow only TLS 1.3 and post-quantum key-exchange groups (default `X25519MLKEM768`). Classical-only curve lists, TLS 1.2 ceilings and `GetConfigForClient` callbacks fail closed instead of falling back to classical TLS or plaintext.
- **Replies over a regular contract.** A required client answers a provider's handshake over a regular contract, not a companion (Stream) contract: `EncryptionControlUseCompanion` is forced to false for every required client, whether the performance profile or the client settings selected the mode. Public providers publish no stream key, so a companion request would wait out its timeout and the provider's handshake to the client would never complete. The override runs on a copy of the settings, so settings a caller shares with the generator keep their values.
- **Processed client key registration.** `ClientSettings.ClientKeyRegistrationRequired` publishes the client's public key through processed out-of-band control and lets callers wait on `WaitForRegistration` before traffic starts. `ApiMultiClientGenerator.NewClient` turns it on automatically for required-mode clients and shares the registration timeout with provide registration. While it is on, the key is published even when `SkipClientKeyPublication` is set, and the ignored skip is logged. Key rotation (`SetSeed`) is refused while a registration is still pending, and the rotation publishes the new key through the same processed path afterwards.
- **Fail closed, including the provider pool.** Required mode needs providers that support post-quantum TLS. A provider that cannot negotiate one carries no application data for this consumer. When no provider in the window qualifies, the consumer has no usable provider and receives nothing; there is no downgrade. The connection log shows the reason, and a provider whose evaluation times out or whose client cannot be built is reported as failed to evaluate. A window client that cannot be built, for example because its key registration fails or times out, is logged as `[multi]expand create client error`. A candidate already in flight when the profile turns required mode on is discarded and the next pass rebuilds it in required mode.
- **Handshake and expansion budgets.** Multi-client window expansion separates candidate acquisition (`WindowExpandTimeout`) from pending-ping completion, and required-mode pings include `TlsTimeout` so slow handshakes are not cut off early. A required pass waits for its pending pings and releases those still unresolved when it returns. A default pass keeps the previous budget: it stops waiting at `WindowExpandTimeout`, a ping still pending then keeps running, and a late acknowledgement still adds the provider.

## Provider-local security rule

The provider role enforces a provider-local guard on egress traffic from remote clients, including NAT upstream dials and extender forward dials. The rule is deliberately narrower than upstream: it refuses the host's own addresses and their own small subnet, and nothing wider.

- **`provider-local`:** Drops destinations that are this host's own public IPv4 interface addresses (each address alone, plus its interface subnet when that subnet is `/28` or narrower), the `/56` around each public IPv6 interface address (never narrower than its `/64`, and a wider interface prefix is kept as reported down to `/48`), platform-observed public addresses (IPv4 exact, IPv6 at the configured width, default `/56`; includes `URNETWORK_PUBLIC_IP` and the auto-detected public IPv4 and IPv6), or service anycast addresses (`192.0.0.9`, `192.0.0.10`, `2001:1::1`, `2001:1::2`, `2001:1::3`). A refusal drops the packet and does not report the consumer for abuse.
- **Before the first read:** Until the provider completes its first interface-address read, only the observed and anycast addresses are refused; every other public destination is allowed. The provider logs one warning while the read is refused and one line when it succeeds.
- **Not refused:** Neighbouring addresses outside the interface address, its `/28` or narrower subnet, or its `/56` stay public. Same-network (`Network` mode) traffic bypasses the guard so a user's own devices can reach their own LAN. The client role has no guard.

## Automatic client identity recovery

Recovery is on by default. If you remove a client on the website while its slot is still configured, the slot can register again. Remove the proxy from your configuration or turn off the direct slot to retire it.

Use `urnet-tools set identity-self-heal off` to stop new replacement attempts. Use `urnet-tools set identity-self-heal on` to allow them again. The changes apply to running slots. Set `URNETWORK_IDENTITY_SELF_HEAL=0` at startup to keep replacement off even with a live override. Same-ID renewal continues in both cases.

The provider tries the saved ID first. It requires two missing-client replies for that ID from the same network account. It waits 60 to 90 seconds before the second check. A timeout or an HTTP refusal cannot authorize a replacement. A repeated missing-client answer from the account sign-in goes to the confirmation check. A client bearer for a sibling client never proves that a client is gone. A replacement needs the saved login to match the client it replaces. A renewal that another client writer displaced is refused.

A waiting slot checks again within 5 minutes. An account switch is seen at the next check. Automatic replacements share one budget per network in the provider state directory. Creates are spaced 5 seconds apart plus up to 1 second of jitter, and only one create runs at a time. A confirmed slot waits its turn in line and checks the saved ID once more if it waited over 10 minutes. On success the slot keeps its new client and waits 24 hours before it can be replaced again. A clear refusal gives the slot's turn back and holds every slot for 5 minutes, doubling up to 1 hour while refusals continue, and a longer Retry-After from the platform wins. A lost reply waits 1 hour the first time, then 24 hours, because the platform may have created a client. A connection-limit hold on another client does not pause replacements. The budget survives a restart and a backend outage can delay recovery further. Independent state directories have independent budgets. Keep hot restart on so a restart can reuse saved IDs. The spacing and slot allowance apply to replacements, not first registration.
