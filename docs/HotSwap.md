# HotSwap: updating the provider without a restart

HotSwap replaces the running provider with a new binary without stopping the service. The old process keeps serving what it already has while a new process starts, takes over, and the old one drains and exits. This page is the procedure, what you will see, and what it costs. Everything here was observed on a live node (Linux, systemd user unit, about 1,400 proxies), not just in tests.

> [!WARNING]
> **HotSwap is not available on Alpine and other OpenRC hosts.** This page describes systemd hosts. On OpenRC, `urnet-tools update` stops and starts the service instead. See [Not available under OpenRC](#not-available-under-openrc-alpine), and [Alpine Linux (OpenRC)](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenRC#hotswap-is-not-available) for details.

> [!IMPORTANT]
> HotSwap removes the gap where **no provider process is running** (about 2 to 3 seconds on a plain restart on the test node). It does **not** keep your proxy connections up: the old process drops almost all of them within a second of the handover and the new process re-establishes them over about 30 seconds, the same ramp a plain restart has. Measured numbers are in [What it costs](#what-it-costs).

## Not available under OpenRC (Alpine)

On a host where OpenRC is the init system (Alpine and its relatives), there is **no zero-downtime HotSwap**. The rest of this page does not apply to those hosts.

**Why.** HotSwap works because the old process tells systemd, through `sd_notify`, that the main process is now the new one, so the service manager keeps following the right PID. OpenRC's `supervise-daemon` has no equivalent. It watches the one process it started and respawns it when it exits. If the provider handed its listening socket to a successor anyway, `supervise-daemon` would still be watching the old process: it would see that process leave, start a second provider of its own, and the successor would be running outside supervision at the same time.

**What happens instead.** `urnet-tools update` recognizes a provider supervised by `supervise-daemon`, declines the handoff, and does an ordinary service restart: it stops the provider, swaps the binary, and starts it again. There is a brief gap with no provider process, the same as a plain restart. It prints the reason it declined:

```text
zero-downtime hotswap unavailable: the provider is supervised by OpenRC's supervise-daemon, which has no sd_notify MainPID handoff; this update uses a stop/start service restart
```

`urnet-tools hotswap` declines with the same message. The restart needs root, so updates on OpenRC are run from a root shell. The install walkthrough and the rest of the OpenRC behavior are on the [Alpine Linux (OpenRC)](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenRC) page.

## What HotSwap is, and is not

- The new provider is a **separate OS process** started by the old one (`fork` and `exec` of the binary on disk). The two talk only over a private control socket, using READY, TAKEOVER and ACK messages.
- **Nothing is migrated.** Goroutines, connections and streams stay with the old process. The new process builds its own from scratch.
- The old process keeps its existing streams for a **graceful drain of up to 30 seconds**, then exits. New work goes to the new process.
- systemd is told about the new main PID, so `systemctl` and `Restart=on-failure` follow the new process (a crash after a swap is restarted normally).

> [!IMPORTANT]
> A stream that is still open when the old process exits after its 30-second drain is cut, and the client has to reconnect through the new process. Short flows finish on the old process. This drain cut has not been measured per stream yet.

## How to update with HotSwap

There is nothing to set up and no script to run. Use the normal update command:

```bash
urnet-tools update                          # latest release
urnet-tools update --tag v3.23.0-fix.31.2   # a specific release (a downgrade works the same way)
```

`urnet-tools update` decides for itself: it hands off to the new binary when the node is eligible and falls back to a normal restart when it is not, and it prints which one it did and why. `update -n` is a dry run, but it currently prints only the target version, not whether the update will hotswap or restart.

From 35.7, an available newer tool is installed and rerun before the provider update. If the install or rerun fails, the running tool continues. The 35.6-to-35.7 update uses the older order; the new order can apply on the next update. On 35.5 with the port-443 file capability, run `urnet-tools self-update` first to avoid a possible false failure from the old verification logic. The RAM log fix has not been verified in a full two-process HotSwap on a real host.

> [!NOTE]
> `urnet-tools` is reachable from every kind of shell without any setup. The installer links `urnet-tools` and `urnetwork` into `~/.local/bin` (found by the shell behind `ssh host urnet-tools ...` and by cron, neither of which reads `~/.bashrc`), into `/usr/local/bin` so root and other users find them (directly when run as root, otherwise through passwordless `sudo`). In `/usr/local/bin`, `urnet-tools`, `urtop` and `urlogs` are small launchers: root runs its own copy in `/usr/local/libexec/urnetwork` and the installing user runs the copy in the install directory (see [root safety](root-safety.md)). The installer also writes the PATH block to `~/.bashrc`, `~/.profile` and `~/.zshenv`. A node installed before that is repaired by its next `urnet-tools update`. If root still cannot find it, the box has no passwordless `sudo` for the installing user; the installer and `update` cannot write `/usr/local/bin` unprivileged, so run the single `sudo <install>/bin/urnet-tools __root-tool` line the installer prints.

### Which update hotswaps

A node qualifies when the running provider and the new binary are both **v3.23.0-fix.31.0 or newer** and the provider was started by a systemd unit that is `Type=notify`. From v3.23.0-fix.35.6 the installer writes `Type=notify` and `NotifyAccess=all`. A node installed before that release can still have a `Type=simple` unit and is not eligible yet. `urnet-tools update` fixes that for you:

| Update | What `urnet-tools update` does | Downtime |
|---|---|---|
| The first update on a build that includes the unit migration | Converts the unit to `Type=notify` (and reloads systemd), then restarts the provider once so it starts with a notify socket | a few seconds (a normal restart) |
| Every update after that | Hands off to the new binary | no gap without a process, but proxy connections ramp back up over about 30 s (see [What it costs](#what-it-costs)) |

You can see whether a node is ready at any time:

```bash
systemctl --user show urnetwork.service -p Type,NotifyAccess   # drop --user for a system unit
```

`Type=notify` and `NotifyAccess=all` means the next update will hotswap.

> [!NOTE]
> **A small box may restart instead (v3.23.0-fix.32.8).** The new provider runs while the old one drains, so both are resident at once. A hotswap is declined unless available memory is at least 1.1 times the running provider's RSS, bounded by the provider's cgroup headroom, and the update falls back to a plain restart. The `urnet_hotswap_outcomes_total` counter records it with the reason `low_memory`. A restart on a box that cannot hold two providers is the safe outcome, because a hotswap there risks running out of memory in the middle of the update.

> [!IMPORTANT]
> Builds up to and including v3.23.0-fix.32.0 do not perform the unit migration on units with no `Type=` line, so on those the update always restarts. Once a node is on a build with the fix, the sequence above applies: the next update migrates and restarts, and the one after that hotswaps. If you would rather a node never hotswap, use `urnet-tools restart` after installing an update by hand.

## Metrics counters across a swap

The cumulative `urnet_*_total` counters live in `~/.urnetwork/metrics_counters.json`. The new process restores the stored totals but does not write while the old one is still serving. At takeover it catches up to whatever the old process wrote, and then starts the periodic write. The old process writes its final totals at the end of its drain, and the new one catches up again once the drain window has passed. If the new process dies during the drain, the old process writes its totals before it exits for the supervisor. When both processes run this version, their counts are added so the traffic each counted survives the swap. An older HotSwap-capable build keeps the larger series on save, so a handoff between old and new builds can lose the old build's unsaved increments. The store is guarded by a short inter-process lock, and a final save waits up to 250 ms for the other process to finish. See [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring) for the dashboards' restart gate.

## Lifetime totals across a swap

The lifetime totals and the unique client count live in `~/.urnetwork/lifetime_metrics.json`. Before the old process hands over, it takes a last sample and saves the store. The new process then starts from those totals. In the in-place Docker swap, the process saves them before it runs `exec`, so the bytes since the last 10 second sample are not lost. See [urnet-tools](https://github.com/full-bars/urnetwork-3.23-fix/wiki/urnet-tools-go#lifetime-totals-and-unique-clients) for how the dashboard shows them.

## What you will see

`urnet-tools update` prints the download, the checksum check, the binary swap, then:

```text
triggered zero-downtime HotSwap handoff (SIGUSR2 sent to PID <old>)
provider urnetwork.service handed off (pid <old> -> <new>), waiting for version <tag>...
verified urnetwork.service running <tag> (pid <new>; running image ... matches)
```

If the running image cannot be read, the updater can instead check the version reported by the control socket. On Linux, it accepts that reply only when the listener's kernel credentials match the discovered new process. If verification cannot confirm the handoff, the message reports the last observation; it does not by itself prove takeover failed. If unit reconciliation fails after the binary swap, the updater stops before restarting and prints repair instructions.

A current provider reports an instance ID on its control socket. The updater confirms the handoff only when a new instance reports the takeover. If the old instance still answers, the updater restores the previous binary. If another instance answers, or nothing answers, it keeps the new binary and asks you to check `urnet-tools status`.

If the unit is not eligible you get `hotswap trigger unavailable (...); falling back to service restart` and a normal restart instead. The provider log shows the handoff:

```text
[hotswap] Initiating zero-downtime handoff (live parent PID <old> ...)
[hotswap] Candidate PID <new> passed pre-flight -> announced READY to parent
[hotswap] TAKEOVER received from parent ... -> candidate assuming live traffic
[hotswap] Candidate PID <new> confirmed active takeover (ACK received)!
[hotswap] systemd updated: MAINPID=<new>
[hotswap] Parent PID <old> entering graceful stream drain (max 30s)...
```

## What it costs

Measured on a node with about 1,300 established proxy connections, hotswapping in both directions between two releases:

| Item | Observed |
|---|---|
| Candidate takes over live traffic | about 0.15 s after it starts, before most proxies are up |
| Old process's proxy connections | **dropped from about 1,300 to about 45 within about 1 s** of the handover, then held at that level for the drain |
| Old process lifetime after takeover | about 30 s (the drain), then it exits |
| New process build-up | connections back to 50% of the original after about 16 s, about 85% after about 30 s, a plateau of about 90% (goroutines from about 4,500 at +4 s to about 28,000 at +30 s) |
| Compared with a plain restart | the same ramp: a restart reached the same level in about 28 s. HotSwap saves the 2 to 3 second window with no process, not the ramp |
| Memory | both processes are alive for about 30 s, so peak memory is roughly old plus new |
| Provider log | no gap longer than about 1.3 s across the swap |
| `urnet-tools update` wall time | about 10 s, mostly a fixed 3-second poll while it waits to see the new PID |

> [!WARNING]
> In one of the two directions the **old process re-established about 1,000 connections of its own during its drain**, so for about 30 s both processes held roughly 1,000 connections to the same client identities (about 2,100 established in total). That happened when the process being replaced was itself a previous HotSwap candidate, and did not happen when it had been started normally. The backend keeps one resident per client and a newer instance replaces the older one, so this is at best wasted work and at worst two instances displacing each other; the effect on traffic and earnings has not been measured.

> [!CAUTION]
> Capacity is reduced while the new process builds up, and the larger the proxy list the longer that takes. On a node that cannot fit two provider processes in RAM, prefer `urnet-tools restart` for updates.

## Diagnostics after a swap

Loopback pprof is on by default at `127.0.0.1:6060` (turn it off with `urnet-tools set pprof off`). During a swap the old process holds that port, so the new one retries the bind in the background until the old one exits, then serves pprof. (Before that retry existed, diagnostics disappeared on every other hotswap.)

## Related

- [Troubleshooting: HotSwap declines on an existing node](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Troubleshooting#hotswap-declines-on-an-existing-node)
- [Monitoring: `urnet_hotswap_outcomes_total`](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring)
