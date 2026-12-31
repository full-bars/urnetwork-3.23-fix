# Run a provider as an extender

An extender is a provider that also accepts connections on ports the internet can reach, so people in censored countries can reach URnetwork through it. It works like a Tor bridge and helps clients get through. Contracts that an extender relays can also earn it a share (see Does it earn?). The role is **on by default** on the provider's direct slot, and it asks the platform to list the host so clients are sent to it.

You normally do nothing. This page covers how to see whether it is working, the few things the host must allow, how to turn it off, Docker, and what to do when it is not working.

## See how much traffic the extender relays

`urnet-tools extender status` prints a `Traffic` table, one row per carrier, in human units (B, KiB, MiB, GiB, TiB):

```text
  Traffic:
    carrier           in        out      rate in     rate out  connections
    tcp-443:     1.2 GiB    4.0 GiB   45.0 KiB/s  310.0 KiB/s  3 live, 1280 total
      ipv4:      1.0 GiB    3.0 GiB             -            - 2 live, 1000 total
      ipv6:    200.0 MiB    1.0 GiB             -            - 1 live, 280 total
    udp-443:    12.0 MiB    3.0 MiB      0.0 B/s      0.0 B/s  0 live, 40 total
```

`in` is the bytes from clients and `out` is the bytes to them. The rates are measured between two samples of the counters. The table splits relayed traffic by address family (ipv4 and ipv6) under each carrier. `top` shows the same totals and family split in its Extender box, one row per carrier that has carried traffic, and `/metrics` exports `urnet_extender_carrier_bytes_total{carrier,direction,family}` and `urnet_extender_carrier_connections{carrier,family}`.

These are the bytes this extender relayed. What the network credits depends on the contracts it counts, so these figures measure relayed traffic and are not a statement of earnings. The counts start at zero when the provider starts.

### Everything the extender moves

The `Traffic` table leaves out the extender's own work, such as gossip and the directory feed. A second table counts all of it:

```text
  All extender traffic (client side plus the connections the extender opens):
                            received       sent
    relayed:                 3.0 MiB    3.0 MiB
    extender services:      12.0 MiB    4.0 MiB
      gossip:               11.0 MiB    4.0 MiB
      handshakes, other:     1.0 MiB        0 B
    total:                  15.0 MiB    7.0 MiB
    lifetime total:          3.0 GiB    5.0 GiB
    The lifetime total counts since 2026-09-21.
```

- `relayed` is client traffic. It counts both sides, from the client and to the platform, so it is about twice the `Traffic` table.
- `extender services` is everything else: gossip, feed, probes, the site served to visitors, name lookups, handshakes and refused connections. These bytes belong to no contract.
- `total` is the sum of the two. It leaves out TCP, UDP and IP headers and the encryption layer under WebRTC, so an interface counter shows more.

`top` shows `relayed`, `services` and `total` in its Extender box and on the Bytes page. `/metrics` exports `urnet_extender_service_bytes_total{service,carrier,direction}` and `urnet_extender_all_bytes_total{direction}` (see [Monitoring](Monitoring)).

## Discovery

Discovery serves the platform's extender directory to clients. When the extender role is enabled, discovery defaults to serving the feed and joining gossip. A saved `off` or `feed-only` setting takes precedence.

- `off` refuses both discovery services.
- `feed-only` serves the directory feed and refuses gossip.
- `on` serves the feed and joins the gossip mesh.

Change the mode with `urnet-tools set extender-discovery off`, `urnet-tools set extender-discovery feed-only` or `urnet-tools set extender-discovery on`. The setting applies live and survives restarts. Older versions of `urnet-tools set extender-discovery off` cleared the override instead of saving it. That earlier choice cannot be detected, so after an upgrade run the command again if discovery should stay off. A private extender (shared secrets configured) always keeps discovery off and refuses any other mode.

To see the state, run `urnet-tools extender status` or `urnet-tools status`. They show the state, peer ID, peer count, subscribers and startup failures. `urnet-tools top` shows the discovery state and counts in the Extender box and the `v` details panel.

How to read the numbers:

- A running state means the local role started. It does not mean that peers have connected.
- Zero peers means that mesh connectivity is not yet demonstrated.
- On updated providers, the active directory record count includes all sources. It is not proof of gossip.
- The valid-message count and the last-received time show messages from peers that passed validation and were accepted for directory application (duplicates included) since the gossip role started. A zero count does not prove failure, because gossip carries live updates and there may not have been a new message yet.
- Apply errors count directory application failures. They do not count messages that the network validator rejected.
- Older providers omit these counters.

A host waiting for platform root keys or retrying a failed discovery start keeps working as an extender. It refuses both discovery services until discovery starts. A feed-only role costs little. A gossip role keeps up to 16 mesh peers and 256 feed subscribers.

### Gossip events with `urnet-tools extender events`

The extender keeps an in-memory flight recorder of recent gossip mesh events (connects, disconnects, dial timeouts, rejected messages, cap limits and health state transitions). Read the ring over the control socket:

```sh
urnet-tools extender events
urnet-tools extender events --since 30m
urnet-tools extender events --kind peer,reject,dial
urnet-tools extender events --json
```

Use `--since <duration>` to filter by age, `--kind <list>` to select specific event classes (`peer`, `reject`, `state`, `dial`, `cap`, `publish`), and `--json` for automation. Anomaly dumps are logged when reject spikes or unexpected state regressions occur, rate-limited to avoid log flooding.

## Quick start

```sh
urnet-tools extender status     # is it working?
urnet-tools extender setup      # inspect and prepare the host
urnet-tools extender about      # a plain-language explanation of the ports and how it works
urnet-tools extender disable    # off, and it stays off across restarts
urnet-tools extender enable     # back on
```

For it to work the host needs:

1. **Inbound TCP 443 that reaches the provider.** This is the one required port. If a web server (caddy, nginx, apache) holds it, the extender cannot be listed until you free or move that service.
2. **Permission to use TCP 443.** On Linux, a non-root provider can use the host-wide sysctl route or `cap_net_bind_service` on the binary. The sysctl route lets any local user bind ports 443 and above. On a systemd host with sudo, the interactive installer offers a system service that grants `cap_net_bind_service` at every start, so an update keeps it. Where that service cannot work (OpenRC, no systemd init or no sudo), the installer may offer the file capability on an interactive terminal instead. When the sysctl route is not active, the updater attempts to restore the capability, but only if the old binary had a verified capability. It prints a manual command when needed. FreeBSD setup is print-only and untested this release. Regular providing on FreeBSD is unaffected.
3. **A public IPv4 address**, and for IPv6 a public IPv6 address with a working route out.

UDP 443, UDP 4053 and UDP 53 are optional. Without them the host is still listed over TCP. Setup does not add a UDP 53 firewall rule. On Linux, `--udp53` can lower the sysctl bind threshold after confirmation.

## Is it working?

```sh
urnet-tools extender status
```

shows whether the role is on, which ports are up, what each address family is doing and when it tries next, how many clients are connected right now, how many requests it has served over the last 24 hours, 7 days and its lifetime, and the cumulative served and refused request counts for each carrier (`tcp-443`, `udp-443`, `udp-4053`, `udp-53`) with refusal reasons. The same block appears in `urnet-tools status`, and `urnet-tools top` has an Extender box. The provider also writes one `[health][extender]` line with the same information every few minutes, so you do not have to search the log.

A family reads **ACTIVE** when the platform has listed this host on that address family. Until then the status says why: the platform said no (with its reason), the request failed, or the extender is waiting because TCP 443 is not bound.

"Requests served" counts requests the extender handled, once a request has passed its checks and been handed a stream. It includes the platform's own activation check: when the platform lists the host it forwards one real request through it, so an idle host reads a few above zero (about one per activation per address family). Latency probes are not counted. It does not count distinct people; the provider does not record who asked. Use "connections now" for what is connected. One client can hold several connections.

## How activation works

1. The extender binds TCP 443 first. If that fails, nothing else opens (see below).
2. The provider asks the platform to list this host, once for IPv4 and once for IPv6. Each family is tried separately.
3. The platform dials back to this host on TCP 443, asks for a signed answer, and forwards a real request through it to its own API. It also tries UDP 443 and the DNS port. If those do not answer in its 10 second budget it leaves them out of the listing and still lists the host.
4. The platform returns a signed record that says when the listing expires. Today a listing lasts 24 hours. The provider checks the record against the platform's root keys (read from the platform's `/hello`) and renews it before it expires.
5. Most refused or failed attempts are retried after 10 minutes at first, doubling up to 6 hours, or when the platform says it has room again. If a family has not activated and the platform cannot reach TCP 443, the provider can wait 12 hours before retrying. A family that is refused does not delay the other. If the platform refuses the login (401), nothing is posted with that login until it changes. An unchanged login is tried once a day. When the extender's key is revoked, the provider posts again after a random wait of up to 5 minutes.

The platform limits how often a host may ask: 6 activations per client, per address family, per hour, counted when the platform starts probing, whether it then succeeds or not. Restarting repeatedly and failing can use that up. A refusal that says "try again in N minutes" is the platform telling the provider to wait, and the provider waits.

### What survives a restart

The role keeps four small files in `~/.urnetwork/` (in Docker, `/root/.urnetwork`, which must be a persistent volume):

| File | What it holds |
|---|---|
| `.provider.extender.key` | The extender's identity (mode 0600, created on first use). Its public half names the extender, so the file must survive restarts. Never copy it to another box or account: the platform refuses a key that belongs to another network (`key_other_network`) and the log tells you to delete the file so a new one is made. |
| `extender_pacing.json` | When each address family may next ask the platform, and whether its listing is valid. A restart resumes the schedule instead of asking everything at once. |
| `extender_directory.json` | The platform's signed records, so a restart can recognise that a listing is still valid. |
| `extender_tally.json` | The request counts for 24 hours, 7 days and lifetime. |
| `extender_bytes_tally.json` | The bytes each port relayed over the provider's lifetime, split into in and out and into IPv4 and IPv6. It also holds the lifetime bytes of each extender service. `urnet-tools top` shows them on the Bytes page. Stop the provider before you delete the file to start the count again. A running provider writes its totals back on the next save. |

After a restart a family whose listing is still valid shows ACTIVE straight away. The provider then asks the platform once more at a random moment in the next 30 minutes, so a fleet that restarts together does not ask together. A family with no valid listing asks as soon as it is allowed.

Native providers also run a process-lifetime `ExtenderNetworkClient` over the shared `extender_directory.json` store for B5 latency probe attestation. Every authenticated direct or proxied slot attaches under its own Ed25519 client key and live client JWT, keeping direct and proxied probe paths separate. The extender role gates `ServeProbePeers` so peer checks are refused before attachment and after shutdown starts, retains vouched probe peers only on room eviction while honoring revocations (bounded at 256), and clears gated records via `ForgetGatedRecords`.

An interrupted save of `extender_directory.json` can leave a temporary file next to it. At start, the provider removes such files when they are at least one hour old and no process is writing them.

## Turn it on or off

```sh
urnet-tools extender disable
urnet-tools extender enable
```

`on` and `off` work too. Both apply to the running provider at once, with no restart and no unit file or drop-in. The setting is stored by the provider's control socket, so it survives restarts and updates.

`URNETWORK_EXTENDER=off` in the environment still works as a startup default. The control setting beats it, and an unrecognised value is ignored (the default, on, applies) and logged. In Docker, read the extender lines with `docker logs <container> | grep 🌉`. To turn the role off at start, set `URNETWORK_EXTENDER=off` and restart the container.

The role runs from the provider's direct slot, because only that slot's egress is this host's own address. Configured proxies do not prevent it. A proxy can never be an extender, because the platform would dial the proxy's address and no part of this provider listens there. Turning direct providing off (`urnet-tools direct off`) does stop the role. The provider then logs `[extender] off: direct providing is disabled` and carries on without it. A proxied provider marks its platform connection. The platform may count that connection at no head unit, capture-the-flag unit or extender unit. A bound proxy slot earns no pool share.

## Ports

| Port | Role | Notes |
|---|---|---|
| TCP 443 | TLS carrier | **Required for listing.** The platform proves the host over this port. Control it with `extender-tcp443` or `URNETWORK_EXTENDER_TCP443`. |
| UDP 443 | QUIC carrier | Optional. Control it with `extender-udp443` or `URNETWORK_EXTENDER_UDP443`. |
| UDP 4053 | DNS carrier | Optional. Control it with `extender-udp4053` or `URNETWORK_EXTENDER_UDP4053`. See the note on DNS below. |
| UDP 53 | Second DNS port | Optional. Control it with `extender-udp53` or `URNETWORK_EXTENDER_UDP53`. Setup can lower the bind threshold with `--udp53`. Manage firewall access separately. Legacy `URNETWORK_EXTENDER_DNS53=off` also skips it when neither `extender-udp53` nor `URNETWORK_EXTENDER_UDP53` is set. |

TCP 443 gates the ports. The extender binds it first, and **while it fails no other port is opened** unless the webrtc carrier (below) can list the host: without that, the platform could not list the host, so nothing could use them. It retries every three minutes and opens the rest once it has the port. It says so plainly, naming what holds the port when the host will tell it:

```text
🌉❌ [extender] CANNOT USE tcp 443: listen tcp :443: bind: address already in use. Port 443 is held by caddy (pid 894). The platform proves an extender by dialing back to it on tcp 443, so while that port is taken this host will NOT be listed and no clients will be sent to it, so every other extender port stays closed until tcp 443 can be bound. Free the port (stop or move whatever holds it). The bind is retried every 3m0s; next attempt at 17:42.
```

A reminder repeats every 30 minutes while the port stays blocked. When it comes free, the log says `tcp 443 is bound again` and the platform is asked within a few minutes. (A listing the platform made earlier stays valid until it expires.)

**About the DNS ports.** The DNS carrier also answers ordinary DNS questions from anyone who can reach the port, resolved over DoH and rate limited per source and in total, so that from outside it looks like a small rate-limited resolver. That is part of its camouflage; it is upstream's design. It is not limited to the platform's hosts. Port 53 is probed by scanners much more than 4053. Firewall UDP 4053 and 53 like any resolver you do not want to expose, or turn the role off. Without them the host is still listed over TCP.

The DNS carrier checks section counts before the parser allocates memory. It limits carrier requests and responses to 2 questions and 16 answers, and ordinary DNS is parsed up to 16 questions. It caps fragment sizes and requires the pump header label to decode to the full 18 bytes. It returns an error instead of stalling the worker. Ordinary multi-question DNS queries of up to 16 questions still reach the other-DNS handler when one is configured.

On Linux, TCP 443 needs one of these: root, an unprivileged-port sysctl threshold of 443 or lower, a file capability (`cap_net_bind_service=ep`), or the system service from the installer's `--system` option. The Docker image runs as root.

The sysctl route suits single-purpose hosts. It writes `net.ipv4.ip_unprivileged_port_start=443` to `/etc/sysctl.d/99-urnetwork-extender.conf` and applies it with `sysctl --system`. It avoids a file capability and its process-image read restriction, but any local user can bind ports 443 and above. Other restrictions can still make the process image unreadable.

The file capability route grants `cap_net_bind_service=+ep` to the binary. A replacement binary drops that capability unless it is restored, and the running process can become unreadable to an unprivileged updater. Setup preserves the binary's existing file capabilities when it adds this bind capability.

## WebRTC carrier

The webrtc carrier reaches a host that has no public inbound address. A client sends an offer through the platform to the provider's direct slot, and the two sides open a direct path by ICE hole punching. The same extender request then runs over that path. The client checks the extender's identity with its published key, as on the other carriers.

It opens no fixed listening port. Each connection uses a short-lived UDP port, and both sides ask public STUN servers for their outside address. The DTLS ClientHello of this carrier is varied so that it does not look like a fixed WebRTC library.

It is on by default. The provider serves it and offers it to the platform only while the direct slot is connected. Proxy slots never use it. The provider's own direct dials to other extenders can also use it.

With the carrier on, a host whose TCP 443 is held by another program is still offered, over webrtc, and the UDP ports are then bound as well. Set `URNETWORK_EXTENDER_WEBRTC=off` to turn the carrier off, both serving and dialing. There is no `urnet-tools set` key for it yet.

A strict NAT or a firewall that blocks UDP can stop the hole punching. The `ports` line in status shows `webrtc` while it is offered. The traffic of this carrier is counted like the others, under `webrtc`. The address family reads `unknown` when the address of the peer does not tell it, for example when it is not an IP address. `/metrics` then uses `family="unknown"`.

## Choosing carriers

Each extender carrier can be turned on or off on its own: TCP 443 (TLS), UDP 443 (QUIC), UDP 4053 (DNS) and UDP 53 (DNS). Every carrier defaults to `on`. Choose which carriers the host should serve:

```sh
urnet-tools set extender-tcp443 off
urnet-tools set extender-udp443 off
urnet-tools set extender-udp4053 off
urnet-tools set extender-udp53 off
```

Use `on` to enable a carrier again, or clear the override to follow the startup environment. The same four switches also exist as startup environment variables for containers and service units: `URNETWORK_EXTENDER_TCP443`, `URNETWORK_EXTENDER_UDP443`, `URNETWORK_EXTENDER_UDP4053` and `URNETWORK_EXTENDER_UDP53` (all `on` by default; a saved control setting overrides its variable).

The provider saves each choice and restarts an active extender role when a carrier changes. A disabled carrier is not listened on and not advertised in the signed extender record. Status shows it as `disabled by setting`.

If you turn TCP 443 off, the provider does not open TCP 443 and does not retry it, while any enabled UDP carriers still bind. Because the platform verifies extenders over TCP 443, a host with TCP 443 disabled cannot be verified or listed anew by the platform; status shows each IP family as held with that reason. If you turn all four carriers off, the extender role stays idle cleanly with no ports open, no activation posts and no error retries until you turn a carrier back on.

UDP 53 is tried by default. A port that is already in use cannot bind. On Linux, a non-root provider needs `cap_net_bind_service` or an `ip_unprivileged_port_start` limit of 53 or lower. The default setup sysctl limit of 443 does not permit binding port 53.

To choose 53 instead, run `urnet-tools extender setup --route=sysctl --udp53`. The plan shows the current value, the persistent drop-in and the undo command. Confirm by typing `yes`, or use `--yes` for non-interactive setup. This change lets every local user bind ports 53 to 1023. Use `--dry-run` to inspect the plan without changing the host. Manage the UDP 53 firewall rule separately. FreeBSD and other platforms do not support this flag. Legacy `URNETWORK_EXTENDER_DNS53=off` still skips UDP 53 when neither `extender-udp53` nor `URNETWORK_EXTENDER_UDP53` is set.

`urnet-tools extender status` and `urnet-tools top` always show a `dns 53` line, so you can tell why UDP 53 is not serving:

| Shown | Meaning |
|---|---|
| `bound` | UDP 53 is open. |
| `not bound (address already in use)` | Another service holds UDP 53. |
| `not bound (permission denied)` | The provider may not bind a port below 1024. See the capability note above. |
| `not bound (bind failed, cause unknown)` | The bind failed for another reason. The provider log has the error. |
| `not requested` | `URNETWORK_EXTENDER_DNS53=off` turned UDP 53 off. |
| `disabled by setting` | `extender-udp53 off` turned it off. |

Providers that predate this show `not reported` in `top` when UDP 53 is not bound.

## Private extenders

A private extender accepts only clients that present a shared secret. Use it to connect a provider to an extender you control without asking the platform to list it.

**Make this host a private extender.** Give it one or more shared secrets, one per line:

```sh
printf '%s\n' "$SECRET" | urnet-tools extender secrets set
urnet-tools extender secrets set --from-file /etc/urnetwork/extender-secrets
urnet-tools extender secrets status
urnet-tools extender secrets clear
```

The secrets are stored in `.provider.extender.secrets` in the provider state directory (mode 0600) and never appear in argv, logs, status or metrics. `clear` returns the host to an open extender. Startup variables: `URNETWORK_EXTENDER_SECRETS` (comma or newline separated), `URNETWORK_EXTENDER_SECRETS_FILE`, and the state file from the command above, which wins over both. A configured source that cannot be read or has no secrets stops the extender role from starting instead of falling back to open.

A private extender skips public activation, public discovery and public gossip, so the platform does not list it. A listing the platform made before the switch stays valid until it expires (about 24 hours). The extender still answers ordinary DNS queries on UDP 4053 and UDP 53 without a secret; firewall those ports or turn the carriers off as described above. The shared-secret check limits who can relay traffic through the extender; it is not strong authentication of the client.

**Point the direct slot at a private extender.** Give the provider the extender's address and its secret (from stdin) or a file of `<ip> <secret>` lines:

```sh
printf '%s\n' "$SECRET" | urnet-tools extender private set 192.0.2.10
urnet-tools extender private set --from-file /etc/urnetwork/private-extenders
urnet-tools extender private status
urnet-tools extender private clear
```

The override is stored in `.provider.extender.private` (mode 0600). Startup variables, highest precedence first after the state file: `URNETWORK_PRIVATE_EXTENDER_FILE`, `URNETWORK_PRIVATE_EXTENDER_ADDRESS` with `URNETWORK_PRIVATE_EXTENDER_SECRET`, then `URNETWORK_PRIVATE_EXTENDERS` (comma or newline separated `<ip> <secret>` or `<ip>=<secret>` entries).

While the override is set, the direct slot's platform connection and the provider's JWT refresh dial only the configured private extenders. The direct slot runs the single legacy platform transport instead of the family-pinned IPv4 and IPv6 transports, because those cannot carry manual extenders; `ip-version` is stored but does not switch the running group until the override is cleared. Proxy slots are not changed. A configured override that cannot be read stops the direct slot from starting rather than dialing the platform directly; `urnet-tools extender status` shows the error. `urnet-tools extender private clear` returns the direct slot to normal discovery.

## Camouflage

The extender runs connect's camouflage role on the TCP carrier. A client that holds the extender's camouflage key sends a hello that looks like a visit to a borrowed site, and the extender recognizes it. Legacy clients connect as before.

The provider checks each borrowed name at start and every six hours, from the host's own address. It publishes its camouflage key only while at least one name passes. **The list of borrowed names bundled in this build is empty**, so no key is published yet. The log then reads:

```text
🌉 [extender] camouflage: on, splice false, revalidating borrowed names every 6h0m0s
🌉 [extender] camouflage: authenticated_rollout, not covered: no_verified_target; ...
```

The splice (forwarding other visitors to the borrowed site) is off. Turn the camouflage role off with:

```sh
urnet-tools set extender-camouflage off
```

The role restarts. A provider on a proxy runs no extender and no camouflage role. Only the direct slot does.

## Seed mirrors

A seed is a small signed list of extenders. A provider whose directory holds no usable extender, and that cannot reach the platform, can fetch one from a mirror. Setting a mirror separately permits these requests even when API recovery is off. The mirror sees your public address and the request. With recovery on, the provider can also check the mirror after three consecutive failed requests through known relays. There is no mirror by default.

```sh
urnet-tools set extender-seed-mirrors 'https://mirror.example/v1/seed.bin@192.0.2.10'
urnet-tools set extender-seed-mirrors off
```

Give up to 16 mirrors, separated by commas. The part after `@` is an IPv4 or IPv6 address, with an optional port (`[2001:db8::1]:443`). The provider dials that address and does not resolve the name. TLS still checks the certificate for the name.

The provider first asks the platform. When the platform does not answer, it applies the seed it accepted before, then asks the mirrors. A pass that helps nothing is tried again after one minute, doubling to one hour. Each wait is spread by up to a quarter, so a fleet does not retry on one schedule. A mirror request uses the browser TLS hello with `http/1.1` and a browser User-Agent, or Go's hello when `tls-hello` is off. The mirror name is still sent in the clear, so put a mirror on a common, shared host name and not on a name used only for this. One mirror can read at most 128 KiB in a pass, and every mirror is tried once before any is tried again.

A seed is used only when it is signed by the platform's root key. The accepted seed is kept in `extender_seed.json` in the state directory.

A seed refills the extender directory, which discovery and probes use. The provider's own platform connection does not dial extenders from the directory, so a seed does not by itself restore a blocked platform connection.

## Prepare the host with `urnet-tools extender setup`

```sh
urnet-tools extender setup
urnet-tools extender setup --dry-run
urnet-tools extender setup --yes --route=sysctl
urnet-tools extender setup --route=sysctl
```

`urnet-tools extender setup` checks whether TCP 443 is occupied, whether the provider binary can bind it, and whether the host firewall allows the required and optional ports. It prints the exact commands and asks before changing anything. Only explicit `--yes` (`-y`) or `--force` approval skips that confirmation; non-interactive setup without either flag does not apply changes. FreeBSD setup is untested this release and print-only: it prints the `sysctl` command and its undo, and makes no changes. Regular providing on FreeBSD is unaffected.

1. **Port 443 occupancy.** Checks whether another process holds TCP 443 and stops if it does. If the holder is hidden from an unprivileged user, setup checks again after elevation.
2. **Low-port bind privilege.** On Linux, setup selects the route before it checks whether the route is already configured. Interactive setup offers three choices: sysctl (recommended on single-purpose hosts), a binary file capability (`setcap cap_net_bind_service=+ep`), or skip. Unattended setup must name `--route=sysctl|capability|skip`, even with `--yes`.
   - **sysctl route.** Setup writes `net.ipv4.ip_unprivileged_port_start=443` to `/etc/sysctl.d/99-urnetwork-extender.conf`. If that file already exists, setup first saves its contents and mode in `/etc/sysctl.d/99-urnetwork-extender.conf.pre-urnetwork`. That name does not end in `.conf`, so sysctl.d ignores it.
   - **Undo.** The printed recovery restores the backup with `sudo mv /etc/sysctl.d/99-urnetwork-extender.conf.pre-urnetwork /etc/sysctl.d/99-urnetwork-extender.conf`. A drop-in that setup newly created is removed instead. When the prior live value is known, recovery then restores it with `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=<prior value>`. When it is unknown, recovery prints `sysctl net.ipv4.ip_unprivileged_port_start` and asks you to set your distribution's value (usually 1024). It never guesses a number.
   - **What counts as configured.** A live value of 443 or less counts only if a sysctl configuration file also keeps that threshold. Setup reads the files the way systemd does: `/etc/sysctl.d`, `/run/sysctl.d`, `/usr/local/lib/sysctl.d`, `/usr/lib/sysctl.d` and `/lib/sysctl.d`, then `/etc/sysctl.conf`. A file name in an earlier directory hides the same name in a later one. The last assignment in name order wins. If the live value is low but not persisted, setup offers to write the drop-in.
   - **Leftover capability.** If the binary still carries a bind capability, setup warns that the running provider stays non-dumpable and may be unreadable to the updater. It prints `sudo setcap -r <binary>`. It offers automatic removal only as root on a TTY, with separate consent. That command removes all file capabilities, so setup refuses automatic removal when others are present. Removing the capability needs a provider restart or handoff to affect the running process.
   - **FreeBSD.** Setup prints temporary `reservedhigh=0` and undo commands for the operator. This removes privileged-port protection for all users. The temporary change does not edit `/etc/sysctl.conf`. For a non-root provider, status also requires the setting to persist there. Manage any persistent change and its undo yourself.
3. **Host firewall rules.** On supported platforms, inspects the active local firewall for TCP 443, UDP 443 and UDP 4053 and plans missing rules. UDP 53 is optional and user-managed. On FreeBSD, apply and undo pf or ipfw rules yourself using your ruleset's procedure.
4. **Confirmation gate.** If elevation is needed, interactive setup first asks to re-run under sudo. It forwards the uniquely resolved `--unit` or `--state-dir` and the elevated child refuses if the provider identity changed; it never reselects all providers as root. If the set cannot be represented uniquely, it refuses and prints the exact inventory command to run before choosing an explicit target. The elevated run rechecks the host, prints its current plan and asks `Execute these commands? [y/N]:` before applying it. Only explicit `--yes` (`-y`) or `--force` approval permits non-interactive changes. Without either flag, non-interactive setup does not apply changes. `--dry-run` (`-n`) prints the plan without applying it. When a manual elevated rerun is needed, setup prints the command with the bound provider selector.
5. **Bind verification.** On Linux, after capability checks, runs `<provider-binary> --extender-bind-probe` as the provider's user (`sudo -n -u <user>`) when TCP 443 is free to confirm a live low-port bind. When the running provider already holds TCP 443 or the probe cannot run without a password prompt, `setup` states plainly that the live TCP 443 bind was not tested.

Docker containers are not modified by `extender setup`; publish the ports on `docker run` or use `--network host` as shown below, and allow the ports in the host firewall.

## Router port mapping

A provider behind a home or mobile router has no public IPv4 address, so nothing outside can reach TCP 443 even though the extender holds it. The extender asks the router to forward its ports. It tries PCP, then NAT-PMP, then UPnP IGD, and asks for TCP 443, UDP 443 and UDP 4053 when they are bound. It never asks for UDP 53. The mapping is on by default, and a host with a public IPv4 address maps nothing.

The router may give an external port other than the internal one. The IPv4 activation offers the port the router gives. The IPv6 activation offers the bound ports, because no mapping touches IPv6. The first activation waits up to 15 seconds for the router's answer. The extender renews the mappings and removes them when it stops. If a restart of a carrier changes which ports are bound, the extender replaces the mappings to match.

`urnet-tools extender status` shows a `Port mapping` row, and the `[health][extender]` line ends the ports part with `port mapping: ...` while the mapping is on. A router that does not answer is a warning only. The extender keeps serving on the bound ports.

To turn it off, set `URNETWORK_PORT_MAPPING=0` or start the provider with `--no-port-mapping`. With `provide --all-operators` the flag reaches every operator child. Some routers keep UPnP off. Enable it in the router's settings, or forward the three ports by hand.

## The firewall

Opening a port in the provider does not open it on the host. If the host has a firewall, allow what you want:

Use whichever matches your host. Only TCP 443 is required; the UDP lines are optional.

```sh
# ufw (Ubuntu, Debian)
sudo ufw allow 443/tcp
sudo ufw allow 443/udp
sudo ufw allow 4053/udp

# firewalld (RHEL, Alma, Rocky, Fedora)
# Setup adds missing runtime and permanent rules separately. It does not reload.
sudo firewall-cmd --zone=public --add-port=443/tcp
sudo firewall-cmd --permanent --zone=public --add-port=443/tcp
sudo firewall-cmd --zone=public --add-port=443/udp
sudo firewall-cmd --permanent --zone=public --add-port=443/udp
sudo firewall-cmd --zone=public --add-port=4053/udp
sudo firewall-cmd --permanent --zone=public --add-port=4053/udp

# iptables (plain)
sudo iptables -I INPUT -p tcp --dport 443 -j ACCEPT
sudo iptables -I INPUT -p udp --dport 443 -j ACCEPT
sudo iptables -I INPUT -p udp --dport 4053 -j ACCEPT
sudo ip6tables -I INPUT -p tcp --dport 443 -j ACCEPT   # for IPv6, repeat the rules with ip6tables

# nftables (adjust the table and chain names to your ruleset)
sudo nft add rule inet filter input tcp dport 443 accept
sudo nft add rule inet filter input udp dport '{ 443, 4053 }' accept
```

`iptables` and `nft` rules added this way are lost at reboot. Save them with your distribution's tool (`sudo netfilter-persistent save` on Debian and Ubuntu, `sudo service iptables save` on RHEL-style hosts, or write them into `/etc/nftables.conf`). ufw and firewalld (with `--permanent`) already persist. If you also have IPv6 enabled, make sure the rule covers it: ufw and firewalld cover both families by default, plain `iptables` does not. Other firewalls (a Windows host, a cloud provider's panel) need the equivalent inbound TCP 443 rule.

### Cloud providers block inbound ports by default

Most clouds put a second firewall in front of your VM, and it blocks inbound traffic until you allow it. Opening the port inside the VM is not enough; you must also allow inbound **TCP 443** (and optionally UDP 443 and UDP 4053) there:

- **Oracle Cloud (OCI):** the subnet's security list or the instance's network security group. Oracle's Ubuntu images also ship with their own `iptables` rules that reject inbound ports, so you usually need the host rule as well.
- **Google Cloud (GCP):** a VPC firewall rule allowing the ports to the instance (by network tag or service account). Ingress is denied by default.
- **AWS:** the instance's security group (and the subnet's network ACL if you changed the default).
- **Azure:** the network security group on the NIC or subnet.
- **Other hosts:** look for a "firewall", "security group" or "network rules" panel in the provider's dashboard.

Allow IPv6 separately if the provider's rules are per address family (GCP and AWS rules are; add an IPv6 source range `::/0` alongside IPv4 `0.0.0.0/0`). If activation works for IPv4 but not IPv6, or the log says the UDP ports did not answer, this is the first place to look.

A router in front of a home or office host needs the ports forwarded to it. A host behind carrier-grade NAT cannot receive inbound connections. It can be an extender only over the [webrtc carrier](#webrtc-carrier), when hole punching works through that NAT.

You can tell what the platform could reach from the activation warning. For example, `the platform left out udp 443 (quic)` means that carrier failed the platform's probe even though the family activated. Check the named port in the host firewall and any cloud security group. The health line and status continue to show it as `bound, probe failed`. The next renewal retries it; a ✅ line says when the platform accepts it.

## IPv6

IPv6 activates separately. It needs a **public IPv6 address and a working IPv6 route out**. A host with an IPv6 address but no default route cannot reach the platform over IPv6, and the attempt times out after about a minute:

```text
🌉❌ [extender] IPv6 activation try 1 failed after 60.2s: the platform did not answer in time
```

Check on the host: `ip -6 route show default` should print a route, and `curl -6 https://api.bringyour.com/hello` should answer. If either fails, fix the host's IPv6 networking (your provider's gateway setting); the extender cannot work around it. IPv4 is unaffected.

## What the extender will forward

An extender forwards client traffic only to hosts on its allow list (the DNS carrier above is separate). The platform's own hosts are allowed by default: for `api.bringyour.com` that is `bringyour.com` and `*.bringyour.com`. This is required, because the platform's proof forwards a request to its own API host through the extender, and an extender that refuses it can never be listed.

`URNETWORK_EXTENDER_ALLOWED_HOSTS` adds more. It is a comma-separated list of exact hostnames and `*.domain` wildcards, and it is added to the platform's hosts, never in place of them:

```sh
URNETWORK_EXTENDER_ALLOWED_HOSTS='example.com,*.example.org'
```

A forward dial also passes the provider-local rule. The extender does not forward to the addresses of its own host or to the host's own small subnet, whatever the allow list says. See [Configuration](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration) for the widths.

## Docker

The default run command in [Docker Deployment](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Docker-Deployment) publishes no ports, so the extender could not be reached.

### Check the host first

Before configuring Docker for IPv6, verify that the host itself has working IPv6:

```sh
ip -6 addr show scope global
ip -6 route show default
curl -6 -fsS https://api.bringyour.com/hello
```

- `ip -6 addr show scope global` must show at least one global `inet6` address (not only `fe80::` link-local).
- `ip -6 route show default` must print a default route.
- `curl -6 -fsS https://api.bringyour.com/hello` must answer.

If any of these fail, fix the host's IPv6 networking first. Docker cannot route IPv6 out if the host has no IPv6 route.

### Three ways to run the container

Tested with Docker 26 on Debian 13.

**1. Host networking (simplest, IPv4 and IPv6).** The container uses the host's addresses and ports directly, with no Docker NAT or port mapping.

```sh
docker run -d --name=urfix --pull=always --restart=unless-stopped \
  --network host --cap-add=NET_ADMIN --cap-add=NET_RAW \
  -e AUTH=authcode -e AUTHCODE='YOUR_AUTH_CODE_HERE' -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

Compose form:

```yaml
services:
  urnetwork:
    image: ghcr.io/full-bars/urnetwork-3.23-fix:latest
    restart: unless-stopped
    network_mode: host
    cap_add: [NET_ADMIN, NET_RAW]
    environment:
      AUTH: authcode
      URNETWORK_AUTH_CODE: "YOUR_AUTH_CODE_HERE"
      HOST_HOSTNAME: my-host
    volumes:
      - urnetwork_data:/root/.urnetwork
volumes:
  urnetwork_data:
```

**2. Published ports on the default bridge.** Without IPv6 enabled in the daemon config, the default Docker bridge has no IPv6 and only IPv4 activates. To enable IPv6 on the default bridge, edit `/etc/docker/daemon.json` and restart Docker:

```json
{
  "ipv6": true,
  "fixed-cidr-v6": "fd00:d0c:1::/64"
}
```

`fd00:d0c:1::/64` is an example of a private (ULA) subnet. A routed prefix of your own also works. In current Docker Engine (27 and later), `ip6tables` is enabled by default and `"experimental": true` is no longer needed. Restart Docker after saving:

```sh
sudo systemctl restart docker
```

Then run the container with published ports:

```sh
docker run -d --name=urfix --pull=always --restart=unless-stopped \
  --cap-add=NET_ADMIN --cap-add=NET_RAW --sysctl net.ipv4.ip_forward=1 \
  -p 443:443 -p 443:443/udp -p 4053:4053/udp \
  -e AUTH=authcode -e AUTHCODE='YOUR_AUTH_CODE_HERE' -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

Compose form. Compose normally creates its own network, which the daemon setting above does not change, so this example sets `network_mode: bridge` to use the default bridge. It gets IPv4 and IPv6, or IPv4 only if daemon IPv6 is off:

```yaml
services:
  urnetwork:
    image: ghcr.io/full-bars/urnetwork-3.23-fix:latest
    restart: unless-stopped
    network_mode: bridge
    cap_add: [NET_ADMIN, NET_RAW]
    sysctls:
      net.ipv4.ip_forward: "1"
    ports:
      - "443:443"
      - "443:443/udp"
      - "4053:4053/udp"
    environment:
      AUTH: authcode
      URNETWORK_AUTH_CODE: "YOUR_AUTH_CODE_HERE"
      HOST_HOSTNAME: my-host
    volumes:
      - urnetwork_data:/root/.urnetwork
volumes:
  urnetwork_data:
```

**3. User-defined IPv6 network.** You can enable IPv6 on a custom bridge network without changing `/etc/docker/daemon.json`. Create the network with `--ipv6`. Docker then picks a private `/64` subnet, or you can pass your own with `--subnet`:

```sh
docker network create --ipv6 urnet-v6
docker run -d --name=meso-extender --pull=always --restart=unless-stopped \
  --network urnet-v6 --cap-add=NET_ADMIN --cap-add=NET_RAW --sysctl net.ipv4.ip_forward=1 \
  -p 443:443 -p 443:443/udp -p 4053:4053/udp \
  -e AUTH=authcode -e URNETWORK_AUTH_CODE='YOUR_AUTH_CODE_HERE' -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

Compose form with `enable_ipv6: true`:

```yaml
services:
  urnetwork:
    image: ghcr.io/full-bars/urnetwork-3.23-fix:latest
    restart: unless-stopped
    networks:
      - urnet-v6
    cap_add: [NET_ADMIN, NET_RAW]
    sysctls:
      net.ipv4.ip_forward: "1"
    ports:
      - "443:443"
      - "443:443/udp"
      - "4053:4053/udp"
    environment:
      AUTH: authcode
      URNETWORK_AUTH_CODE: "YOUR_AUTH_CODE_HERE"
      HOST_HOSTNAME: my-host
    volumes:
      - urnetwork_data:/root/.urnetwork
networks:
  urnet-v6:
    enable_ipv6: true
volumes:
  urnetwork_data:
```

The published-port examples do not publish UDP 53. If you want it and the host port is free, add `-p 53:53/udp` to `docker run` or `"53:53/udp"` to the Compose ports list. Manage the host firewall yourself. Host networking uses the host's ports directly.

### Check IPv6 inside the container and in the logs

The image includes `ip` and `curl`. Check that the container has a non-link-local IPv6 address, a default IPv6 route, and can reach the platform over IPv6:

```sh
docker exec meso-extender ip -6 addr show
docker exec meso-extender ip -6 route show default
docker exec meso-extender curl -6 -fsS https://api.bringyour.com/hello
```

Then check the extender log lines with `docker logs meso-extender | grep 🌉` (if `URNETWORK_RAMLOGS=1` is set, read `/dev/shm/urnetwork.log` inside the container instead). Look for these lines from the [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md):

- Startup:
  `🌉✅ [extender] activation started: this host now asks the platform to list it for IPv4 and IPv6. Each family is tried separately; results are logged as they happen.`
- IPv6 activation succeeded:
  `🌉✅ [extender] IPv4 is now activated on try 1. The platform can reach this host over IPv4.` (same format for `IPv6`)
- IPv6 activation failed:
  `🌉❌ [extender] IPv6 activation try 1 failed after 1.1s: <reason>`
  `🌉❌ [extender] IPv6 failed for the first time. Check that inbound TCP 443 reaches this host and that it has a public IPv6 address.`
- Periodic status (`[health][extender]`, every few minutes):
  Look for `IPv6 ACTIVE` (or `IPv6 not active (failed): no public IPv6 address, next try 17:23`) in the `🌉❤️ [health][extender]` line.

### Firewall and common failure causes

- **Host firewall and cloud security groups.** Docker's `ip6tables` rules handle container NAT and port forwarding, not your cloud security group or host firewall input policy. Allow inbound TCP 443 (and optionally UDP 443 and UDP 4053) from `::/0` on the host firewall and in any cloud firewall panel.
- **No IPv6 on the container interface.** `ip -6 addr show` inside the container shows only `::1` and `fe80::`. Check that `--network host`, `daemon.json` IPv6 settings (after restarting Docker), or `--network urnet-v6` (`enable_ipv6: true` in Compose) is active.
- **No default IPv6 route or host IPv6 broken.** `curl -6 -fsS https://api.bringyour.com/hello` fails inside the container. Test the same command on the host first.
- **`ip6tables` disabled or module missing.** If `ip6tables: false` is set in `/etc/docker/daemon.json`, Docker does not add IPv6 port-mapping or NAT rules. On hosts using legacy `iptables`, ensure the `ip6_tables` kernel module is loaded.

### Known limitations

- The Docker RAM log follower may replay retained lines after the log is trimmed.
- A hot-swap candidate can race the old provider while it still holds a listening socket. This release does not fix that race.

In every case:

- The auth code is single-use. Keep `/root/.urnetwork` on a persistent volume: after the first start the saved login is used (`-e AUTH=authcode` with no code works), and the volume also keeps the extender identity and listing.
- No extender variable is needed. To keep the role off in a container, set `-e URNETWORK_EXTENDER=off`.
- Read the state with `docker logs <container> | grep 🌉` (the `[health][extender]` line repeats every few minutes). Control the role with the environment variable `URNETWORK_EXTENDER`.
- The port also has to be open on the host's firewall and forwarded by whatever sits in front of the host.

## Reading the log

Every extender line starts with a 🌉. A line that reports an outcome adds a mark: ✅ worked, ⛔ the platform refused, ❌ failed, ⚠️ a warning. `grep 🌉` finds all of them and `grep '🌉❌'` every failure. For the full list see the [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md).

When the role starts:

```text
🌉✅ [extender] started (startup; setting from default). It listens for censored clients on tcp 443 (required), then udp 443 and dns 4053, then asks the platform to list this host.
🌉✅ [extender] ready — serving on tcp, quic and dns; forwards allowed for 2 hosts
🌉✅ [extender] activation started: this host now asks the platform to list it for IPv4 and IPv6. Each family is tried separately; results are logged as they happen.
🌉✅ [extender] IPv4 activation try 1 worked in 10.2s
🌉✅ [extender] IPv4 is now activated on try 1. The platform can reach this host over IPv4.
```

When it is off, it says why once at startup and how to turn it back on:

```text
🌉 [extender] off: turned off by control socket (urnet-tools extender off). Turn it back on with: urnet-tools extender on
```

The periodic `[health][extender]` line summarises everything:

```text
🌉❤️ [health][extender] serving | tcp 443 bound, udp 443 bound, dns 4053 bound | IPv4 ACTIVE 203.0.113.5; tcp 443 bound, accepted; udp 443 bound, probe failed; dns 4053 bound, probe failed | IPv6 not active (failed): no public IPv6 address, next try 17:23; tcp 443 bound, not confirmed; udp 443 bound, not confirmed; dns 4053 bound, not confirmed | connections now 2, requests served 24h 120, 7d 800, lifetime 5000
```

The role also exports its state to Prometheus. Turn metrics on with `urnet-tools metrics on` and read the `urnet_extender_*` series: `urnet_extender_enabled`, `urnet_extender_state{state=...}` with one series per state (`off`, `starting`, `serving`, `tcp_unavailable`, `unavailable`, `error`, `closed`), `urnet_extender_carrier_listening{carrier=...}`, `urnet_extender_carrier_listen_error{carrier=...}`, `urnet_extender_dns53_state{state=...}` with one series per state (`bound`, `disabled`, `address_in_use`, `permission_denied`, `unknown`, `not_requested`, `pending`), `urnet_extender_requests_total{service=...}`, `urnet_extender_refused_total{stage=...}`, `urnet_extender_carrier_requests_total{carrier=...,outcome=...}`, `urnet_extender_carrier_refused_total{carrier=...,stage=...}`, `urnet_extender_tcp_retry_total` and `urnet_extender_connections_active`.

`serving on tcp` means the process bound the port inside itself. **ACTIVE** means the platform proved the host from the outside and listed it. Neither tells you that a particular client is using it; the live client count and the request totals do.

## When it is not working

| What you see | What it means | What to do |
|---|---|---|
| `the tcp carrier on port 443 ended and will be rebuilt: …` | A carrier stopped while serving. The provider binds it again by itself. | Nothing, unless the line repeats. A `is serving again` line follows. |
| `accept on tcp port 443 failed, …, retrying` | The host is short of a resource, often file descriptors. | Raise the open file limit if it repeats. |
| `CANNOT USE tcp 443 … address already in use` | Something else holds TCP 443 (often caddy or nginx). | Stop or move it. The extender retries every 3 minutes by itself. |
| `CANNOT USE tcp 443 … permission denied` | The provider may not bind below 1024. | Configure `net.ipv4.ip_unprivileged_port_start=443` via `urnet-tools extender setup` (sysctl route), or run `sudo setcap cap_net_bind_service=+ep <provider binary>` (capability route), or run as root. |
| `bound, not confirmed` | The port is bound, but the platform's answer for this IP family does not say yet whether it accepted the carrier. | First check that the family is active in the same health line. If it says `IPv4 ACTIVE` or `IPv6 ACTIVE`, wait for the platform's answer. The status becomes `bound, accepted` once it arrives. If the family says `not active`, such as an IPv6 family on a host with no public IPv6 address, the status stays as it is until the family activates. |
| `bound, not checked since restart` | The port is bound, and the saved record from before the restart does not say what the platform accepted or refused. | Normal after upgrading from an older version. The restart post to the platform answers within about half an hour, and the status becomes `bound, accepted` or `bound, probe failed`. |
| IPv4 ACTIVE, `bound, probe failed` | The named carrier was left out after its probe failed. | Check that port in the host firewall and any cloud security group. The next renewal retries it. |
| IPv4 ACTIVE, `bound, left out by the platform (probe failed)` | The named carrier was left out after its probe failed. | Check that port in the host firewall and any cloud security group. The next renewal retries it. |
| `port mapping: the router did not open the extender's ports: …` | The router has UPnP, NAT-PMP and PCP off, or sits behind another NAT. | Enable UPnP in the router, or forward TCP 443, UDP 443 and UDP 4053 by hand. The extender serves on the bound ports meanwhile. || `dns 53 unavailable … address already in use; keeping 4053` | Another resolver holds UDP 53. | Nothing to do, 4053 serves. `URNETWORK_EXTENDER_DNS53=off` silences it. |
| IPv6 `failed … did not answer in time` | No IPv6 route out, or inbound IPv6 blocked. | `ip -6 route show default` and `curl -6 https://api.bringyour.com/hello` on the host. |
| `the platform says this extender key belongs to ANOTHER network` | The identity file was copied from another box or account. | Stop the provider, delete `~/.urnetwork/.provider.extender.key`, start it again. |
| A family stays `waiting` | TCP 443 is not bound, the platform asked it to wait, or direct providing is off. | Read the status line; it says which. |
| `elevated extender setup target changed after discovery; refusing to configure any provider` | Root resolved a different provider than the one you inspected. The sudo command that setup prints carries the inspected identity, so root refuses a same-named unit owned by another user. Root also refuses when it cannot list a stopped user unit through its user manager. | Safe, nothing was changed. Check `sudo urnet-tools providers --all`, then run the printed command again with an explicit `--unit` or `--state-dir`. |
| `off: direct providing is disabled` | `urnet-tools direct off` is set. | `urnet-tools direct on`. |
| `FAILED to start: <reason>` | The role failed for a reason other than a port. | The provider keeps providing and retries every 15 seconds; fix the reason shown. |

## FAQ

**Does it earn?** A contract that comes through an extender counts the extender as one of its hops, and each hop is credited 1/n of the contract's usage, so the bytes an extender relays can earn it a share. It is a public service like a Tor bridge. The network operator announced on 2026-11-12 an extender pool for SN25. The announced start is epoch 9, which began on 2026-12-04. An extender in the pool can earn alpha, whose value changes and can fall. At the end of an epoch, an extender is eligible only if it is in the active pool, has an address that passes the five-minute challenge, has a payout wallet, stays outside a top-level miner's fleet and stays off the operator's own networks. From 2026-11-12 an extender also counts as a contract hop only when it can have relayed that contract. Read the [extender pool notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-12-extender-pool.md), the [relay share notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-12-extender-relay-share.md), the [WebRTC relay notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-16-webrtc-extender-relay-share.md) and the [December 1 correction](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-12-01-epoch-7-root-and-epoch-8-zero-price.md) before you rely on this, because the operator sets the rules and can change them. This release adds no support for the pool.

**Can a proxy be an extender?** No. The platform dials the address it sees; for a proxy that is the proxy's server, where nothing of this provider listens. Only the host the provider runs on can be an extender.

**Can I run more than one on a box?** Only one process can hold TCP 443 on an address, so one extender per address.

**Does restarting cost anything?** Each family asks the platform once more after a restart, spread over the next 30 minutes. That counts toward the platform's 6 per hour per family. A still-valid listing keeps showing ACTIVE meanwhile.
