# 🔄 Proxy Management & Hot-Reloading

This guide covers how to monitor, update, and prune your proxy list dynamically without restarting the provider.

## Proxies and UDP

A proxied identity sends its traffic through a SOCKS5 proxy. TCP works through any working SOCKS5 proxy. UDP works only when the proxy has a UDP relay. A relay is the SOCKS5 feature that forwards UDP packets. UDP carries DNS queries, STUN requests, QUIC, HTTP/3, and some game traffic. HTTP/3 is QUIC over UDP.

### Why it matters

The network's quality checks include an HTTP/3 leg. An identity whose proxy cannot relay UDP can fail that leg and fall back to TCP. It can still look healthy over TCP. It can also fall out of the quality bucket and receive less traffic. A proxy that relays UDP keeps the identity eligible for that traffic.

This is a financial incentive. A connection that fails the UDP check does not qualify for the quality bucket. The network promotes quality bucket nodes and sends them more traffic than an otherwise equal node that fails the check. More traffic means more earnings. Supporting UDP is worth money.

### What the provider checks

Each proxy slot checks its proxy's UDP relay when it starts. Background sweeps also check online proxies across paid and URL proxy sources. The provider remembers results and checks again later. The check reports one of four states:

- `ok` means the relay answers and its exit address matches the TCP exit address.
- `no-relay` means the proxy refuses UDP ASSOCIATE or the relay does not answer. `top` and `status` show it as `no UDP`.
- `exit-mismatch` means the relay answers but its exit address differs from the TCP exit address.
- `unknown` means the check has no confirmed result. The relay may still be tried.

For `ok` and `unknown`, the provider allows HTTP/3 and client UDP. For `no-relay` and `exit-mismatch`, it refuses both and uses TCP.

Until the first check answers, a slot carries UDP on trust, with at most 4 flows. A failed check, or a UDP connection that fails or drops, makes the slot TCP only at once. The slot then asks again: after 10 seconds, doubling to 30 minutes. A proxy that refuses the UDP command is asked again after 30 minutes, doubling to 3 hours. A slot that carries UDP checks again about every 30 minutes. The provider never sends a proxy's UDP from the host's own address.

Proxies are never rejected or graded down for lacking UDP. Only client UDP and QUIC flows are refused through a proxy proven not to relay (`no-relay` or `exit-mismatch`).

The background sweep runs by default. Use `urnet-tools set udp-probe off` to stop new sweeps at the next tick. A running sweep continues. Use `urnet-tools set udp-probe on` to enable sweeps again. Client safety checks continue to run.

### Refreshing capability across the pool

Run `urnet-tools proxy scan` to refresh UDP and IPv6 capability for online proxies without waiting for the background sweep. The scan is bounded and shares the existing proxy state. Check its progress and result with `urnet-tools status` or in `urnet-tools top`. If a scan stops partway through, run `urnet-tools proxy scan` again to resume from saved progress.

When a proxy's IPv6 result is due, the sweep also measures its IPv6 capability. Stage 1 dials up to two IPv6 targets per pass and sends no data. IPv6 routing refusal (`0x03`, `0x04`, `0x08`) counts as `no`. A SOCKS5 ruleset refusal (`0x02`) on both probe targets is confirmed against two unrelated IPv6 destinations: reachability of either counts as `yes`, refusal of both as `no`, and an inconclusive confirmation as `unknown`. When both targets fail with a CONNECT-reply timeout, hang-up (EOF, reset or Windows `WSAECONNABORTED` 10053), or `0x01` general failure, the probe runs a fresh IPv4 control test once; if the IPv4 control proves the proxy forwards traffic, it pauses briefly and runs a second full Stage 1 pass of up to two targets, where a success overrides the negative and counts as `yes`, and records `no` only when that pass also fails (otherwise `unknown`). A proxy that reaches IPv6 then gives Stage 2 (IPv6 TCP exit lookup via `api6.ipify.org` with fallback to `ipv6.icanhazip.com`, AAAA records cached for 10 minutes, fresh IPv6 TCP exits reused for up to 6 hours, and each address attempt bounded to 6 seconds including the proxy dial with hosts tried one address per round) and Stage 3 (IPv6 UDP STUN check through its relay) their own 15-second budgets. Each of the three stages has its own 15-second limit, bounded by the parent context and a 45-second cap. The IPv6 stage treats a cached IPv4 UDP verdict as live proof only while it is under 5 minutes old, rechecks that expiry at each decision, and makes Stage 3 run its own live IPv4 STUN check when the cached verdict is older or expired. Each STUN host lookup is bounded so a slow lookup leaves time for the fallback, and the STUN reply check matches the expected port and 96-bit transaction ID. Stage 3 records `udp: no` when the proxy refused `UDP ASSOCIATE` (`0x02`, `0x07`, `0x08`), or when both IPv6 STUN servers completed unanswered requests over a working UDP relay after Stage 2 learned the IPv6 TCP exit and that exit is still fresh; other relay open errors keep Stage 3 running, local socket failures are not counted as server silence, and IPv6 STUN silence without a fresh TCP exit stays `unknown`; any inconclusive or cut-short check is `unknown`. The result is stored with the UDP result. It is checked again after 12 hours when IPv6 and IPv6 UDP both work, 24 hours when IPv6 does not, and 1 hour when the IPv6 answer is unknown. A `yes` whose UDP exit is `unknown` backs off from 1 hour to 2, 4 and 12 hours, and a `yes` whose UDP answer is `no` backs off from 6 hours to 12, 24 and 72 hours so proxies that gain IPv6 UDP later are still rediscovered. Otherwise the interval doubles while the answer stays the same: `yes` and `no` go up to 7 days and `unknown` goes up to 12 hours. A run that ends without recording a measurement waits 15 minutes before the next try when the stage ends on its own, and 5 minutes when the sweep tick's deadline cut the stage short and nothing was measured. A run that reaches IPv6 TCP but runs out of time before Stage 3 finishes records `yes` with `udp: unknown`.

The sweep checks the proxy that has been due the longest first, whether its UDP check or its IPv6 check is due. A proxy that was never checked goes before the others. A check that was cancelled counts as that proxy's turn, so the sweep moves on to the next proxy and does not retry the same one on every tick. The batch size and the pacing do not change.

The provider writes probe state to disk in the background after a two-second batching delay. Shutdown can request an immediate flush. A remembered TCP exit is reused for at most six hours.

### Choosing a proxy

Choose a SOCKS5 proxy that relays UDP and uses the same exit address for UDP and TCP. A proxy with no UDP relay shows as `no UDP` in `top` and `status`. Ask the proxy provider for UDP ASSOCIATE support, or replace the proxy. A proxy carries UDP to IPv6 destinations only when the background check measured IPv6 for it, for TCP and for UDP with the same exit address. Other proxies refuse IPv6 destinations at once.

### Seeing the result

Search the provider logs for `[proxy][udp]`. Each line names the proxy and gives the relay result. A new line appears when the result changes. A slot also prints `udp goes through the proxy` or `tcp only, no udp` when what it carries changes.

### Testing a proxy by hand

Use a SOCKS5 client that supports UDP ASSOCIATE:

1. Open a TCP connection to the proxy and complete the SOCKS5 handshake.
2. Request UDP ASSOCIATE and keep the TCP connection open.
3. Send a DNS query for an IPv4 DNS server through the UDP relay the proxy returns. Use the SOCKS5 UDP packet format.
4. Check that a valid DNS response comes back.
5. To check the exit address, ask an address-check service for your address over TCP and over UDP (for example with a STUN request). The two answers should match.

## 🛑 The Problem with Restarts

> [!WARNING]
> Proxies on the UrNetwork platform take roughly 8–12 hours to fully "warm up" and reach maximum traffic allocation. 
> 
> Previously, if you discovered a single dead proxy in your list, removing it meant restarting the entire provider. That restart wiped the warm state of *every other live proxy* on the machine, causing a temporary dip in earnings and throughput while the backend slowly re-ramped them.

With `v3.23.0-fix.17`, that is no longer the case. 🎉

## ⚡ Proxy Hot-Reload

You can now add and remove proxies from a running instance without a restart. Changes to your proxy list are applied live:
- 🪦 **Dead/removed proxies** are cancelled and their connections drained gracefully.
- 🌱 **New proxies** are started with a staggered delay to prevent a burst of simultaneous authentication attempts at the API.

> [!TIP]
> When a reload adds proxies, the log prints `[proxy] reload: adding N proxies:` followed by the same per-proxy listing used at startup — so you can confirm a `proxy refresh` or `--proxy_url` pickup actually added what you expected, the same way you'd verify a fresh container start.

> [!NOTE]
> **Stable Proxy Slots**
> 
> Proxy slot assignments (`proxy[N]`) are now **stable across reloads.** A proxy's slot number is assigned once and persisted to `proxy.state` in your configuration directory. 
> 
> If you remove a proxy and later re-add it, the provider will recognize it and restore its original slot number, ensuring your logs and traffic reports remain consistent over time.

---

## 📝 Modifying the Proxy List

To update your proxy list:

1. Edit your proxy configuration file (e.g. `proxies.txt` or `proxy.txt`) as you normally would.
2. Run the `refresh` command to apply the changes live.

### 🐧 Binary / Linux Service
```sh
urnet-tools proxy refresh
```

### 🐳 Docker
*(Assuming your container is named `urfix` and you have `urnet-tools` mapped or installed)*
```sh
docker exec -it urfix urnet-tools proxy refresh
```

**What it does:** The command reads your updated configuration, compares it against the live running state, and displays a diff of what will be added and removed. It will then ask for your confirmation before applying the changes to the live provider.

> [!TIP]
> A reload that finds an **empty proxy list** does not stop the provider. It logs `[proxy] reload skipped: 0 proxies found in source`, stops the proxies that were removed (a proxy with live clients drains first) and keeps running. To stop the provider, run `urnet-tools stop`.

---

## 🧹 Removing Dead Proxies Interactively

If you want to clean up failing proxies without manually editing files, you can use the interactive cleanup tool.

### 🐧 Binary / Linux Service
```sh
urnet-tools proxy remove-dead
```

### 🐳 Docker
```sh
docker exec -it urfix urnet-tools proxy remove-dead
```

> [!IMPORTANT]
> **What it does:** 
> 
> The provider continuously monitors proxy health. This command queries the live health state and groups failing proxies into two categories:
> 1. 💀 **Dead Proxies:** Proxies that have *never* successfully authenticated (likely bad credentials or unreachable IPs).
> 2. 💤 **Inactive/Degraded Proxies:** Proxies that were previously working but have been offline for an extended period.
> 
> Proxies that proxy audit has parked (health `parked`) are resting, not failing, and are never listed here. See [Configuration](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration#proxy-audit).
> 
> The tool prompts separately for each category so you can remove dead proxies while keeping inactive ones, or wipe all failing proxies at once. Pass `--degraded=<duration>` (for example `--degraded=24h`) to also remove degraded or offline proxies that have been down for at least that duration. A bare `--degraded` flag defaults to `24h`.
> 
> Removed proxies leave `proxy.state` immediately as part of the command, so `proxy refresh` stops listing them even when the provider is stopped or `proxy_url.json` is unreadable. If the reload trigger write fails, the command restores those `proxy.state` entries so you can run it again. Proxies shed under load keep their `proxy.state` entry so they can return with their ID and history.
>

> [!TIP]
> **As of v30.8**, proxies that fail continuously are automatically cleaned up. File-sourced proxies that fail for 14 days are dropped from the active pool (persisted across reboots). URL-sourced proxies are cleaned up after 65 minutes of uptime. You no longer need to manually remove long-dead proxies — the provider handles it. Use `proxy remove-dead` for immediate cleanup of known-bad entries.

---

## 🎯 Removing Proxies by Pattern

Remove every proxy from a given provider or IP range in one command — no list reset, no provider restart. Matching is a case-insensitive substring test against the proxy **host only** (never the port or credentials).

### 🐧 Binary / Linux Service
```sh
urnet-tools proxy remove --match=dc.decodo.com --preview   # list matches, change nothing
urnet-tools proxy remove --match=dc.decodo.com             # prompt, then remove
urnet-tools proxy remove --match=192.3. --yes              # no prompt (IP prefix match)
```

### 🐳 Docker
```sh
docker exec -it urfix urnet-tools proxy remove --match=dc.decodo.com
```

> [!IMPORTANT]
> **What it does:**
>
> 1. Removes matching proxies from **all three stores**: the internal proxy list (`proxy.json`), your proxy file (`--proxy_file`), and the URL source cache.
> 2. Adds the pattern to a persistent **exclude list**, so future URL source refreshes silently skip matching proxies — they can't sneak back in.
> 3. Triggers a **hot reload**: the running provider drops only the removed proxies; everything else keeps serving.

### 🔏 Managing Exclude Patterns

```sh
urnet-tools proxy remove --match=bad-isp.example        # exclude pattern (persists across URL refreshes)
```

Active exclusion patterns also appear in `urnet-tools summary` under **URL Sources**.

To list the patterns, run `provider proxy exclude`. To remove one, run `provider proxy exclude <pattern> --remove`. Run both as the user that runs the provider, so they read the right state.

## ✂️ Persistent Proxy Trim (Hard Cap & A-F Worst-First Shedding)

Since `v3.23.0-fix.30.4`, operators can enforce a hard ceiling on running proxies without restarting the provider or wiping configuration files:

```sh
# Report the cap in force, the configured pool and what the cap holds back
urnet-tools proxy trim

# Preview which proxies would be shed without making changes
urnet-tools proxy trim 500 --preview

# Set the running proxy hard cap to 500
urnet-tools proxy trim 500

# Remove the trim cap
urnet-tools proxy trim off
```

With no argument the command is read-only and prints the effective cap, where it came from (operator, OOM or thrash), the configured pool size before the cap, how many proxies the cap is holding back, and the live up/connecting/dropped/dead counts. `urnet-tools status` shows the same as a `trim` row on its live block whenever a cap applies, so a capped node does not read as a small one.

### 🐳 Docker (Host-Side)
```sh
urnet-docker proxy trim --unit urfix 500 --preview
urnet-docker proxy trim --unit urfix 500
```

> [!IMPORTANT]
> **How Trim Ranking Works:**
> 1. **A-F Reachability Grade:** The provider evaluates website-reachability probe scores across all sources (both paid/file and URL cache). Proxies are prioritized for shedding in worst-first order:
>    `Dead` → `Never Graded` → `Grade F` → `Grade D` → `Grade C` → `Grade B` → `Grade A`
> 2. **Billable Bandwidth Tiebreaker:** Within the same grade tier, proxies with higher cumulative billable traffic are preserved. Earning proxies are shed only as a last resort.
> 3. **Persistent Cap:** The target count is persisted to `~/.urnetwork/proxy_trim`. It stays in effect across restarts and reloads until explicitly raised or cleared with `proxy trim off`.
> 4. **Prevents Over-Budget Re-Spawning:** During background URL fetch cycles and configuration reloads, new proxy additions are capped to prevent exceeding the trim target while retaining candidate history.
> 5. **Controller Coordination:** The AIMD resource pressure controller's `TargetPoolSize` is automatically clamped to this cap so automatic and manual controls never conflict.
> 6. **Honored Before Launching (v3.23.0-fix.32.8):** A restart splits the desired list with the same ranking a live trim uses *before* it launches anything, so it never opens every desired proxy and then sheds down. Held proxies stay desired and are admitted by the next reload once the cap is raised.
> 7. **Shed Proxies Keep Their State:** A shed proxy keeps its ID, health, downtime and grade history, so it relaunches as itself when the cap rises instead of as an ungraded newcomer.
> 8. **Every Change Leaves a Receipt:** The log shows `[proxy][trim] received: cap=N (was X)` when a cap is seen or changes and an `applied:` result line even when nothing needed shedding. See the [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md).
> 9. **`--preview` Asks the Running Provider:** The preview is computed inside the running provider over the control socket, where the real pool exists. Builds before v3.23.0-fix.32.8 built it in the short-lived CLI process, where the health registry is empty, so it always answered "nothing to shed". The CLI now says so when it cannot reach a provider.
> 10. **Two Caps, the Tighter One Wins:** The automatic [OOM cap](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration#-control-socket--runtime-settings) can also limit the pool after a kernel OOM kill. It never writes `proxy_trim`; the effective cap is the tighter of the two, and the log says which is binding.

---

## 🩹 Pressure-Based Self-Healing

`URNETWORK_SELF_HEAL=1` (or `urnet-tools self-heal on` at runtime) activates an adaptive resource-pressure controller that protects running nodes from memory exhaustion and high load:

```sh
urnet-tools self-heal on       # Enable pressure monitoring
urnet-tools self-heal status   # Inspect live score, components, and target pool size
urnet-tools self-heal off      # Disable pressure monitoring
```

- **Proportional URL Pacing:** Dynamically stretches URL fetch intervals (1× to 8×) under load rather than hard-dropping passes.
- **Probe Concurrency Scaling:** Reduces concurrent stage-1 dial workers down to a single worker under high load.
- **Load-Adaptive Pruning:** Accelerates dead-proxy cleanup and stale-entry re-probing during high pressure to shed unneeded memory.
- **AIMD Pool Sizing:** Adjusts `TargetPoolSize` dynamically (+25 when calm, ×0.7 under pressure), evicting dead and lowest-grade proxies.

---

## 🔍 Automated Proxy Audit & Quality Enforcement

`URNETWORK_PROXY_AUDIT=1` (or `urnet-tools proxy audit on` at runtime) activates automated background proxy auditing. The provider evaluates proxy reachability scores every 5 minutes and temporarily parks proxies that grade as proven junk (scores <= 0.4 on two consecutive probe passes). Active parking also requires hot restart (`urnet-tools set hot-restart on`, see [Hot-Restart.md](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Hot-Restart)); with hot restart off, the audit runs in observe mode and logs `would-park` instead of parking.

```sh
urnet-tools proxy audit on                  # Enable automated proxy audit & parking
urnet-tools proxy audit status              # Inspect audit state, parked proxies, and remaining backoffs
urnet-tools proxy audit off                 # Switch to observe-only mode (releases all parks)
urnet-tools proxy audit release <addr>      # Release a specific parked proxy immediately
urnet-tools proxy audit release --all       # Release all currently parked proxies immediately
```

- **Zero Downtime:** Toggle on/off or release proxies on the fly via the Unix control socket without restarting the provider or dropping connections.
- **Progressive Backoff:** Repeatedly parked proxies receive an escalating backoff ladder (6h → 12h → 24h → 48h → 7d) with ±25% jitter.
- **Safety Rails:** Distrusts passes during mass-failure events (>40% bad grades at once) or thin-grading conditions, and enforces a rolling 24h park budget.

---

## 📊 Monitoring Proxy Health and Traffic

To help you decide which proxies to prune, use the built-in telemetry commands:

### 🏥 Proxy Health
View a live report of proxy states (Up, Down, Dead, Degraded) and stream live recovery/loss events.
```sh
urnet-tools proxy health                             # Binary
docker exec -it urfix proxy-health                   # Docker
```

> [!TIP]
> **Understanding "Connecting" and "Dead" Proxies in the First Hour**
>
> When you first deploy proxies or add new ones to your list, they appear as `connecting` in the health report during an initial startup period. This is **not** a sign they're broken—it's how the system stages massive deployments.
>
> **Why:** The backend cannot handle thousands of proxies authenticating all at once, so the provider staggers them with a 100ms delay between each proxy. This means:
> - A 1,000-proxy deployment takes ~100 seconds to fully initialize
> - A 5,000-proxy deployment takes ~8 minutes
> - A 10,000-proxy deployment takes ~17 minutes
>
> During this time, proxies show as `connecting` simply because they haven't connected yet—not because they're broken.
>
> **When to investigate:** A proxy that has never connected stays `connecting` for one full hourly pulse cycle (~65 minutes); only after that does it fall back to `dead`. If a proxy is *still* `dead` after that window, it's a real problem (bad credentials, unreachable address). But in the first hour, `connecting` labels are normal and expected.
>
> **Pro tip:** Once a proxy successfully connects even once, it's permanently marked as "ever connected." If it drops later, it shows as `DROPPED` for up to a week, a plain "was up, now down" signal that separates the proxies that worked before from the ones that never worked at all. The health report lists a proxy as `DEAD` when it never connected or has been down for a week.

### 📈 Proxy Traffic
View a sorted report of cumulative bandwidth per proxy, broken down by billable vs. total traffic, along with the number of active NAT sessions currently multiplexed through each proxy. The `IPV6 BILLABLE` and `IPV6 TOTAL` columns show the IPv6 part of each total. Traffic from before the release that added these columns counts as IPv4.
```sh
urnet-tools proxy traffic                            # Binary
docker exec urfix cat /root/.urnetwork/proxy_traffic.state  # Docker
```

### 🩺 Proxy Doctor
`urnet-tools proxy doctor` says in plain words why proxies are missing or earn nothing. The first line is the verdict. Below it are the warnings, the billable traffic of the up proxies, what the platform says about the idle proxies, and the local details (caps, proxies not running, proxies not up).

```sh
urnet-tools proxy doctor              # Binary, in a terminal
urnet-tools proxy doctor --json       # every proxy, asks the platform nothing
urnet-tools proxy doctor --dry-run    # no platform questions, no proxy tests, saves nothing
urnet-tools proxy doctor --test-all   # test every held proxy, not the sample
```

The doctor changes no setting and stops no proxy. In a terminal it may ask the platform about the idle proxies and save the answers for 6 hours. It asks again no sooner than 5 minutes after a run. `--json` and `--dry-run` ask the platform nothing. Exit code 0 means no warnings. Exit code 2 means warnings. Exit code 1 means the state could not be read.

Held proxies (held by a cap or by the client limit) are tested through the proxy: TCP connect, SOCKS5 handshake and auth, DNS through the proxy and three small HTTP GETs with timing (about 3 KB per tested proxy, stated in the report). 20 or fewer are all tested; more are sampled at random across sources (10 percent, at least 20 and at most 50), and `--test-all` tests every held proxy. The report says which step failed.

## Why a proxy is not running

Each entry in `proxy.state` can carry `last_launch_error` and `last_launch_at`. The first says why the last launch did not stay up, or why the proxy is held. The second says when that was.
