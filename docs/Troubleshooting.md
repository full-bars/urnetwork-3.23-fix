# Troubleshooting Guide

Start with the symptom you see. Each entry says how to confirm the problem, how to fix it, and what to collect if you need help.

> [!NOTE]
> On Docker, run the `urnet-tools` commands inside the container with `docker exec -it <container> urnet-tools <command>`, or from the host with `urnet-docker <command> --unit <name>`.

> [!WARNING]
> Some fixes below restart the provider or remove proxies. Those commands are marked. A restart also destroys the evidence of a stuck or slow provider, so [capture diagnostics](#a-provider-is-stuck-slow-or-uses-too-much-memory) first.

## Proxies show held by the platform

The platform has reached its limit on concurrent clients, and these identities retry at the times shown in status.

`urnet-tools status` and `top` also count why they are held: failed network checks, reliability, or unknown. `urnet-tools proxy doctor` lists each held proxy with its cause, check status and next check time, and tests held proxies through the proxy itself (TCP connect, SOCKS5 handshake and auth, DNS through the proxy, three small HTTP GETs with timing) so it says which step failed. For failed network checks, confirm that the proxy passes normal web traffic and that no firewall or DNS filter blocks it.

## Symptom index

| What you see | Go to |
| :--- | :--- |
| The provider stops when you log out | [The provider stops when you log out](#the-provider-stops-when-you-log-out) |
| `code=killed, signal=PIPE` and the unit stays inactive | [The provider stopped after SIGPIPE](#the-provider-stopped-after-sigpipe) |
| A `FATAL [exit <code>]: ...` line, or a non-zero exit code | [Exit codes](#exit-codes) |
| The container keeps exiting | [A container exits](#a-container-exits) |
| Exit `12`, `13`, `15` or `78`, or the auth code fails | [Login and auth](#login-and-auth) |
| `[t]auth error ... = Timeout.` or `[contract]oob err` lines | [Platform timeouts and contract errors](#platform-timeouts-and-contract-errors) |
| Proxies are dead, degraded or never come up | [Proxies](#proxies) |
| The log is very large, or grows too fast | [The log is too noisy](#the-log-is-too-noisy) |
| `[health][backend] ... no good backend request` | [The log is too noisy](#the-log-is-too-noisy) |
| `connect: could not pin the socket ...` on Windows or macOS | [Egress interface pin failures](#egress-interface-pin-failures) |
| No IPv6 inside a container | [Network and IPv6](#network-and-ipv6) |
| A client cannot reach an address next to the provider | [A destination next to the provider is refused](#a-destination-next-to-the-provider-is-refused) |
| `urnet-tools hotswap` restarts instead of handing off | [HotSwap declines on an existing node](#hotswap-declines-on-an-existing-node) |
| Lifetime totals or unique client counts look wrong | [Lifetime totals and unique client counts](#lifetime-totals-and-unique-client-counts) |
| `urnet-tools update` reports `read /proc/<pid>/exe: permission denied` | [Updater image verification and process dumpability](#updater-image-verification-and-process-dumpability) |
| `urnet-tools set` succeeds but nothing changes | [Confirming a settings change](#confirming-a-settings-change) |
| `status` shows a PID but no control socket | [Confirming a settings change](#confirming-a-settings-change) |
| `status` warns that queued overrides were rejected | [Confirming a settings change](#confirming-a-settings-change) |
| `[proxy][udp] ... tcp only, no udp` | [Proxies](#proxies) |
| `urnet-tools providers` lists the same provider twice | [Duplicate providers in the list](#duplicate-providers-in-the-list) |
| High memory, OOM kills, swap, a pegged CPU | [Memory, CPU and disk](#memory-cpu-and-disk) |
| A `[proxy][resources]` warning, or `low memory headroom` | [Resource warnings at startup](#resource-warnings-at-startup) |
| `last restart: unclean` after a plain restart | [A plain restart reads unclean](#a-plain-restart-reads-unclean) |
| `No space left on device` | [Memory, CPU and disk](#disk-space) |
| A claim or wallet command fails | [Claim and wallet messages](#claim-and-wallet-messages) |
| The extender does not work | [Extender](#extender) |
| A metrics target or dashboard is down | [Other guides with troubleshooting sections](#other-guides-with-troubleshooting-sections) |

## Before you ask for help

Collect these and share them in a private channel:

1. `urnet-tools status`
2. The last provider log lines. Run `urnet-tools logs` when RAM logs are on. Otherwise use `journalctl --user -u urnetwork -n 200` for a systemd user unit (drop `--user` for a system unit) or `docker logs --tail 200 <container>`.
3. For a slow, stuck or memory-hungry provider, a diagnostic bundle from `urnet-tools diag` (see [Diagnostics](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Diagnostics)).

> [!CAUTION]
> Never share the token file `~/.urnetwork/jwt`, `~/.urnetwork/.client_jwts.json`, auth codes or passwords. A diagnostic bundle can also contain session tokens, so review it before you share it.

The meaning of most log lines is in the [log reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md).

---

## Install and service

### The provider stops when you log out

A provider that runs as a systemd user unit stops when the account logs out, unless lingering is on for that user. Check it, replacing `USER` with the service owner (this includes a dedicated user created by the installer):

```sh
loginctl show-user USER -p Linger --value
```

`no` means the provider stops at logout. Turn lingering on:

```sh
loginctl enable-linger USER        # often works without a password for your own account
sudo loginctl enable-linger USER   # where the first one is refused
```

`urnet-tools status` prints a warning for this, and `urnet-tools top` shows a banner while lingering is off. Click the banner or press `L` and answer Yes. Top shows the command it will run, tries it as your user first, asks for the sudo password on the terminal when it has to, and checks again before it reports success.

### The provider stopped after SIGPIPE

**Symptom:** `systemctl --user status urnetwork.service` shows `code=killed, signal=PIPE` and the provider stays inactive. systemd may have treated the signal as a clean exit.

**Fix:**

1. Start the provider with `urnet-tools start`.
2. Run `urnet-tools update` to set the restart setting on an existing systemd unit. This step does not restart the provider.
3. Read the warnings it prints. A `RestartPreventExitStatus` setting, or a later override that resets `RestartForceExitStatus`, can still block recovery after the managed drop-in is written.

### The provider will not start

1. Run `urnet-tools status` and read any error it prints.
2. Look for a `FATAL [exit <code>]` line in the log and find the code in [Exit codes](#exit-codes).
3. On Linux, the installer can be run again. It is the same command as the first install:

```sh
curl -fSsL https://dl.fullbars.xyz/install.sh | sh
```

For FreeBSD, OpenBSD and OpenRC hosts, see the platform pages: [FreeBSD](https://github.com/full-bars/urnetwork-3.23-fix/wiki/FreeBSD), [OpenBSD](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenBSD) and [OpenRC](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenRC).

### Duplicate providers in the list

Since v3.23.0-fix.31.2, `urnet-tools providers` and `urnet-tools providers --all` remove duplicates by binary path and user. If you still see the same provider twice after an upgrade, run the installer again (command above) to refresh the registration.

---

## Exit codes

Every non-zero exit of the provider binary prints a `FATAL [exit <code>]: ...` line. It goes to stderr (so you see it in `docker logs` and the journal) and is written straight to the RAM log file `/dev/shm/urnetwork.log` (so you see it in `urnet-tools logs`). The message says what failed.

```sh
docker inspect <container> --format '{{.State.ExitCode}}'   # Docker
systemctl --user status urnetwork.service                   # systemd user unit
```

Exit `0` is a clean shutdown, for example after SIGTERM or a manual stop.

### Login (`auth`)

| Code | Meaning |
| :--- | :--- |
| 10 | The home directory could not be found, so there is nowhere to store the token. |
| 11 | The login request failed. A network error stopped it from reaching the API. |
| 12 | The API rejected the credentials. The email or password is wrong. |
| 13 | Verification is required. Finish the account setup in the app or on the web first. |
| 14 | The auth code request failed. A network error stopped it, or the code could not be read from stdin. |
| 15 | The auth code was rejected. It is expired, already used or invalid. Auth codes work only once. |
| 16 | The `~/.urnetwork` directory could not be created. |
| 17 | The token could not be written to `~/.urnetwork/jwt`. Check the permissions and free space. |

### Provider runtime (`provide`)

| Code | Meaning |
| :--- | :--- |
| 20 | The proxy file given with `--proxy_file` cannot be read, or the proxy lock could not be taken. Check the path and the file permissions. |
| 21 | The proxy file has no valid lines. The expected format is one `ip:port:user:pass` per line. |
| 75 | A planned restart, or a rejected network sign-in. See [Exit 75](#exit-75). |
| 78 | The token is expired at start and no saved proxy identity can run, so nothing can run. The container start script deletes the stale token and signs in again. A provider that is already running does not exit for this. See [Login and auth](#login-and-auth). |

### `logs`

| Code | Meaning |
| :--- | :--- |
| 40 | No RAM log file at `/dev/shm/urnetwork.log`. Check that `URNETWORK_RAMLOGS=1` is set, or read the journal or `docker logs` instead. |

### `proxy refresh`

| Code | Meaning |
| :--- | :--- |
| 50 | `proxy.state` could not be read. The provider may not have started yet. |
| 51 | The provider is not running. |
| 52 | The provider has not run long enough. Proxies need 8 to 12 hours to warm up. `--force` overrides this. |
| 53 | The proxy lock could not be taken. Another proxy operation is running. |
| 54 | The proxy source file could not be read. |
| 55 | The reload trigger path could not be found. |
| 56 | The reload trigger could not be written. |

### `proxy remove-dead`

| Code | Meaning |
| :--- | :--- |
| 60 | The provider is not running. |
| 61 | The provider has run for less than 65 minutes, so dead proxies are not confirmed yet. |
| 62 | The proxy list could not be updated. The message says why. |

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

`provider proxy paste` exits 80 when it cannot open the file given with `--file`, 81 when its temporary file cannot be created or written, and 82 when it cannot find its own executable path.

Exit 75 never comes from a one-shot proxy command. It is reserved for the provider runtime. See [Exit 75](#exit-75).

### Exit 75

Exit 75 has two causes. Read the exit log line before you act.

- **A planned restart.** The swap-thrash watchdog, or the liveness watchdog when the process made no progress, asked for it. It is not a crash. Under systemd with `Restart=on-failure` the unit restarts the provider. In a container the start script restarts it after 5 seconds. The token is left alone. A one-shot `thrash_exit.<pid>` file beside `thrash_cap.json` marks a planned restart. See [Swap-thrash watchdog](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration#swap-thrash-watchdog).
- **A rejected network sign-in** that was set aside for a fresh sign-in. Check `USER_AUTH` and `PASSWORD`, or `URNETWORK_AUTH_CODE`, before you touch the token.

`provide --all-operators` names the cause it saw in the operator log.

---

## Containers

### A container exits

1. Get the exit code: `docker inspect <container> --format '{{.State.ExitCode}}'`.
2. Find it in [Exit codes](#exit-codes).
3. Read the log. Run `docker exec <container> logs` when RAM logs are on. If it prints `RAMLOGS are not enabled`, run `docker logs <container>` instead.
4. Exit 78: the start script already tried to sign in again. Check that `USER_AUTH` and `PASSWORD`, or `URNETWORK_AUTH_CODE`, are set correctly.
5. Exit 1 after three crashes in a row: the container keeps its login. Set a restart policy such as `--restart unless-stopped`, so Docker starts the container again.
6. Any other code points to a configuration or environment problem. The `FATAL` message names it.

### The log says the state folder will be lost

At start the provider warns when its state folder does not outlive the container or the machine. The warning names the cause, for example `This device's identity is lost with its container`. Keep your `/root/.urnetwork` volume. A new container with no volume registers a new device.

More container setup help is in [Docker Deployment](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Docker-Deployment).

---

## Login and auth

| What you see | Fix |
| :--- | :--- |
| Exit 12 | Check the email and password in `USER_AUTH` and `PASSWORD`. |
| Exit 13 | Finish the account setup in the app or on the web, then start again. |
| Exit 15, or the auth code fails | Auth codes work only once and expire. Create a new one in the app or on the web. In Docker, mount `/root/.urnetwork` as a persistent volume, so a restart reuses the saved token and does not need the code again. |
| Exit 78 again and again in a container | The saved token is not kept between restarts. Mount `/root/.urnetwork` as a persistent volume and check the credentials in the environment. |
| `[auth] account token expired` in the log | Sign in again as the user that runs the provider: `urnetwork auth -f`. Do not restart. Parked proxies pick the new token up within a minute. Proxies with a valid saved identity keep running, but cannot renew it until you sign in. In Docker with `USER_AUTH` and `PASSWORD`, the container signs in again by itself within about 10 minutes. With an auth code, create a new code and recreate the container. |
| A command says you are not logged in | The token in `~/.urnetwork/jwt` belongs to one user. Run the command as the user that runs the provider. |

To check that a token exists without printing it:

```sh
test -s ~/.urnetwork/jwt && echo present
```

---

## The log is too noisy

On a host with many proxies, most log bytes are `[net][s]select`, `[contract]` and pool lines.

1. Run `urnet-tools set log-level quiet`. The change is live. No restart is needed.
2. Watch the `[health][backend]` line. It comes every 5 minutes.
3. To get all lines back, run `urnet-tools set log-level normal`.

Errors, warnings and state changes still show. We do not recommend `quiet` while you are troubleshooting. It hides lines that can help find the problem. To check one proxy in detail, use `normal` for a short time.

The `[health][backend]` warning when a proxy stops reaching the backend shows at both log levels. At `normal` it comes at most once every 5 minutes.

If you see `[health][backend] ... no good backend request`, the named proxy failed 3 or more requests in 5 minutes and none worked. Read the error at the end of the line:

- `HTTP 401` or `403`: the platform refused the proxy's identity.
- `HTTP 429`: the platform is rate limiting.
- `HTTP 5xx` or `Timeout`: a platform or proxy problem. If many proxies fail at once, the platform is the likely cause.
- A proxy dial error: check that proxy with `urnet-tools proxy health`.

See the [log reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md) for each hidden line and its replacement.

## Platform timeouts and contract errors

These lines come from the provider's connection to the platform. They are explained in full in the [log reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md).

| Log line | Meaning | What to do |
| :--- | :--- | :--- |
| `[t]auth error <id> (<mode>) = Timeout. (N suppressed)` | A transport could not sign in to the platform in time. `N` counts more failures since the last line. | Seeing it now and then is normal. If it runs for many minutes, the platform is likely having problems. Run `urnet-tools status` and wait. The provider retries by itself. |
| `[contract]oob err = Timeout.; backing off create contract OOB requests for 1m0s` | A contract request timed out. The provider pauses new contract requests for a minute. | Open sessions are not affected. If it lasts for many minutes on a healthy network, check for CPU starvation (see [CPU starvation](#cpu-starvation)). |
| `... exit could not create contract.` | A session ended because no contract was issued. | Expected during a contract backoff. It also shows that clients are trying to use this provider. |

Check the self-heal state with `urnet-tools self-heal status`.

---

## Proxies

| What you see | How to confirm | Fix |
| :--- | :--- | :--- |
| Proxies are marked `DEAD` or `DROPPED` | `urnet-tools proxy health` (read only) | Fix or replace the failing proxies. To drop them, run `urnet-tools proxy remove-dead`. |
| No traffic flows | `urnet-tools proxy traffic` (read only) | See the [proxy problems table](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Advanced-Guide#-troubleshooting) and the [log reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md) for `[proxy]` lines. |
| Proxies are missing or earn nothing | `urnet-tools proxy doctor`. It changes no setting and stops no proxy. In a terminal it may ask the platform about idle proxies, and it tests held proxies through them (sampled, about 3 KB each; `--test-all` for every one). Use `--dry-run` to skip both, or `--json` to skip the platform questions. | Follow the verdict and its next step. Exit code 0 means no warnings, 2 means warnings, 1 means the state could not be read. |
| `proxy refresh` exits with 52 | The provider has run for less than 8 hours. | Wait, or run `urnet-tools proxy refresh --force`. |
| `[proxy][udp] ... tcp only, no udp` | The line names the cause and when the proxy is checked again. | The proxy still serves TCP. If one proxy repeats the line for hours, ask the proxy seller for SOCKS5 UDP ASSOCIATE support, or replace it. |

> [!WARNING]
> `urnet-tools proxy remove-dead` removes proxies from your proxy source file and reloads the list. It asks before it removes each group. `urnet-tools proxy refresh --force` reloads the proxy list before the warmup is over.

Adding and managing proxies is covered in [Adding Proxies](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Adding-Proxies) and [Proxy Management](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Proxy-Management).

---

## Network and IPv6

### The direct connection is offline

The platform may be down, so wait a few minutes first. Then check your internet connection, firewall and system clock. Look at the proxy count separately. Working proxy slots can still carry traffic.

- **No usable platform address over encrypted DNS.** Try `urnet-tools set dns-servers https://<ip>/dns-query` with a service you trust. It sees your public address and the names you ask for. Built-in services may also be asked. If your network blocks encrypted DNS, `urnet-tools set connection-region off` allows plain DNS again. Your network can then read the platform names you look up.
- **Sign-in failed.** If you trust a relay, `urnet-tools set connection-recovery on` lets it carry sign-in and API requests. It sees your public address and the platform. HTTPS protects your login. Your network can see both direct and relay attempts. They can overlap.
- **No relay is known.** Use a trusted list with `urnet-tools set extender-seed-mirrors <url>`. This separately permits list requests even with recovery off. The list service sees your address and request.
- **`provider auth` gets no answer.** The command prints the same kind of steps. It never uses a relay. If the platform is blocked, sign in from another network you trust.
- **Sign-in worked but traffic is down.** Wait a few minutes. Then check firewall rules or try another network you trust. That network sees the platform address and may see its name. A sign-in relay cannot fix this.

### The log says secure DNS keeps failing

`[doh]secure DNS keeps failing` means that no DoH server responded for 5 names in a row, and plain DNS answered them. The network can read and change plain DNS. The provider keeps running.

- Check that the host can reach port 443 of `1.1.1.1` or `9.9.9.10`.
- Keep the backup servers on (`urnet-tools set dns-backup on`).
- In China, Kazakhstan or Russia, set the connection region (`urnet-tools set connection-region <cn|kz|ru>`). It does not hide the provider. See [Configuration](Configuration).
- In Iran: in tests from Iran in December 2026, the built-in encrypted DNS servers did not answer. With this region set, the provider may not find URnetwork. Leave the region off unless you have an encrypted DNS server that works from Iran. To add one, use its IP address, for example: urnet-tools set dns-servers https://192.0.2.10/dns-query (put your server's address in place of 192.0.2.10; its certificate must cover that address). With the region off, the provider can fall back to plain DNS, which your network can read.
- Name a server that works on your network with `urnet-tools set dns-servers <list>`.
- Watch `urnet_doh_plain_dns_fallback_total` to see if it still rises.

Docker bridges provide only IPv4 by default, so a container runs IPv4-only unless you use host networking or set up an IPv6 network. See [Docker IPv6](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Docker-Deployment#ipv6) and [Dual-Stack and IPv6 Support](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Dual-Stack).

### A warning says dns_backup setting could not be read

The saved `dns_backup` setting cannot be read. The provider and `urnet-tools` then use the default, `on`. Queued overrides still apply. Set the value again with `urnet-tools set dns-backup on` or `urnet-tools set dns-backup off`.

### Connections fail since the Chrome TLS hello became the default

New connections present a Chrome TLS hello. A proxy, firewall or middlebox that mishandles a large hello can refuse it. Run `urnet-tools status` and read the `tls hello` row to see the mode in force. To return to Go's own hello without a restart, run `urnet-tools set tls-hello go`. Open connections keep the hello they made, and new ones follow the change. Setting `URNETWORK_TLS_HELLO=go` in the provider's environment also works, but it is read at startup, so restart the provider afterwards. A stored `tls-hello` setting wins over the environment value.


### The platform server check fails

`urnet-tools status` shows `platform-auth: ... FAILED` and the log has `[platform-auth] check failed`. With the `default` setting nothing is refused, and the provider works as before. With `on` the failed connections are refused. Run `urnet-tools set platform-auth default` to accept them again. The reason `unavailable` means that no proof came back, for example through a server front that ends TLS itself. The reasons `expired` and `not_yet_valid` usually mean that the host clock is wrong.

### Egress interface pin failures

The provider has no setting that selects an egress interface. An embedding application can set one, and then a dial fails when the socket cannot be pinned.

**Windows:** the provider checks the socket's actual family, so an IPv4 pin cannot hide a failed IPv6 pin. When the IPv4 option works and the IPv6 pin fails, the dial fails with `connect: could not pin the socket's ipv6 traffic to the egress interface (v4=<i> v6=<i>)` and does not fall back to an unpinned route. When neither family can be pinned, the error is `connect: could not pin the socket to the egress interface (v4=<i> v6=<i>)`. The related `connect: could not read the socket family` error also fails the dial. Check that the selected interface still exists and supports both families.

**macOS:** a configured egress index can produce `connect: could not pin the socket to the macOS egress interface (v4=<i> v6=<i>)`. Check the selected interface and which address families it supports.

These platform paths were read from the code. They were not tested on a Windows or macOS host.

### A destination next to the provider is refused

The provider refuses traffic from remote clients to its own addresses. This keeps other networks off the host's own network. A refusal drops the packet with the reason `provider-local`. It does not report the client for abuse.

The rule covers these destinations:

- Each public IPv4 interface address of the host.
- The whole IPv4 interface subnet, when it is `/28` or narrower. A wider public subnet is a shared segment, so a neighbor on it stays reachable.
- The `/56` around each public IPv6 interface address. The width is never narrower than the `/64`. An interface prefix that is wider than `/56` is kept as reported, down to `/48`.
- The public addresses that the platform sees for the provider (including `URNETWORK_PUBLIC_IP`), and the service anycast addresses.

An address outside these ranges is not refused. Traffic in `Network` mode (a user's own devices) bypasses the rule, and the client role has no rule.

Until the first read of the interface addresses succeeds, the rule allows public destinations. The provider logs `[security]provider local addresses unreadable` once while the read fails, and `[security]provider local addresses readable again` when it recovers. Neither line names an address. See the [log reference](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Log-Message-Reference) and [Configuration](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration) for the full rule.

---

## Updates and restarts

### HotSwap declines on an existing node

**Symptom:** `urnet-tools hotswap`, or `urnet-tools update` on a release with HotSwap, restarts the provider instead of handing off with no downtime. The update prints `hotswap trigger unavailable (...); falling back to service restart`.

**Cause:** the handoff needs a `Type=notify` systemd unit. Fresh installs from v3.23.0-fix.35.6 write `Type=notify` with `NotifyAccess=all` for new installs and reinstalls. A node installed before that release can still have a `Type=simple` unit. `urnet-tools update` converts the unit to `Type=notify` once the binary it installs can signal readiness (v3.23.0-fix.31.0 or newer). That first update is a normal restart. Later updates hotswap.

> [!WARNING]
> Releases up to and including v3.23.0-fix.32.0 skipped this conversion for units with no `Type=` line. Those nodes stay on restart-only updates until they update to a newer release.

**Confirm** (read only):

```sh
systemctl --user show urnetwork.service -p Type,NotifyAccess   # drop --user for a system unit
```

**Fix:** run `urnet-tools update` on a current release. The first update converts the unit and restarts once. See [HotSwap](https://github.com/full-bars/urnetwork-3.23-fix/wiki/HotSwap#which-update-hotswaps).

| Message | What to do |
| :--- | :--- |
| `note: ... is Type=simple but its unit file cannot be migrated automatically ...` | A file you control sets `Type=`. Set `Type=notify` and `NotifyAccess=all` there, then run `systemctl daemon-reload`. |
| `zero-downtime hotswap unavailable: the running provider was started before its systemd unit became Type=notify ...` | The unit was converted, but the provider has not restarted since. This update restarts it, and later updates hotswap. |

An update that restarts instead of handing off can report the `low_memory` outcome. A hotswap keeps the old and new provider resident while the old one drains, so the box must have at least 1.1 times the running provider's memory before the handoff is attempted. On a small box the update falls back to a plain restart.

For hot restart problems, see [Hot Restart troubleshooting](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Hot-Restart#troubleshooting).

### A plain restart reads unclean

**Symptom:** `urnet-tools status` shows `last restart: unclean` after a plain `systemctl restart`. A real crash reads the same.

This is a known limitation of v3.23.0-fix.32.8 and later. The clean-shutdown marker is consumed when it is read, so a real crash is never mislabeled clean, and a plain restart is mislabeled unclean. An in-place `urnet-tools update` reads `update`. Telling a plain restart from a crash is tracked in [issue 707](https://github.com/full-bars/urnetwork-3.23-fix/issues/707).

On a build older than v3.23.0-fix.32.8, an ordinary upgrade could also read `unclean`. That was fixed in v3.23.0-fix.32.8: a version change now reads `update`.

### Updater image verification and process dumpability

**Symptom:** An older `urnet-tools update` reports `read /proc/<pid>/exe: permission denied` or an unconfirmed update.

**Cause:** A provider started with the extender's Linux file capability can have an unreadable running image. From v3.23.0-fix.35.6, the updater can ask the provider for its version over the control socket and checks the peer on Linux. From v3.23.0-fix.35.7, it prints a plain explanation instead of the raw read error. An unverified socket reply still needs investigation. The notice alone does not mean the update failed.

**Fix**: Use the sysctl route instead of the file capability route.

1. Run `urnet-tools extender setup`. It uses the sysctl route, prints the undo command before it changes anything and removes the leftover capability.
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

**Updating from v3.23.0-fix.35.5**: Run `urnet-tools self-update` before `urnet-tools update` to avoid the old tool's possible false failure. The update from 35.6 to 35.7 uses the old order, but 35.6 already has the socket check.

The sysctl route changes a system-wide setting. It lets any local user bind ports 443 and above. Other process restrictions can still make an image unreadable.

### Confirming a settings change

**Symptom:** `urnet-tools set <key> <value>` reports success, but the provider does not seem to use the new value.

The command's exit code only says that the request was accepted. The provider log says what it did:

```sh
urnet-tools logs | grep -E '\[control\]|\[identity\]'
```

| Log line | Meaning |
| :--- | :--- |
| `⚙️ [control] set <key>=<v> (was <old>)` | Applied live. Nothing more to do. |
| `⚙️ [control] applied N queued override(s) from <file>: <keys>` | The provider was stopped when you ran the command. The change was queued and applied when it started (the file is the claimed queue file it came from). |
| `⚠️ [control] ... persisted but live apply failed ...` | Saved, and it takes effect on the next restart. The live part failed. |
| `❌ [control] set <key>=<v> rejected: ...` | Not applied. The message says why. |
| `❌ [control] set <key>=<v> refused: ...` (also `clear` and `audit`) | Not applied, because the provider could not first apply the queued changes. Check the permissions of the state directory, then run the command again. |
| `[control] rejected queued override (...)` | A command queued while the provider was stopped was not accepted. It is saved in `pending_overrides.rejected.json` with the reason, and `urnet-tools status` shows a warning. Fix the value and set it again. |
| `[control] ..., leaving <file> in place for inspection` | A queued file could not be proven applied, so later queued changes wait. This can follow a power loss. Read the file, delete it, and set any missing value again. |
| `🏷️ [identity] dashboard label changed: ... -> ...` | A `rename` or `show-ip` change reached the platform. |

**No `[control]` line at all** means the provider never got the request. Check that it runs and that its control socket is up. The socket is the sign of life. A PID alone is not enough.

```sh
urnet-tools status            # reports whether the control socket answers
urnet-tools providers --all   # as root, to find a second provider for the same user
```

If `status` shows a PID but no socket, look in the log for the control socket bind lines. A line about a live listener means another process holds the socket, and the provider binds it once that process exits. Other bind errors name the step that failed. See the control socket bind section of the [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Log-Message-Reference).

> [!NOTE]
> `profile` and `ramlogs` are set through the socket but need a restart, which `urnet-tools` does for you. Reads with `get` are not logged.

### Lifetime totals and unique client counts

`urnet-tools top` shows saved lifetime totals and unique client counts. The provider saves them in `~/.urnetwork/lifetime_metrics.json`. These cases look wrong but are normal:

- **Lifetime moved reads lower than lifetime billable after an update.** An older build saved only billable bytes. The lifetime moved total starts at zero and grows with new traffic.
- **The 1 hour and 24 hour client counts are empty after a restart.** The provider keeps client IDs in memory only. It drops an ID 24 hours after its last packet, and it never writes IDs to disk.
- **`uniq all` counts a client again.** This happens when the client's traffic spans a restart, an update or a hot swap, or when the client comes back after 24 hours without traffic.

To restore a lower lifetime store from a backup, stop every provider process first. A running process writes back the totals it already committed.

To clear the totals, press `m` in `urnet-tools top`, select a reset row, press `Enter`, then press uppercase `R`. A reset is recorded in the audit log.

An older build from the main branch kept a record of each client in `~/.urnetwork/client_identities.json`. This build removes that file at startup, or later if an older process writes it again, and logs `[clients] removed client_identities.json`. See [urnet-tools](https://github.com/full-bars/urnetwork-3.23-fix/wiki/urnet-tools-go#lifetime-totals-and-unique-clients) for the dashboard rows.

---

## Memory, CPU and disk

### A provider is stuck, slow or uses too much memory

Capture evidence before you restart anything. `urnet-tools diag` writes a plain `summary.txt`, logs and host facts without a restart. Add `--profile` for heap, goroutine and CPU profiles. See [Diagnostics](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Diagnostics).

Loopback profiling is also on by default at `127.0.0.1:6060`. These reads run on the host and change nothing:

```sh
# goroutines grouped by stack, the cheap first look
curl -s 127.0.0.1:6060/debug/pprof/goroutine?debug=1 | head -40
# where OS threads were created
curl -s 127.0.0.1:6060/debug/pprof/threadcreate?debug=1 | head -40
# the heap
curl -s 127.0.0.1:6060/debug/pprof/heap?debug=1 | head -40
# the OS thread count of the provider (systemd user unit)
ls /proc/$(systemctl --user show urnetwork -p MainPID --value)/task | wc -l
```

`goroutine?debug=2` prints every goroutine. On a host with tens of thousands of goroutines it costs memory and a short pause, so start with `debug=1`. The listener answers on loopback only, so any local user can read it. `urnet-tools set pprof off` turns it off and `urnet-tools set pprof 127.0.0.1:7000` moves it. If the port is taken, for example by a hotswap parent that is still draining, the log names the port until it is free.

### Resource warnings at startup

**Symptom:** a `[proxy][resources]` line at startup, or `[proxy][resources] low memory headroom` while the provider runs.

The startup check compares the memory limits with an estimate of what the proxy pool needs. It reports a mismatch once and never changes the limits.

| Log line | Meaning |
| :--- | :--- |
| `[proxy][resources] warning: GOMEMLIMIT=... MiB is below the ~... MiB of heap this pool of ... proxies is expected to need ...` | The Go heap limit is short for the pool, so the runtime spends CPU on garbage collection. Raise the limit, or lower the pool. |
| `[proxy][resources] warning: this pool of ... proxies is expected to need about ... MiB of memory but this box gives the provider about ... MiB ...` | The whole process may not fit. Expect swapping and stalls. Lower the pool or move the provider to a larger box. |
| `[proxy][resources] effective RAM ceiling ... MiB (...)` | The RAM ceiling the provider tunes itself against, and which limit set it. Informational. |
| `[proxy][resources] low memory headroom: ... MiB available, below ... MiB ...` | The box is short of memory while running. Connected clients drive memory, so this can happen with no change in the proxy count. |

Lower the pool with `urnet-tools proxy trim <N>`. Read the provider's own decisions with `urnet-tools autopilot log`. To let the provider cap itself after a kill, run `urnet-tools set oom-cap on`. The default is `shadow`, which logs only.

### Memory growth and OOM kills

**Likely cause:** many proxies on a host without a memory profile.

**Fix:** set `URNETWORK_PROFILE=auto` or `eco` (or run `urnet-tools profile eco`, which restarts the provider), and turn on self-heal with `URNETWORK_SELF_HEAL=1` or `urnet-tools self-heal on`. If it still runs out of memory, run fewer proxies on that host. See [High-Volume Performance Tuning](https://github.com/full-bars/urnetwork-3.23-fix/wiki/High-Volume-Performance-Tuning) and the [swap-thrash watchdog](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration#swap-thrash-watchdog).

### CPU starvation

A pegged CPU delays the provider's signalling and shows up as frequent `Timeout` errors on a stable network. If you limit the container with `--cpus`, give it enough CPU for the size of your proxy list.

### Disk space

**Symptom:** `No space left on device` errors.

**Fix:** turn on Docker log rotation (`--log-opt max-size=10m --log-opt max-file=3`) or RAM logs (`URNETWORK_RAMLOGS=1`), which write the log to `/dev/shm` instead of the disk.

---

## Claim and wallet messages

These come from `provider claim`, `provider wallet challenge`, `provider wallet set` and `provide --wallet`. None of them prints a token.

| Message | Meaning and fix |
| :--- | :--- |
| `claim needs the login of a client that served traffic: pass --store-client=<key> ...` | `provider claim` needs a credential. A node holds many identities and only one that served traffic has a payout. Pass `--store-client=<key>` (the proxy address the identity was made for, or `direct`), `--provider-jwt=<file>`, or `--legacy-coldkey=<coldkey_ss58>` for an epoch without a provider artifact. |
| `pass only one of --store-client, --provider-jwt and --legacy-coldkey` | Give exactly one credential flag. |
| `no client "<key>" in <path> (N identities) ...` | The store has no identity under that key. The keys are in `~/.urnetwork/.client_jwts.json`. |
| `N identities in <path> share the address "<addr>" ...` | Several proxy accounts at one gateway each hold an identity, so a bare address is ambiguous. Pass the full key as `--store-client=$'<addr>\x1f<user>'`. |
| ``the network jwt has expired; run `provider auth` again, then retry`` | `--legacy-coldkey` sends the network token, and it has expired. Run `provider auth` and try again. |
| `claim: the platform refused: <message>` | The platform answered with an error, for example `No claimable epoch.`. The command exits 1. |
| `<source> does not name a client (is it the network token?) ...` | This is the network token. Claim needs a client token. |
| `<source> has expired; let the provider renew it or pass a fresher --provider-jwt` | Start the provider so it renews the identity, or pass a newer token file. |
| `claim for epoch N is not open yet.` | The epoch is not final. The lines below it give the finalize block and an estimated date. Run the command again after that date. |
| `No claimable epoch.` | There is nothing to claim for that epoch with that client. Try another identity that served traffic, or another `--epoch`. |
| `subnet wallet not set: provider wallet set sends the unsigned network wallet request ...` | The unsigned request is refused by default, because the platform is moving to a signed wallet consent. Sign the consent with `provider wallet sign <coldkey>` on your own computer, then check it with `provider wallet status`. A plain "connect wallet" in the app or on the website is only a login proof and is not paid. The unsigned `--legacy-network-wallet` request is not paid either. `provide --wallet` prints this message and keeps providing. |
| `wallet challenge: the server returned no message to sign` | The challenge request answered without the text to sign, so nothing was signed. Retry. If it repeats, the fault is on the server side. |
| `wallet challenge: the message to sign is not the expected sign-in challenge; refusing to sign it` | The provider signs only the server's documented three-line sign-in challenge, whose challenge line may name the operator (`Challenge: <token> for <operator domain>`). No current command signs a sign-in challenge. A different message means the answer was not the expected shape, so nothing is signed. |
| `wallet challenge: the message to sign does not carry the issued challenge; refusing to sign it` | The text did not contain the challenge the server issued for this request. Signing it would prove nothing, so nothing is signed. |
| `hotkey seed file <path>: ...`, or `coldkey seed file <path>: ...` | The seed file could not be used. It must be a regular file (not a symlink), mode 600, owned by the caller. |
| `use either --coldkey_seed_file or --message with --signature, not both` | Give exactly one way to prove the coldkey. |

`provider wallet challenge <coldkey_ss58>` prints the network-wallet consent statement so that it can be signed elsewhere (btcli) and sent back with `--message` and `--signature`. The seed then never has to be on the node. This is a consent, not a sign-in challenge. `provider wallet set` sends the proof.

`--legacy-network-wallet` is only a local CLI gate for the old unsigned request. It does not make the platform accept the request, the request is never paid, and standard operators should not use it.

### Hotkey, daemon and fleet messages

These come from the hotkey delegation, the claim daemons and the fleet group. Their pages carry the full behavior: [Bittensor hotkey delegation](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Hotkey-Delegation), [Bittensor claim daemons](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Claim-Daemons), [Bittensor fleet](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet).

| Message | Meaning and fix |
| :--- | :--- |
| `wallet consent: --wallet-from-epoch=<n> is far beyond the current epoch <m>; ...` | The explicit consent interval would leave epochs unpaid. Use the default window, or set `URNETWORK_WALLET_ALLOW_ODD_INTERVAL=1` to override deliberately. See [Wallet consent](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Operations). |
| `claim-daemon: <reason>; driving retained signed work only` | The v1 daemon's claim credential is missing or no longer accepted. Fix the token. New claims pause while already signed entries still finish. |
| `explicit durable-volume declaration and hash are required` | Pass `--durable-volumes` with `--durable-volumes-sha256`. Fleet mainnet writes and the claim daemons require a matching declaration. |
| `fleet status does not match the canonical manifest` | The chain differs from the manifest (a missing publish or binding, or a newer generation). Re-run the write, then status again. |
| `N of M authenticated operators do not adopt the head yet; ...` | The hotkey submission failed at the operator it resolved. Set the same message and signature again to retry. |
| `private seed file custody is unsupported on this platform` | Seed-bearing commands (`wallet hotkey`, the `fleet` writes) run on Linux or macOS only. |

---

## Extender

### `the platform refused this slot's login (401)`

**Cause:** The platform does not accept the login of this slot. The client can be removed, or the platform can have a fault. The line names the slot.

**What to do:**

1. Wait. The provider asks the platform to renew the login when a post is refused this way. When it works, the log reads `this slot's login is accepted again`.
2. If the line stays, restart the provider after the saved login expires, about 24 hours after it was made. With hot restart on (the default), a restart before that reuses the same login.
3. If the platform then refuses to renew it, the provider makes a new identity.

Other slots are not affected.

See [When it is not working](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender#when-it-is-not-working) and [Firewall and common failure causes](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender#firewall-and-common-failure-causes) in the Extender guide. `urnet-tools extender status` and `urnet-tools extender events` show the current state.

---

## Other guides with troubleshooting sections

- [Bittensor Quick Start](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Quick-Start#troubleshooting): wallet sign-in and consent
- [High-Volume Performance Tuning](https://github.com/full-bars/urnetwork-3.23-fix/wiki/High-Volume-Performance-Tuning): large proxy lists
- [Hot Restart](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Hot-Restart#troubleshooting)
- [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring#troubleshooting): metrics targets and dashboards
- [Diagnostics](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Diagnostics): `urnet-tools diag` messages
- [Beginner guide](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Beginner-Guide#troubleshooting) and [Advanced guide](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Advanced-Guide#-troubleshooting)

## A slot stays offline after I remove clients on the website

Leave the provider running. A saved login can still have weeks left before it expires. The platform can close a WebSocket after it opens. You may see no HTTP 401. When the platform refuses the login, the provider asks to renew that client ID. A proxy that was offline can do this when it connects again.

Check `urnet-tools status --json` for `identity_recovery`. The counters show confirmed checks, deferred attempts, create requests and stored replacements since startup. Check the `[identity]` lines for the reason a slot waits. Check the client limit and available disk space. Keep the account file and the saved logins in place. A restart does not clear the recovery budget.

Replacements are paced about 5 seconds apart, so a removal of hundreds of clients can finish in under an hour unless the platform refuses new clients. A refusal holds every slot for 5 minutes and doubles up to 1 hour while refusals continue. The provider saves the new login before it rebuilds the affected session. That session can drop connections. The slot keeps its local totals. The new client has its own platform history.
