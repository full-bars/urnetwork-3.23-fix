# Troubleshooting Guide

## The provider stops when I log out

A provider that runs as a systemd user unit (`systemctl --user`) stops when the account logs out, unless lingering is on for that user. This applies to the service owner, including a dedicated user that the installer created. Replace `USER` in the commands below with the service owner. If the provider runs under your own account, `"$USER"` works too.

Check lingering with:

```bash
loginctl show-user USER -p Linger --value
```

`no` means the provider stops at logout. Enable lingering for that user. On many systems your own account needs no password:

```sh
loginctl enable-linger USER
```

Where a password is needed, run:

```sh
sudo loginctl enable-linger USER
```

`urnet-tools status` prints a warning row when lingering is off. `urnet-tools top` shows a banner while it is off and offers the fix. Click the banner or press `L`, then choose Yes in the dialog. Top shows the command it will run and tries it as your user first. If that fails, it asks for the sudo password on the terminal. It rechecks before it reports success.

## Provider stopped after SIGPIPE

If `systemctl --user status urnetwork.service` shows `code=killed, signal=PIPE` and the provider stays inactive, systemd may have treated the signal as a clean exit.

1. Start the provider with `urnet-tools start`.
2. Run `urnet-tools update` to reconcile the restart setting for an existing systemd unit. The reconciliation does not restart the provider.
3. Check the warnings for `RestartPreventExitStatus` or later overrides that reset `RestartForceExitStatus`. These can prevent recovery even after the managed drop-in is written.

## 🚨 Incident Quick Diagnosis Matrix

> [!NOTE]
> On Docker deployments, run these commands inside the container via `docker exec -it <container> urnet-tools <command>` or directly from the host using `urnet-docker <command> --unit <name>`.

| Symptom / Error | Probable Cause | Action |
| :--- | :--- | :--- |
| `[t]auth error` / `[contract]oob err (N suppressed)` | Backend outage or signaling failure | Run `urnet-tools status`; monitor self-healing status with `urnet-tools self-heal status`. |
| Container exits with code `78` | JWT expired, invalid, or unpersisted | Ensure `/root/.urnetwork` volume is mounted; check `USER_AUTH`/`PASSWORD` in env or re-authenticate via `urnetwork auth` (auth codes are single-use). |
| Memory ballooning / OOM kills | High proxy count without memory profile | Set `URNETWORK_PROFILE=auto` or `eco`; enable `URNETWORK_SELF_HEAL=1`. |
| Exit code `52` on `proxy refresh` | 8-hour warmup threshold not met | Run `urnet-tools proxy refresh --force` to bypass warmup gate. |
| Disk space exhaustion | Unrotated logs filling `/var/log` or root | Enable `URNETWORK_RAMLOGS=1` or set `--log-opt max-size=10m --log-opt max-file=3`. |
| Proxies marked `NEVER UP` or `DROPPED` | Target proxy failure or connection drop | Run `urnet-tools proxy health` and prune with `urnet-tools proxy remove-dead`. |
| `urnet-tools hotswap` restarts instead of handing off | Unit is `Type=simple`, not `Type=notify` | Expected on any node installed before v3.23.0-fix.31.0. The update still applies via restart. See [HotSwap declines on an existing node](#5-hotswap-declines-on-an-existing-node). |
| A setting from `urnet-tools set` seems not to apply | Change was queued, rejected, or applied only on restart | Check the provider log for `⚙️ [control]` / `❌ [control]`. See [Confirming a settings change](#6-confirming-a-settings-change). |
| `status` shows a running PID but no control socket | Startup failure, or a second provider for the same OS user | The socket is the liveness signal, not the PID. Check the log for a startup error and `urnet-tools providers --all` for a collision. |
| `[proxy][resources] warning` at startup | The memory limits are short for the pool (heap against `GOMEMLIMIT`, or footprint against the RAM the box gives the provider) | Advisory: the provider never changes limits. Lower the pool with `urnet-tools proxy trim <N>` or raise the limit. See the [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md). |
| `[proxy][resources] low memory headroom`, or kernel OOM kills | The box is short of memory. Connected clients drive memory, so this can happen with no change in the proxy count | Read the decisions with `urnet-tools autopilot log`. Lower the pool with `urnet-tools proxy trim <N>`, or let the provider cap itself after a kill with `urnet-tools set oom-cap on` (default is `shadow`: it logs only). |
| `last restart: unclean` after a plain restart | Expected in 32.8: a plain `systemctl restart` reads `unclean`, the same as a crash | An in-place `urnet-tools update` reads `update`. A real crash also reads `unclean`. Telling a plain restart from a crash is tracked in [#707](https://github.com/full-bars/urnetwork-3.23-fix/issues/707). |
| `last restart: unclean` after an update on a build older than 32.8 | Old builds read a version change as a crash | Fixed in 32.8: an upgrade reads `update`. |
| Older update reports `read /proc/<pid>/exe: permission denied` | The provider's port-443 file capability can make its running image unreadable | On 35.5, run `urnet-tools self-update` before the provider update. Newer tools can verify via the control socket. See [Updater image verification and process dumpability](#8-updater-image-verification-and-process-dumpability). |
| Update restarts instead of hotswapping, `low_memory` outcome | The box cannot hold two providers at once | Expected on a small box. See [HotSwap](https://github.com/full-bars/urnetwork-3.23-fix/wiki/HotSwap). |

> [!NOTE]
> **Discovery dedup fix (v3.23.0-fix.31.2).** Earlier versions could list duplicate providers. This happened when the same binary was registered under several paths, or when `urnet-tools providers` scanned overlapping install locations. Since v31.2, provider discovery removes duplicates by `(binary_path, uid)`, so `urnet-tools providers` and `urnet-tools providers --all` no longer show phantom entries. If you still see duplicates after you upgrade, re-install the provider with `curl -fSsL https://dl.fullbars.xyz/install.sh | sh` to refresh the registration.

---

## Egress interface pin failures on Windows and macOS

The egress binding code can return a dial error when an embedding application sets an egress interface index and the socket cannot be pinned. Check the selected physical interface and its availability. Windows now checks the actual socket family, so an IPv4 pin cannot hide a failed IPv6 pin.

This repository has no production caller that sets the index, so this is not a normally enabled provider setting. The H3 UDP path logs a bind failure and still tries the connection. It does not fail the dial at that point.

## 1. Exit Codes

Every time the provider binary exits with a non-zero code, it prints a `FATAL [exit <code>]: ...` line to both stderr (visible in `docker logs`) and the ramlog file (`/dev/shm/urnetwork.log`, visible via `logs`). The message describes the failure and explains what happened.

### auth

| Code | Meaning |
|------|---------|
| 10 | Home directory not found: the binary cannot determine where to store the JWT. |
| 11 | Login request failed: a network error prevented reaching the API. |
| 12 | API rejected the credentials: the username/password combination is wrong. |
| 13 | Verification required: the account has not completed setup via the app or web. |
| 14 | Auth code request failed: a network error prevented reaching the API. |
| 15 | Auth code rejected: the code is expired, already used, or invalid. Auth codes are single-use; mount `/root/.urnetwork` as a persistent volume if restarting. |
| 16 | Could not create `~/.urnetwork` directory for JWT storage. |

### provide (provider runtime)

| Code | Meaning |
|------|---------|
| 20 | The proxy file specified with `--proxy_file` cannot be read. Check the path and file permissions. |
| 21 | The proxy file is empty or contains no valid `ip:port:user:pass` lines. |
| 78 | The JWT is expired or invalid. The startup script intercepts this code, deletes the stale JWT, and re-authenticates automatically. |
| 75 | Planned restart requested by the swap-thrash watchdog. It is not a crash. The same code also marks a rejected network sign-in that was set aside for a fresh sign-in. See the notes below the table. |

Notes on exit 75:

- Under systemd with `Restart=on-failure`, the unit restarts the provider. In a container, the start script restarts it after 5 seconds.
- A planned restart is marked by a one-shot `thrash_exit.<pid>` file that the provider writes immediately before it exits. `provide --all-operators` uses the file to choose the operator log line, so it does not report a restart it asked for as a quarantine.
- Both causes make the same supervisor changes and the same automatic sign-in decision. The marker only selects the wording. See [Swap-thrash watchdog](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration#swap-thrash-watchdog).

### logs

| Code | Meaning |
|------|---------|
| 40 | Ramlog file not found at `/dev/shm/urnetwork.log`. Is `URNETWORK_RAMLOGS=1` set? |

### proxy refresh

| Code | Meaning |
|------|---------|
| 50 | Could not read `proxy.state`: the provider may not have started yet. |
| 51 | Provider is not currently running. |
| 52 | Provider has not reached the 8-hour warmup threshold. Use `--force` to override. |
| 53 | Could not acquire the proxy lock: another operation is in progress. |
| 54 | Could not read the proxy source file. |
| 55 | Could not determine the reload trigger path. |
| 56 | Could not write the reload trigger. |

### proxy remove-dead

| Code | Meaning |
|------|---------|
| 60 | Provider is not currently running. |
| 61 | Provider has not reached the 65-minute dead-confirmation threshold. |
| 62 | Could not update the proxy source file. |

### Proxy subcommand codes

Codes 70 to 76 and 83 come from `proxy add-source`, `proxy remove-source`, `proxy trim` and `direct`. Their meaning differs per command, so read the message on the `FATAL` line. Each number is a per-command contract, and none of these is a supervisor code.

| Code | `proxy add-source` | `proxy remove-source` | `proxy trim` | `direct` |
|------|--------------------|-----------------------|--------------|----------|
| 70 | No URL provided. | Not used. | The provider state could not be read, or the provider is not running. | Not used. |
| 71 | The proxy lock could not be taken. | Not used. | The proxy trim cap could not be cleared. | Not used. |
| 72 | `proxy_url.json` could not be read. | Not used. | The proxy trim cap could not be written. | The direct setting could not be changed. |
| 73 | `proxy_url.json` could not be written. | Not used. | Not used. | Not used. |
| 74 | Not used. | `proxy_url.json` could not be written. | Not used. | Not used. |
| 76 | Not used. | `proxy_url.json` could not be read. | Not used. | Not used. |
| 83 | Not used. | The proxy lock could not be taken. | Not used. | Not used. |

Exit 75 never comes from a one-shot proxy command. It is reserved for the provider runtime; see [Exit 75](#exit-75).

---

## 2. Container Troubleshooting

If your container exits unexpectedly:

1. **Check the exit code**: `docker inspect <name> --format '{{.State.ExitCode}}'`
2. **Look up the code** in the tables above for the likely cause.
3. **Read the log**: run `docker exec <name> logs` if RAM logs are on. If it prints `RAMLOGS are not enabled`, run `docker logs <name>` instead.
4. **Exit 0** means a clean shutdown (SIGTERM or manual stop).
5. **Exit 78** means the JWT expired (the script attempted automatic re-authentication). Verify `USER_AUTH`/`PASSWORD` or `URNETWORK_AUTH_CODE` are set correctly.
6. **Exit 75** has two causes, so read the exit log before you diagnose.
   - A planned restart is not a fault. The swap-thrash watchdog asks for it, or the liveness watchdog does when the process has made no progress. The start scripts restart the provider after 5 seconds. The JWT is left alone, because the set-aside token on disk decides the next sign-in.
   - A rejected network sign-in that was set aside for a fresh sign-in shares the code and is not a restart. Check `USER_AUTH`/`PASSWORD` or `URNETWORK_AUTH_CODE` before you touch the token.
   - A one-shot `thrash_exit.<pid>` marker beside `thrash_cap.json` marks the planned restart. `provide --all-operators` names the cause it saw in the operator log.
7. **All other non-zero codes** indicate a configuration or environment problem. The fatal message describes the specific issue.

### Fatal messages always write to both logs and stderr

`shmLogFatal` is the function behind every non-zero exit. It writes the `FATAL [exit <code>]` line directly to the ramlog file before it calls `os.Exit`. This skips the normal log pipe, so a goroutine scheduling race cannot lose the message. It also writes to the original stderr, so the message appears in `docker logs` whatever the ramlog setting is.

## 3. Common OOB (Out-of-Band) Errors

The signaling layer is responsible for contract creation and connection handshaking.

| Error | Cause | Recommended Action |
| :--- | :--- | :--- |
| `oob err = Timeout` | The signaling response took >60s. | Check for network congestion or CPU starvation. |
| `oob err = Invalid` | Authentication token (JWT) or credentials failed. | Verify your `<AUTH-CODE>` or email/pass. |
| `exit could not create contract` | Repeated timeouts prevented contract initialization. | See [Performance Tuning](https://github.com/full-bars/urnetwork-3.23-fix/wiki/High-Volume-Performance-Tuning). |

## 4. Resource Exhaustion

### Disk Space (Log Ballooning)

The provider logs a lot. Without management, the logs can grow to several gigabytes in hours.

- **Symptoms**: "No space left on device" errors, system instability.
- **Fix**: Use Docker log rotation flags (`--log-opt max-size=10m --log-opt max-file=3`) or enable ramlogs (`URNETWORK_RAMLOGS=1`) to redirect output to `/dev/shm`.

### CPU Starvation

In high-volume environments, a pegged CPU can delay the processing of OOB signaling packets.

- **Symptoms**: Frequent `Timeout` errors despite a stable network.
- **Fix**: If using `--cpus`, ensure the limit is high enough to handle the signaling overhead of your proxy list.

---

## Inspecting a stuck or heavy provider

Loopback diagnostics are on by default at `127.0.0.1:6060`, so a provider that is slow, stuck or running too many threads can be inspected without a restart. A restart destroys the evidence. Run these on the host:

```sh
# goroutines grouped by stack, the cheap first look
curl -s 127.0.0.1:6060/debug/pprof/goroutine?debug=1 | head -40
# where OS threads were created
curl -s 127.0.0.1:6060/debug/pprof/threadcreate?debug=1 | head -40
# the heap
curl -s 127.0.0.1:6060/debug/pprof/heap?debug=1 | head -40
# the OS thread count of the provider
ls /proc/$(systemctl --user show urnetwork -p MainPID --value)/task | wc -l
```

`goroutine?debug=2` prints every goroutine. On a host with tens of thousands of goroutines it costs memory and a short pause, so start with `debug=1`.

The listener answers on loopback only, so any local user can read it. `urnet-tools set pprof off` turns it off, and `urnet-tools set pprof 127.0.0.1:7000` moves it. If the port is taken, for example by a hotswap parent that is still draining, the log says which port is in use until it is free.

## 5. HotSwap Declines on an Existing Node

**Symptom**: `urnet-tools hotswap`, or a `urnet-tools update` on a HotSwap-capable
release, restarts the provider normally instead of handing off with no downtime.
The update prints `hotswap trigger unavailable (...); falling back to service restart`.

**Cause**: the systemd handoff requires a `Type=notify` unit. The retiring process aborts when systemd started it (`INVOCATION_ID` is set) but `NOTIFY_SOCKET` is empty. That is how a `Type=simple` unit looks.

- From v3.23.0-fix.35.6, `Provider_Install_Linux.sh` writes `Type=notify` with `NotifyAccess=all` for new installs and reinstalls.
- A node installed before that release can still have a `Type=simple` unit.
- Current providers signal readiness before proxy retries. `urnet-tools update` migrates an old unit to `Type=notify` when the binary it installs can signal readiness (v3.23.0-fix.31.0 or newer).
- That first update is a normal restart. Later ones hotswap.

> [!WARNING]
> Releases up to and including v3.23.0-fix.32.0 skipped that migration for units
> with no `Type=` line, so those nodes stay on restart-only updates
> indefinitely, and the "update migrates it" wording in the decline message was
> not true for them. Fixed in v3.23.0-fix.32.1.

```bash
# Confirm what the unit actually is
systemctl --user show urnetwork.service -p Type,NotifyAccess   # drop --user for a system unit
```

**Fix**: nothing manual. Run `urnet-tools update` on a build that includes the migration fix. The first update converts the unit to `Type=notify` and restarts once. The updates after that hotswap (see [HotSwap](https://github.com/full-bars/urnetwork-3.23-fix/wiki/HotSwap#which-update-hotswaps)).

Two messages need a closer look:

- `note: ... is Type=simple but its unit file cannot be migrated automatically` means a drop-in that you control sets `Type=`. Change it there to `Type=notify` and `NotifyAccess=all`, then run `systemctl daemon-reload`.
- `hotswap unavailable: the running provider was started before its systemd unit became Type=notify` means the unit was converted but the provider has not restarted since. The update restarts it for you, and later ones hotswap.

> [!IMPORTANT]
> The check fails closed on purpose. An earlier revision looked only at the version string. The trigger fired, the internal handoff aborted without a message, and the "hotswap triggered" path skipped the restart fallback. Every update on a pre-existing node became a permanent no-op. Losing zero-downtime is the safe failure. A bricked update is not.

---

## 6. Confirming a Settings Change

**Symptom**: `urnet-tools set <key> <value>` returns success, but the provider
does not appear to be using the new value.

The CLI's exit code only says the request was accepted. The provider logs what
it actually did, and that is the authoritative signal:

```bash
urnet-tools logs | grep -E '\[control\]|\[identity\]'
```

| Log line | Meaning |
| :--- | :--- |
| `⚙️ [control] set <key>=<v> (was <old>)` | Applied live. Nothing further needed. |
| `⚙️ [control] applied N queued override(s) ... : <keys>` | The provider was stopped when you ran the command. The change was queued and has just been merged at start. |
| `⚠️ [control] ... persisted but live apply failed ...` | Stored, and will take effect on the next restart, but the immediate part failed. |
| `❌ [control] set <key>=<v> rejected: ...` | Not applied at all. The message says why. |
| `🏷️ [identity] dashboard label changed: ... -> ...` | A `rename` or `show-ip` change reached the backend on a renewal. |

**No `[control]` line at all** means the provider never received the request.
Check that it is running and that its socket is bound:

```bash
urnet-tools status          # reports control socket liveness
urnet-tools providers --all # as root, to rule out a same-user collision
```

> [!NOTE]
> `profile` and `ramlogs` are set through the socket but need the restart that
> `urnet-tools` performs for you, because buffer sizing is fixed at startup and
> ramlogs is a live stdout redirect. Reads (`get`) are deliberately not logged,
> since `urnet-tools status` polls them on every invocation.

---

## 7. Claim and Wallet Messages

These come from `provider claim`, `provider wallet challenge`, `provider wallet set` and `provide --wallet`. None of them prints a token.

| Message | Meaning and fix |
|---------|-----------------|
| `claim needs the login of a client that served traffic: pass --store-client=<key> ...` | `provider claim` needs a credential. A node holds hundreds of identities, and only one that served traffic has a payout. Pass one of these: `--store-client=<key>` (the proxy address the identity was minted for, or `direct`), `--provider-jwt=<file>`, or `--legacy-coldkey=<coldkey_ss58>` for an epoch without a provider artifact. |
| `pass only one of --store-client, --provider-jwt and --legacy-coldkey` | Give exactly one credential flag. |
| `no client <addr> in <path> (N identities). The key is the proxy address the identity was minted for, or "direct"` | The store has no identity under that key. The address is printed, and `(user ***)` when the key carries a proxy user. Keys are in `~/.urnetwork/.client_jwts.json`. |
| `N identities in <path> share the address <addr>, one per proxy account. Pass the full key, the address then \x1f then the user, e.g. --store-client=$'<addr>\x1f<user>'` | Several proxy accounts at one gateway each hold an identity, so a bare address is ambiguous. Pass the full key as `--store-client=$'<addr>\x1f<user>'`. The address is printed without the user name. |
| ``the network jwt has expired; run `provider auth` again, then retry`` | `--legacy-coldkey` sends the network token, and it is past its expiry. Run `provider auth` and retry. |
| `claim: the platform refused: <message>` | The platform answered the claim with an error, for example `No claimable epoch.`. The command exits 1 with no stack trace. |
| `<source> does not name a client (is it the network token?) ...` | The token is the network token. Claim needs a client token. |
| `<source> has expired; let the provider renew it or pass a fresher --provider-jwt` | Start the provider so it renews the identity, or pass a newer token file. |
| `No claimable epoch.` | The platform's own answer: there is nothing to claim for that epoch with that client. Try another identity that served traffic, or another `--epoch`. |
| `subnet wallet not set: provider wallet set sends the unsigned network wallet request ...` | The unsigned request is refused by default, because the platform is moving to a signed wallet consent. Sign the consent once from your own computer with `provider wallet sign <coldkey>`. Then confirm with `provider wallet status` (see [Bittensor Quick Start](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Quick-Start)). A plain wallet link in the app or website is only a login proof and is not paid. The unsigned request (`--legacy-network-wallet`) is not paid either. `provide --wallet` prints this message and keeps providing. |
| `wallet challenge: the server returned no message to sign` | The challenge request answered without the text to sign, so nothing was signed. Retry. If it repeats, the fault is on the server side. |
| `wallet challenge: the message to sign is not the expected sign-in challenge; refusing to sign it` | The provider signs only the server's documented three-line sign-in challenge. A different message means the answer was not the expected shape, so nothing is signed. |
| `wallet challenge: the message to sign does not carry the issued challenge; refusing to sign it` | The text did not contain the challenge the server issued for this request. Signing it would prove nothing, so nothing is signed. |
| `seed file <path>: ...` | The 32-byte coldkey seed could not be used. It must be a regular file (not a symlink), mode 600, owned by the caller. |
| `use either --coldkey_seed_file or --message with --signature, not both` | Give exactly one way to prove the coldkey. |

`provider wallet challenge <coldkey_ss58>` prints the network-wallet consent statement so that it can be signed elsewhere (btcli) and sent back with `--message` and `--signature`. The seed then never has to be on the node. This is a consent, not a sign-in challenge. `provider wallet set` sends the proof.

`--legacy-network-wallet` is only a local CLI gate for the old unsigned request. It does not make the platform accept the request, the request is never paid, and standard operators should not use it.

### Hotkey, daemon and fleet messages

These come from the hotkey delegation, the claim daemons and the fleet group. Their pages carry the full behavior: [Bittensor hotkey delegation](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Hotkey-Delegation), [Bittensor claim daemons](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Claim-Daemons), [Bittensor fleet](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet).

| Message | Meaning and fix |
|---------|-----------------|
| `wallet consent: --wallet-from-epoch=<n> is far beyond the current epoch <m>; ...` | The explicit consent interval would leave epochs unpaid. Use the default window, or set `URNETWORK_WALLET_ALLOW_ODD_INTERVAL=1` to override deliberately. See [Wallet consent](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Operations). |
| `claim-daemon: <reason>; driving retained signed work only` | The v1 daemon's claim credential is missing or no longer accepted. Fix the token; new claims pause while already signed entries still finish. |
| `explicit durable-volume declaration and hash are required` | Pass `--durable-volumes` with `--durable-volumes-sha256`. Fleet mainnet writes and the claim daemons require a matching declaration. |
| `fleet status does not match the canonical manifest` | The chain differs from the manifest (a missing publish or binding, or a newer generation). Re-run the write, then status again. |
| `N of M authenticated operators do not adopt the head yet; ...` | The hotkey submission failed at the operator it resolved. Set the same message and signature again to retry. |
| `private seed file custody is unsupported on this platform` | Seed-bearing commands (`wallet hotkey`, the `fleet` writes) run on Linux or macOS only. |

---

## 8. Updater Image Verification and Process Dumpability

**Symptom**: An older `urnet-tools update` reports `read /proc/<pid>/exe: permission denied` or an unconfirmed update.

**Cause**: A provider started with the extender's Linux file capability can have an unreadable running image. From 35.6, the updater can ask the provider for its version over the control socket and checks the peer on Linux. From 35.7, it prints a plain explanation instead of the raw read error. An unverified socket reply still needs investigation. The notice alone does not mean the update failed.

**Fix**: Use the sysctl route instead of the file capability route.
1. Run `urnet-tools extender setup --route=sysctl` on an interactive terminal. Setup prints the recovery steps before it changes anything.
   - If `/etc/sysctl.d/99-urnetwork-extender.conf` existed, setup keeps its prior contents and mode at `/etc/sysctl.d/99-urnetwork-extender.conf.pre-urnetwork`. Sysctl does not read that name. Recovery restores it with `sudo mv /etc/sysctl.d/99-urnetwork-extender.conf.pre-urnetwork /etc/sysctl.d/99-urnetwork-extender.conf`. If setup created the drop-in, recovery removes it instead.
   - When the prior live value is known, recovery also runs `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=<prior value>`. If it is unknown, recovery prints `sysctl net.ipv4.ip_unprivileged_port_start` and asks you to set the value of your distribution (usually 1024). It never guesses.
   - Setup counts the route as configured only when the live value is at most 443 and a configuration file persists it.

   For a manual setup, record the live value first. If the drop-in exists, preserve it with `sudo cp -p /etc/sysctl.d/99-urnetwork-extender.conf /etc/sysctl.d/99-urnetwork-extender.conf.pre-urnetwork` before you run the commands below. Do not overwrite a backup that already exists.
   ```sh
   cat /proc/sys/net/ipv4/ip_unprivileged_port_start
   echo 'net.ipv4.ip_unprivileged_port_start=443' | sudo tee /etc/sysctl.d/99-urnetwork-extender.conf
   sudo sysctl --system
   ```
   To undo a manual change:
   - Restore the saved drop-in with `sudo mv /etc/sysctl.d/99-urnetwork-extender.conf.pre-urnetwork /etc/sysctl.d/99-urnetwork-extender.conf` if one existed. Otherwise remove the new drop-in.
   - Restore the live value you recorded with `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=<recorded value>`.
   - If you did not record it, check `sysctl net.ipv4.ip_unprivileged_port_start` and set the value of your distribution. Do not assume 1024.
   - `sysctl --system` alone does not restore the old live value after you remove the file.
2. Check `getcap -n <path-to-provider-binary>` first. If the bind capability is its only file capability, remove it with `sudo setcap -r <path-to-provider-binary>`. That command removes *all* file capabilities. If others are present, keep them and remove the bind capability by hand instead of running `-r`.
3. Restart or hand off the provider. Removing a file capability does not change an already-running process.

**Updating from 35.5**: Run `urnet-tools self-update` before `urnet-tools update` to avoid the old tool's possible false failure. The update from 35.6 to 35.7 uses the old order, but 35.6 already has the socket check.

The sysctl route changes a system-wide setting. It lets any local user bind ports 443 and above. Other process restrictions can still make an image unreadable.
