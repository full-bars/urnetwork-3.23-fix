# Commands

The everyday `urnet-tools` and `urnetwork` commands. See [urnet-tools](urnet-tools-go) for the full tool reference.

| Command | Use this when... |
| :--- | :--- |
| `urnetwork auth` | You need to log in or refresh your identity manually |
| `urnet-tools status [--live] [--interval <dur>] [--summary] [--brief] [--json] [--json-summary]` | You want the service status, an update and health line, live metrics and the extender block of one provider. Pass `--summary` for a one-screen overview or `--brief` for script exit codes |
| `urnet-tools direct [on\|off\|status]` | You want to check or toggle native direct IP providing (`off` = proxy-only stealth) |
| `urnet-tools usage [graphs]` | You want to view persistent traffic accounting (billable relay vs control plane split) |
| `urnet-tools proxy add <path\|url>` | You want to add proxies from a file (straight path or `--file=`) or URL source |
| `urnet-tools proxy paste < file` | You want to stream raw proxies from stdin or a pipe into the provider |
| `urnet-tools proxy trim [<count>\|off]` | You want to enforce a hard cap, shedding worst A-F reachability graded proxies first. `off` clears the cap |
| `urnet-tools proxy traffic` | You want to see active clients, bandwidth, and **Max Age** per proxy |
| `urnet-tools proxy health` | You need to see which proxies are `DEAD` vs `DEGRADED` vs `UP` |
| `urnet-tools extender setup` | Checks TCP 443, binary bind capability and the host firewall, prints exact commands, and asks before changing anything. Only explicit `--yes` (`-y`) or `--force` approves non-interactive changes. |
| `urnet-tools logs [N]` (or `urlogs` on Linux) | You want the last log lines (250 by default) and then the live log, from RAM or from disk |
| `urnet-tools optimize` | You just added many proxies and need higher OS and kernel network limits (socket buffers, open files, port range) |
| `urnet-tools summary` | You want a single-pane fleet overview -- sources, health, URL cache status |
| `urnet-tools proxy refresh [--force]` | You edited your proxy list by hand and want the running node to reload it. It refuses in the first 8 hours after a start unless you pass `--force`. `proxy add` and `proxy paste` reload by themselves |
| `urnet-tools set hot-restart on/off` | Toggle client JWT reuse across restarts (on by default; there is no standalone `hot-restart` command). See [docs/Hot-Restart.md](Hot-Restart) |
| `urnet-tools set [<key> [<value>]]` | Show or change a runtime tuning override live, without editing a drop-in or restarting |
| `urnet-tools hotswap` | Swap to an updated binary without a gap where no process is running (needs a `Type=notify` unit; otherwise `update` falls back to a restart). Proxy connections still ramp back over about 30 s. Procedure and measured costs: [docs/HotSwap.md](HotSwap) |
| `urnet-tools config [--json]` | Show every provider setting with the source it came from, so you can see which writer won |
| `urnet-tools history [limit]` | Read the provider's command audit trail, now including lifecycle events (start, hotswap, shutdown) alongside `set`/`clear` changes |
| `urnet-tools top [--style split\|blend] [--theme <name>]` (or `urtop` on Linux) | Live full-screen dashboard with ten pages (Overview, Lanes, Gauges, Traffic, Billable, Total, Transports, IPv4/IPv6, Bytes, Host), fixed graph scales, two layouts (`split`, `blend`), color themes, clipboard copy and a fix for systemd lingering |
| `urnet-tools diag [--profile] [--share]` | A provider misbehaves and you need evidence for support. The default is a light bundle with no CPU profile. `--profile` adds a forced garbage collection and a 30 second CPU profile. `--share` also writes a redacted archive that is safe to send |
| `urnet-tools proxy doctor [--json] [--dry-run] [--test-all]` | Proxies are missing or earn nothing and you want the reason in plain words. It lists the clients the client limit holds and why, and tests held proxies through the proxy itself (TCP connect, SOCKS5 handshake and auth, DNS through the proxy, three small HTTP GETs with timing). 20 or fewer held proxies are all tested; more are sampled at random across sources (10 percent, at least 20 and at most 50), and `--test-all` tests every held proxy. The first line is the verdict. Exit code 0 means no warnings, 2 means warnings |
| `urnet-tools extender status` | You want the active extender ports, the IPv4 and IPv6 state, the peers and any issues |
| `urnet-tools fleet wallet status\|set\|check\|clear` | You want to set or check the optional payout wallet check for Top 200 auto-signing. The address is read from a prompt or stdin and never printed |
| `urnet-tools dashboard` | Terminal status panel: state, active settings, proxy sources, restart warnings |
| `urnet-tools metrics on/off` | Toggle the Prometheus `/metrics` endpoint live, no restart |
| `urnet-tools profile [name]` | Show or set the memory and GC tuning profile |
| `urnet-tools proxy ids` | Show the `client_id` the platform assigned to each proxy, including `direct` |
| `urnet-tools rename <name>` | Set the dashboard display label without touching the hostname |
| `urnet-tools show-ip [on\|off\|status]` | Control whether the public IP is appended to that dashboard label (was `ip-detect`) |
| `urnet-tools providers [--all]` | List the providers on this box; `--all` (as root) covers every OS user |
| `urnet-tools session save <file>` | Export identity+proxy state as encrypted bundle (cross-machine transfer) |
| `urnet-tools session load <file>` | Import identity+proxy state. It backs up the current state first and asks before it restarts |
| `urnetwork choose_network <api_url> <connect_url>` | You run your own API/connect backend and want the provider to default to it |
| `urnetwork choose_network --reset` | You want to clear a saved custom network and revert to the main network |
| `urnetwork choose_network --show` | You want to see which network is in effect (the saved one or the main network). It warns when the saved URLs are unencrypted. The "jwt issued by the previous network" warning appears only when the effective API URL changes |
| `urnetwork auth --operator=<domain>` | You want to write one listed operator's network token (auth code, user/password, or `--hotkey_seed_file`) |
| `urnetwork provide --all-operators --auto-register --hotkey_seed_file=<path>` | You want one provider per listed operator, signing in with the hotkey for every operator that has no token yet |
| `urnetwork operators` | You want the published operator list with each operator's credential state |
| `urnetwork snclaim <args>` | You want the low-level settlement-vault tool (v1 submit/status/withdraw, v2 status/claim/check); `urnetwork snclaim --help` prints its usage |

> [!TIP]
> `~/proxies.txt` and `/home/user/proxies.txt` are both valid straight path formats across all tools.

## In a container

Run these from the host with `urnet-docker`. `direct status` and `usage` run the Go client inside the image.

```sh
urnet-docker status
urnet-docker proxy add ~/proxies.txt
cat proxies.txt | urnet-docker proxy paste
urnet-docker proxy traffic
urnet-docker direct status
urnet-docker usage
urnet-docker diag
urnet-docker proxy doctor
urnet-docker set help
```
