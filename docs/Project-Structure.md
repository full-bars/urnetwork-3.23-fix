# Project Structure

This is a map of the 3.23-fix repository. It is written for people who want to find their way around the code, not for people who only run the provider. If you only run it, start with the [README](https://github.com/full-bars/urnetwork-3.23-fix#readme).

3.23-fix is a fork of the UrNetwork Connect provider with a Go management tool (`urnet-tools`), proxy health and grading, a DNS-over-HTTPS resolver, auto-tuning, a live control socket and the Bittensor Subnet 25 tooling. The Go module is `github.com/urnetwork/connect` (Go 1.27.5, see `go.mod`); the name is kept from upstream so merges stay easy.

## Top-level directories

| Directory | What is in it |
| :--- | :--- |
| `provider/` | The provider program, the relay node you run. |
| `cmd/` | The three small programs built from this repo: `urnet-tools`, `urnet-docker` and `fake-provider` (a test double). |
| `internal/urnettools/` | The code behind `urnet-tools` and `urnet-docker`, including the extender host setup, firewall planner and FreeBSD print-only setup. |
| `internal/` (others) | Small shared helpers: `brand` (terminal logo assets), `tui`, `promtext`, `verdictfeed`, `durablepath`, `durablehead`, `durablefixture`, `nicstat`. |
| `./*.go` (repo root) | The core network stack: transports, contracts, IP relay and security, DNS-over-HTTPS. Details below. |
| `extender/` | The extender transport. |
| `extenderrole/` | Composes the discovery plane a served extender runs: the feed server, the in-process listener and the mesh node that fills the directory. |
| `gossip/` | The libp2p gossip mesh that carries signed extender records, with the peering loop and the feed server. The root package never imports it. |
| `fingerprint/` | A drift-conformance harness. It compares our Chrome-like TCP and UDP handshake packets with captured ones. See `fingerprint/README.md`. |
| `res/`, `testdata/` | Binary resources and test fixtures. |
| `protocol/` | Protocol Buffer definitions. Generated Go code is not edited by hand. |
| `api/` | API endpoint definitions. |
| `blocker/`, `security/` | Generators for the built-in blocklist data. `blocker/sign` signs a network update payload. [Blocklist Sync](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Blocklist-Sync) explains how the tables stay current. |
| `durablesys/`, `durablevolume/`, `hotkeywallet/` | Storage and wallet helpers used by the Bittensor claim and fleet storage tools. `durablevolume` also exposes `CheckOwnerLocalPreparation`, a read-only owner-local plan preflight check used before applying fleet storage. |
| `third_party/` | Vendored dependencies we patch (see `THIRD_PARTY_LICENSES.md`). |
| `connectctl/`, `emoji/` | Upstream tools copied in as they are. |
| `docker/scripts/` | Start-up and helper scripts baked into the Docker image. |
| `scripts/` | Installers and uninstallers for Linux, FreeBSD, OpenBSD, macOS and Windows, plus test, logo generation (`generate_terminal_logo.py`) and release-check scripts. `scripts/pre-tag-check.sh` is the gate that runs before a tag. |
| `.github/scripts/` | The CI, installer, release and blocklist sync helpers. |
| `monitoring/` | The Prometheus and Grafana bundle. See [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring). |
| `pelican/` | The Pelican game-server panel egg. |
| `workers/` | Cloudflare Worker sources for the download and install web addresses. |
| `docs/` | The documentation. The wiki-sync workflow copies `docs/*.md` and `LOG_REFERENCE.md` to the GitHub wiki on pushes to `main` that change `docs/**`, `LOG_REFERENCE.md` or `.github/workflows/wiki-sync.yml` (plus manual dispatch). `docs/guides/` is copied as `Guides`, `Beginner-Guide`, `Intermediate-Guide` and `Advanced-Guide`. `docs/design/` is not copied. |
| `releases/` | One release-notes file per tag (`v3.23.0-fix.*`). |
| `.github/workflows/` | CI, release, installer tests, shakedown tests, OpenBSD VM tests (`openbsd.yml`), blocklist sync and wiki sync. The blocklist sync runs the decoder tests against the upstream tables and commits directly to `main`. See [Blocklist Sync](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Blocklist-Sync). The systemd shakedown runs a real hotswap with RAM logs on and off, waits for the old process to drain, and checks that the successor stays active. Its test unit has the start limit disabled so it can restart quickly. |

## The provider (`provider/`)

The `provider` binary authenticates with the platform, starts one connection per proxy, relays traffic and keeps itself healthy. `main.go` holds the entry point and the command line (`auth`, `provide`, `proxy`, `claim`, `fleet`, `head-status`, `wallet`, `sn-status` and friends). The other files are grouped here by what they do. File names mostly start with the topic.

| Group | Files | What it does |
| :--- | :--- | :--- |
| Command line | `cli_front.go`, `cli_degraded_duration.go` | The friendly command names, per-command help and short usage errors in front of the grammar in `main.go`, and the `proxy remove-dead --degraded=<duration>` form. |
| Proxy lists and hot reload | `proxy_url*.go`, `proxy_reload.go`, `proxy_state.go`, `proxy_id.go`, `proxy_paste.go`, `proxy_match.go`, `proxy_identity_prune.go` | Read proxy files and live URL sources, reload them without a restart, remember state, and hand out stable proxy IDs. It also drops the records of proxies that left the pool. |
| Proxy admission and health | `proxy_admission_gate.go`, `proxy_failure_history.go`, `proxy_auth_history.go`, `proxy_slow_retry.go`, `proxy_probe.go`, `proxy_table_probe.go`, `proxy_spread_sampler.go`, `proxy_benchmark.go`, `proxy_health_log.go`, `proxy_warmth.go`, `proxy_udp_check.go`, `proxy_udp_egress.go`, `proxy_slot_udp.go` | Decide which proxies start, retry dead ones slowly, probe them and log their health. `proxy_slot_udp.go` decides what each proxy slot does with UDP and when it checks the proxy again. |
| Proxy IPv6 and the UDP sweep | `proxy_ipv6_probe.go`, `proxy_ipv6_stage.go`, `proxy_ipv6_udp.go`, `proxy_dualstack.go`, `proxy_udp_sweep.go`, `proxy_udp_persist.go`, `proxy_udp_identity.go` | Measure whether a proxy carries IPv6 and IPv6 UDP, keep the result in the state file, pick which proxies the background sweep checks next, and run the extra IPv6 platform connection of a proxy that passed. |
| Proxy grading and trimming | `proxy_grade_*.go`, `proxy_audit*.go`, `proxy_scout.go`, `proxy_trim.go`, `proxy_direct_grade.go`, `proxy_earnings_store.go` | A to F reachability grades, the audit that parks bad proxies, the cap that sheds the worst first, and earnings per proxy. |
| Login rate limiting | `auth_rate_limiter.go` | One shared limit on how fast proxies sign in. |
| Identity and sessions | `client_jwt_store.go`, `jwt_store_lock_*.go`, `renewal_watcher.go`, `network*.go`, `node_internals.go`, `startup_banner.go` | Client identity reuse across restarts, the saved custom network, and the start-up banner. |
| Control socket and settings | `control_socket.go`, `control_state.go`, `control_claim_plan.go`, `pending_overrides*.go`, `peercred_*.go`, `restrict_socket_*.go`, `startup_env_seed.go`, `action_ledger.go`, `audit_ring.go` | The live settings socket, queued overrides and their claim and receipt order, who is allowed to talk to it, and the history of changes. |
| Hot swap and restarts | `hotswap*.go`, `restart_reason.go`, `systemd_status.go`, `dup_linux_*.go` | Replace the running binary without a gap, and record why a restart happened. |
| Self-protection | `thrash_*.go`, `mempressure*.go`, `memory_headroom.go`, `oom_cap.go`, `mem_shed.go`, `resource_*.go`, `liveness_*.go`, `loop_supervisor.go`, `incident_capture.go`, `client_limit_hold.go`, `pool_health.go` | Watch memory and swap, shrink the proxy count before the box falls over, exit cleanly for a supervised restart, and capture evidence when something stalls. |
| Extender role | `extender_*.go` (without the byte tally below) | Activate and run the extender role, probe and announce it, keep the extender directory on disk, and remove temporary files that an interrupted save left behind. |
| Transport choices | `h3*.go`, `h1plus_metrics.go`, `family_transport.go`, `smart_dialer_probe.go`, `socks5_udp.go`, `ssrf_guard.go`, `direct.go`, `alt_url.go` | Pick HTTP/3 or HTTP/1, the IPv4 and IPv6 families, and direct (no proxy) providing. |
| Logs, metrics and status | `shmlog_*.go`, `critlog.go`, `important_log*.go`, `tlog.go`, `metrics_*.go`, `lifetime_metrics.go`, `client_identity_*.go`, `node_snapshot*.go`, `operator_feed.go`, `baseline.go`, `enforcement_log.go`, `hourly_pulse.go`, `earn_tracker.go`, `verdict_feed.go`, `cpuwindow/`, `extender_bytes_tally.go` | RAM logs, the critical event log, the Prometheus endpoint, the status snapshot that `urnet-tools status` and `top` read, the saved lifetime totals, the in-memory unique client counts, the `cpu_window` CPU subsystem split, `extender_bytes_tally.json` lifetime extender port totals, and the local behaviour record. |
| DNS and disk | `doh_cache.go`, `disk_bench_metrics.go` | Persistent DNS-over-HTTPS cache and disk speed checks. |
| Bittensor Subnet 25 | `sn*.go`, `head_status*.go`, `snclaim_cmd.go`, `bt_*.go`, `claim_*.go`, `fleet*.go`, `fleet_init.go`, `storage_preparation_unix.go`, `hotkey_wallet.go`, `wallet_*`, `operator_clientauth.go` | Network wallet consent, claims and claim daemons, fleet manifest setup (`provider fleet init`) and registration, the read-only `head-status` answer, the claim date estimate (`sn_wait.go`), offline mainnet fleet storage preparation, epoch 8 late-binding reporting, hotkey delegation and multi-operator provide. The operator guides are the `docs/Bittensor-*.md` pages. |

`provider/README.md` has more about running the binary directly.

## urnet-tools (`cmd/urnet-tools` and `internal/urnettools/`)

`urnet-tools` is the operator's management program, a single Go binary on Linux, FreeBSD, macOS and Windows. `urnet-docker` is the same code aimed at containers. It finds every provider on the machine and refuses to act when the target is ambiguous.

| Group | Files | What it does |
| :--- | :--- | :--- |
| Command line | `cobra*.go`, `cli*.go`, `legacy_cmds.go`, `target.go`, `default_provider.go` | The commands, their help text and how a target provider is chosen. |
| Finding providers | `discover*.go`, `docker*.go`, `namespace_guard.go`, `state_dir_*.go` | Look for providers in systemd, OpenRC, launchd, FreeBSD and OpenBSD rc.d, Windows tasks and containers. |
| Start, stop, restart and uninstall | `lifecycle_*.go`, `openrc*.go`, `provider_recover*.go`, `restart_*.go`, `idle_update.go`, `uninstall_process_guard.go`, `uninstall_unix.go` | Per-OS service control and uninstall checks. |
| Updating | `update.go`, `release.go`, `hotswap*.go`, `self_heal.go`, `tool_path_*.go` | Download a release, check its digest, swap the binary, and update the tool itself. |
| Settings and proxies | `proxy*.go`, `config.go`, `session_cmds.go`, `control_client.go`, `pending_overrides_lock_*.go`, `pending_overrides_rejected.go`, `provider_state_read.go`, `ramlogs_detect.go`, `ip_detect.go` | Add and remove proxies, show every setting and where it came from, save and load a session. |
| Status and history | `top_*.go`, `logo.go`, `transport_shares.go`, `snapshot*.go`, `usage*.go`, `metrics_status.go`, `autopilot.go`, `baseline.go`, `enforcement.go`, `internals.go`, `log_stream.go` | `top` (ten pages including Lanes `top_page_flow*.go`, Gauges `top_page_panel.go`, Host `top_page_system.go`/`top_host.go`, extender Bytes `top_page_bytes_extender.go`, `top_sample_clock.go`, Neon theme, logo, clipboard, keyboard mode and lingering banner), `status`, traffic accounting, and the logs and history views. The `top_heatmap_*.go` files draw the selectable proxy heatmaps. Aurora and Blocks keep the cell-to-proxy mapping so a popup can inspect grouped cells. |
| Diagnostics | `diag.go` in the tool, `provider/diag_bundle.go` | Capture profiles and diagnostic summaries through the provider control socket. |
| Subnet 25 | `wallet.go`, `sn_status.go`, `sn_payee.go` | Wallet consent, `sn-status` and which coldkey pays. |

The tests (`*_test.go`) sit next to the code they check. A check that fails once and passes on a re-run is a flaky test. See [Known Flaky Tests](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Known-Flaky-Tests) for the list, the cause where it is known, and how to re-run one.

## The core network stack (repo root)

The Go files in the repo root are one package. Names start with the topic.

| Prefix | What it does |
| :--- | :--- |
| `transfer*.go`, `p2p_source_controls.go` | Contracts, the send and receive queues, encryption (including `transfer_encrypt_cancellation.go` and post-quantum provide capability and client key registration in `transfer_key_registration.go`), P2P source policy controls, routing and round-trip timing. |
| `transport*.go` | Connecting to the platform: HTTP/1, HTTP/1+ (`transport_h1plus.go`), HTTP/3 and its datagram lane (`transport_h3_*.go`), WebRTC peer-to-peer, `Retry-After` and connection-cap backoff (`transport_retry_after.go`), and the pluggable tunnel (`transport_pt*.go`). `transport_family*.go` runs separate IPv4 and IPv6 transports. |
| `reconnect_*.go`, `govern_*.go`, `governor_*.go` | Limits that stop reconnect storms and record what the governors enforced. |
| `ip*.go` | Packet relay, fragments, ICMP, UDP polling, and the security policy (`ip_security*.go`: blocklists, traffic classification and the provider-local rule in `ip_security_local.go`, `ip_security_dial.go` and `ip_security_nat_dial.go`). |
| `net*.go` | HTTP, DNS-over-HTTPS (`net_http_doh*.go`, including `net_http_doh_bootstrap.go` plain DNS fallback), the smart dialer and resilient connections. |
| `proxy_health.go`, `proxy_scout_score.go`, `proxy_target_family.go` | Proxy health scoring shared with the provider. |
| `log_quiet.go`, `backend_health.go`, `provider/log_level.go` | The opt-in quiet log level and the backend health summary that replaces the hidden lines. |
| `routing_class*.go`, `socket_bytes.go`, `platform_*.go`, `stun_*.go` | Traffic classes, byte accounting, platform limits and STUN checks. |
| `tuning.go`, `audit*.go`, `sysmem_*.go`, `memory_budget.go`, `message_pool.go`, `provider_share_limiter.go` | Auto-tuning by RAM, the start-up system auditor, buffer pooling and the optional pacing of provider returns. |
| `metrics_*.go`, `log*.go`, `trace.go`, `profiling.go` | Metrics and logging helpers, including the scrape cache and per-proxy series limit. |
| `jwt.go`, `api*.go`, `connect.go` | Sign-in tokens, the platform API client and the top-level client entry point. |

## Docs, wiki and releases

Everything in `docs/*.md` is copied to the [GitHub wiki](https://github.com/full-bars/urnetwork-3.23-fix/wiki) by `.github/workflows/wiki-sync.yml` when it changes on `main`. `LOG_REFERENCE.md` is also copied from the repo root as `Log-Message-Reference.md`. The README, `CHANGELOG.md` and `FORK_CHANGES.md` live in the repo root and are not copied. See also [FORK_CHANGES](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/FORK_CHANGES.md) for the detailed history of every change, and [LOG_REFERENCE](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md) for what each log line means.

## The hub (removed)

The fleet-hub dashboard (the `hub/` package and the `urnet-tools hub` commands) was removed in v3.23.0-fix.32.0 (FORK_CHANGES section 165). Fleet visibility is now the Prometheus `/metrics` endpoint (`urnet-tools metrics on`) with the [Monitoring bundle](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring).
