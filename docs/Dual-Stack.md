# Dual-Stack and IPv6 Support

Plain-language answer to "are we dual stack, and what does that mean per proxy?"

## The short version

The provider supports both IPv4 and IPv6. By default there is exactly one gap: when the
provider dials **through a proxy**, it resolves the target to IPv4 first and
hands the proxy an IPv4 address. So a proxy that could use IPv6 still carries
that session over IPv4. The `proxy_target_family` setting removes this gap. Set it to `proxy` and the proxy resolves the hostname and picks the family.

Nothing needs to be configured for this today, and it does not affect earnings.

## What works today

- **The provider's own platform connection** runs both families. The v33 line
  has family-pinned v4 and v6 transports; both are attempted, and IPv4 stays
  the primary control plane.
- **The proxy data plane** understands both families. The SOCKS5 UDP packet
  format carries IPv4 and IPv6 destinations (`socks5_udp.go` accepts both ATYP 1
  and 4). For a proxied identity, the provider relays IPv6 UDP only through a
  proxy whose background check measured IPv6 for TCP and UDP, with the UDP exit
  address equal to the TCP exit address. Every other proxy refuses an IPv6
  destination at once with `proxy udp: ipv6 destinations are not relayed`, and
  the provider logs `client udp refused`. `urnet-tools set proxy-udp-ipv6 off`
  restores the refusal for every proxy.
- **Clients reaching a proxy over IPv6** works when that proxy's endpoint is
  registered/advertised that way; the provider does not block it.
- **The direct identity** is dual stack, with IPv4 primary and IPv6 as a
  per-dial fallback. IPv4 is never demoted.

## The one gap: the provider's egress *through* a proxy

By default in this line, `ProxySettings.NewDialContext` resolves a
hostname target itself, with an **A (IPv4) query only**, and rewrites the
SOCKS5 CONNECT target to an IPv4 literal (`net.go`, `lookupProxyTarget`). The
proxy therefore never chooses the family for that connection.

Consequences:

- A box with 4,000 proxies runs one client per proxy, but every proxied
  platform session is IPv4, regardless of what the proxies support.
- IPv6 still works for the provider's own connection and for clients reaching a
  proxy over v6; it is the provider's egress through the proxy that is pinned.
- This is **not** part of the platform's modern-provider gate, which looks for
  post-quantum encryption and resizable transfer windows (both shipped).

The local resolution was deliberate: it shares a DNS cache across burst dials
and bounds a bad resolver with a short DoH timeout, so thousands of warmup
dials cannot stall behind DNS. The plain-DNS fallback behind DoH rotates its
configured servers one entry per resolver attempt, and that rotation is per
lookup rather than per process, so one lookup's attempts walk consecutive
entries of the paired v4-then-v6 list however many other lookups resolve at
the same time.

## A proxied identity that the platform sees as dual stack

The platform decides a provider's address family from its platform connections: a connection declares a family and the platform records the family it arrived on. A proxied identity holds one connection without a declaration, which the platform counts as IPv4. Clients that need IPv6 therefore never reach it.

When the background UDP sweep measured that a proxy carries IPv6, its identity gets one extra platform connection pinned to IPv6 and dialed through the same proxy. The pinned dial hands the IPv6-only platform name to the proxy, so the proxy reaches the platform over IPv6 and the platform sees the proxy's IPv6 exit. The identity's own connection is never touched. The extra connection starts and stops beside it.

The extra connection starts when the cached measurement shows IPv6 for TCP and one of these holds:

- IPv6 UDP works with matching exit addresses and the IPv4 UDP relay is ok.
- The proxy has no UDP relay at all. The platform then labels the provider dual stack with TCP only, and the identity refuses UDP flows at once.

The provider does not see which family the proxy used for the name. The pin relies on the platform's IPv6 service name having only an AAAA record. A name with both records could let a proxy connect over IPv4, and a SOCKS5 CONNECT reply does not say which family it used. The platform decides the family from the exit it observes.

A proxy with IPv4 UDP but a failing IPv6 UDP relay stays as it is, because the platform would drop its IPv6 label before it dropped UDP. Matching IPv6 exits do not qualify a proxy when its IPv4 UDP check reports an exit mismatch. A proxy that has IPv6 only, with no IPv4 egress, is not covered yet.

The connection needs two new measurements in a row to start. It stops after two consecutive disqualifying observations, so a proxy that changes its answer does not flap. It also stops on the first poll after the IPv4 UDP evidence or the IPv6 evidence expires. `urnet-tools set proxy-dualstack off` is an emergency switch that stops every extra connection and keeps them off. It is on by default. `urnet_proxy_ipv6_transports` shows how many identities hold one.

## Let the proxy choose the family

The `proxy_target_family` setting is live. The v2026 engine passes the hostname straight to the proxy. With `proxy`, this line does the same. SOCKS5 carries the domain name and the **proxy's** resolver picks A or AAAA. To turn it on, run:

```sh
urnet-tools set proxy-target-family proxy
```

To return to the default, run `urnet-tools set proxy-target-family v4`. The change applies to the next dial. Connections that are already open keep their address, so no session drops. Try it on one node first, because it changes how every proxied dial resolves DNS.

Keep these points in mind:

1. The proxy's resolver becomes authoritative. A proxy with broken DNS now fails where local IPv4 resolution used to save it.
2. SOCKS5 never reports the upstream family. To prove that a proxy can use IPv6, you need a probe through it.

The [Configuration](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration) guide lists the setting and the `URNETWORK_PROXY_TARGET_FAMILY` startup default.

## Providers without UDP or IPv6 are offered for the traffic they carry

On 2026-11-13 the network operator announced a change to provider selection. It takes effect with the operator's next server release and the next app releases. Read the [full notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-13-providers-without-udp-or-ipv6.md).

The operator's quality probe loads test sites through every provider about every 24 minutes and judges each provider on its checks of the last 8 hours. Where a site serves HTTP/3, the probe loads it over HTTPS (TCP) and over HTTP/3 (QUIC, which runs over UDP). Where a provider's connections prove IPv6, it loads the site over IPv6 as well. A check passes only when every load passes, and at least 4 in 5 checks must pass. So a provider that carried TCP and IPv4 well but no UDP, or whose IPv6 failed, failed its checks and clients were offered it rarely. On 2026-11-12 about 20,700 providers failed only because of their HTTP/3 loads.

After the change clients are offered these providers for the traffic they carry:

- A provider whose checks failed only over HTTP/3 (UDP) is offered for TCP traffic. Clients never send it UDP.
- A provider whose connections prove IPv6 and whose checks failed only over IPv6 is offered for IPv4 traffic.
- A provider with no failed check over UDP or IPv6 is offered for both, as before.
- A provider that regains UDP or IPv6 is offered for it again within 8 hours, when its failed checks leave the window.

Apps from before these releases keep the old selection, so these providers gain traffic as the apps update. Scoring, weights and payouts do not change. Pool rewards are still split by completed usage.

### What it means for this fleet

- A proxy with no UDP relay fits the first case, because the identity's UDP cannot leave through that proxy. The provider already logs it as `no udp relay ... tcp only` (see the Proxy UDP Relay Check in `LOG_REFERENCE.md`). As I read the notice, such an identity can now earn TCP traffic.
- A host that blocks UDP can carry UDP again. Fix the network and update the provider, because the notice says some older builds do not route UDP.
- There is no setting to change. The provider's status in the apps shows how many of its checks failed only over HTTP/3 or only over IPv6, and what it is offered for.

## Containers

A container has only the IPv6 that Docker gives it. The default Docker bridge is IPv4 only, so a provider on it runs IPv4 only, even when the host has working IPv6. First make sure the host itself has a default IPv6 route, then pick one of these:

1. Host networking (`--network host`) is the simplest. The container uses the host's addresses.
2. Enable IPv6 on the default bridge in `/etc/docker/daemon.json`, then restart Docker.
3. Create a network with `docker network create --ipv6` and run the container on it.

The [Docker section of the Extender guide](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender#docker) has the `docker run` and Compose examples for all three. They apply to every provider container, with or without the extender role.

Check the result from inside the container:

```sh
docker exec <container> ip -6 addr show
docker exec <container> ip -6 route show default
docker exec <container> curl -6 -fsS https://api.bringyour.com/hello
docker logs <container> 2>&1 | grep '\[ipv6\]'
```

With option 2 or 3 and a private (`fd00::/8`) subnet, the startup log can say `the v6 pin holds until a global v6 address appears (probe: v6-source-not-global)`. The check behind that line is stricter than the one the IPv6 connection uses. Read the later `[ipv6] family transports` line to see what the IPv6 connection does.

A proxied identity reaches the platform through its proxy, so these settings do not change its path to the platform.

## What you need to do

- **Today:** automatic, and no flag. Since `v3.23.0-fix.35.3` the provider keeps a
  verdict per proxy carrier. After three consecutive IPv6 failures through one
  carrier it refuses IPv6 for the provider's own connections through that
  carrier for 15 minutes. It sends the dial race straight to IPv4, then lets one
  probe through when the cooldown ends. A streak expires after ten minutes, so
  old failures do not add up, and a probe that fails re-arms the cooldown. A
  cancelled dial is not counted, and a carrier that fails IPv4 too has its
  streak reset rather than blamed for IPv6.
- **Failures that do not count:** a target that refuses the connection, a TTL
  expired reply, and a failed dial to the proxy itself. None of them starts the
  cooldown.
- **Your clients' IPv6 connections are always tried.** The cooldown does not
  refuse them.
- **If you want per-proxy IPv6 earlier than that:** nothing to set. The verdict
  is learned from traffic. An exit that gains IPv6 is not offered it until the
  cooldown ends. The first IPv6 dial through that carrier after the cooldown is
  the probe, so the wait is at most 15 minutes from the last mark or failed
  probe. No timer runs: the probe happens only on a dial that names IPv6.

## Status

| Line | Provider platform connection | Proxy egress family | Proxy data plane |
|---|---|---|---|
| This line | v4 + v6, v4 primary | IPv4 by default, chosen by the proxy with `proxy_target_family=proxy` | v4 and v6 |
| v2026 engine | v4 + v6, v4 primary, demotion ledger | chosen by the proxy | v4 and v6 |

The IPv6 and dual-stack rollout is still in its early stages. IPv4 remains the
primary control plane, and it is never demoted.
